package app

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// failureLog 는 로그 화면이 받는 실패 요청 하나의 metadata 다
func failureLog(t *testing.T, api apiClient) map[string]any {
	t.Helper()
	now := time.Now().UTC()
	stamp := func(at time.Time) string { return strings.ReplaceAll(at.Format(time.DateTime), " ", "%20") }
	path := "/spend/logs/ui?status_filter=failure&start_date=" + stamp(now.Add(-time.Hour)) + "&end_date=" + stamp(now.Add(time.Hour))
	var logs []any
	eventually(func() bool {
		logs = api.ok("GET", path, nil)["data"].([]any)
		return len(logs) > 0
	})
	if len(logs) != 1 {
		t.Fatalf("실패 로그 = %d건", len(logs))
	}
	return logs[0].(map[string]any)["metadata"].(map[string]any)
}

// 문맥 초과는 업스트림 본문을 그대로 돌려주고, 기록에는 가른 원인과 업스트림 요청 ID 를 남긴다. 본문의 글은 남기지 않는다
func TestUpstreamRejection_IsClassifiedInLogsAndMetrics(t *testing.T) {
	const body = `{"error":{"message":"This model's maximum context length is 10 tokens. secret words","type":"BadRequestError","code":400}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Request-Id", "vllm-123")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(upstream.Close)
	h, _, pool := testGateway(t)
	api := apiClient{t: t, h: h}
	addRoutedDeployment(api, "m", upstream.URL, nil)

	if rec := chatStream(api, true); rec.Code != 400 || rec.Body.String() != body {
		t.Errorf("클라이언트 응답 = %d %s", rec.Code, rec.Body)
	}
	meta := failureLog(t, api)
	diagnostics, _ := meta["stream_diagnostics"].(map[string]any)
	if meta["failure_reason"] != "context_length_exceeded" || diagnostics["upstream_request_id"] != "vllm-123" || diagnostics["event_count"] != 0.0 {
		t.Errorf("로그 = %v %v", meta["failure_reason"], diagnostics)
	}
	var stored string
	if err := pool.QueryRow(t.Context(), "SELECT diagnostics::text FROM request_log").Scan(&stored); err != nil || strings.Contains(stored, "secret") {
		t.Errorf("저장한 진단값 = %q, %v", stored, err)
	}
	if out := get(h, "/metrics").Body.String(); !strings.Contains(out, `gateway_llm_failures_total{model="m",reason="context_length_exceeded"} 1`) {
		t.Error("실패 원인 지표가 없다")
	}
}

func TestInterruptedStream_LogsWhereItStopped(t *testing.T) {
	dying := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hello\"}}]}\n\n")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler) // 연결을 끊는다
	}))
	t.Cleanup(dying.Close)
	h, _, _ := testGateway(t)
	api := apiClient{t: t, h: h}
	addRoutedDeployment(api, "m", dying.URL, nil)
	chatStream(api, true)

	meta := failureLog(t, api)
	diagnostics, _ := meta["stream_diagnostics"].(map[string]any)
	if meta["failure_reason"] != "upstream_stream_interrupted" || diagnostics["event_count"] != 1.0 || diagnostics["first_event_ms"] == nil || diagnostics["tail_gap_ms"] == nil {
		t.Errorf("로그 = %v %v", meta["failure_reason"], diagnostics)
	}
}

// 성공한 요청에는 진단값을 저장하지 않는다. 재시도가 흡수한 429 는 지표로만 드러난다
func TestAbsorbedFailures_ShowUpOnlyInMetrics(t *testing.T) {
	h, _, pool := testGateway(t)
	api := apiClient{t: t, h: h}
	limited, _ := failingUpstream(t, http.StatusTooManyRequests)
	healthy, _ := fakeOllama(t)
	addRoutedDeployment(api, "m", limited.URL, map[string]any{"order": 1})
	addRoutedDeployment(api, "m", healthy.URL, map[string]any{"order": 2})
	if rec := chatStream(api, false); rec.Code != 200 {
		t.Fatalf("응답 = %d %s", rec.Code, rec.Body)
	}
	out := get(h, "/metrics").Body.String()
	for _, want := range []string{
		`gateway_upstream_failures_total{model="m",recovered="true",status="429"} 1`,
		`gateway_upstream_retries_total{model="m"} 1`,
		`gateway_upstream_fallbacks_total{model="m"} 0`,
		`gateway_deployment_cooldowns_total{model="m"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("지표 %q 가 없다", want)
		}
	}
	var empty bool
	eventually(func() bool {
		return pool.QueryRow(t.Context(), "SELECT diagnostics IS NULL FROM request_log").Scan(&empty) == nil
	})
	if !empty {
		t.Error("성공한 요청에 진단값이 있다")
	}
}

func TestUnreachableUpstream_IsCountedAsConnectionFailure(t *testing.T) {
	h, _, _ := testGateway(t)
	api := apiClient{t: t, h: h}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	routerUpdate(t, api, map[string]any{"num_retries": 0})
	addRoutedDeployment(api, "m", closed.URL, nil)
	if rec := chatStream(api, false); rec.Code != 503 {
		t.Fatalf("응답 = %d", rec.Code)
	}
	if out := get(h, "/metrics").Body.String(); !strings.Contains(out, `gateway_upstream_failures_total{model="m",recovered="false",status="connection"} 1`) {
		t.Error("연결 실패 지표가 없다")
	}
}

func TestLoadConfig_DrainTimeout(t *testing.T) {
	for raw, want := range map[string]time.Duration{"": time.Minute, " 300 ": 5 * time.Minute} {
		if cfg, err := LoadConfig(envWith(map[string]string{"GATEWAY_DRAIN_TIMEOUT_SECONDS": raw})); err != nil || cfg.DrainTimeout != want {
			t.Errorf("%q = %v, %v", raw, cfg.DrainTimeout, err)
		}
	}
	for _, bad := range []string{"0", "-1", "60s"} {
		if _, err := LoadConfig(envWith(map[string]string{"GATEWAY_DRAIN_TIMEOUT_SECONDS": bad})); err == nil {
			t.Errorf("%q 로 설정이 만들어졌다", bad)
		}
	}
}
