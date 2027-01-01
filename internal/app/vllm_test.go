package app

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"llm-gateway/internal/inference/vllmtest"
)

// vLLM 소스에 맞춘 가짜 서버(vllmtest)로 세 API 를 끝까지 지나 본다: 클라이언트가 받는 것과 request_log 에 남는 것

type vllmGateway struct {
	api  apiClient
	pool *pgxpool.Pool
}

func newVLLMGateway(t *testing.T, opts vllmtest.Options) vllmGateway {
	t.Helper()
	upstream := httptest.NewServer(vllmtest.New(opts))
	t.Cleanup(upstream.Close)
	h, _, pool := testGateway(t)
	api := apiClient{t: t, h: h}
	routerUpdate(t, api, map[string]any{"num_retries": 0})
	api.ok("POST", "/model/new", map[string]any{"model_name": "m", "litellm_params": map[string]any{"model": "hosted_vllm/" + vllmtest.Model, "api_base": upstream.URL}})
	return vllmGateway{api, pool}
}

var vllmPaths = []string{"/v1/chat/completions", "/v1/messages", "/v1/responses"}

// vllmBody 는 그 API 의 요청 본문이다
func vllmBody(path, prompt string, stream bool) string {
	body := map[string]any{"model": "m", "stream": stream, "max_tokens": 100, "messages": []any{map[string]any{"role": "user", "content": prompt}}}
	if path == "/v1/responses" {
		body = map[string]any{"model": "m", "stream": stream, "input": prompt}
	}
	data, _ := json.Marshal(body)
	return string(data)
}

func (g vllmGateway) call(path, prompt string, stream bool) *httptest.ResponseRecorder {
	return postWithKey(g.api.h, path, testMasterKey, vllmBody(path, prompt, stream))
}

// vllmLog 는 request_log 한 줄에서 볼 값이다
type vllmLog struct {
	status, source, code                     string
	httpStatus                               int
	prompt, completion, read, write, reasons int
	requestID                                string
	ttft                                     *int
}

// last 는 n 번째로 기록된 요청이다(1부터). 기록은 배치로 늦게 쓰인다
func (g vllmGateway) last(n int) vllmLog {
	g.api.t.Helper()
	var l vllmLog
	var count int
	eventually(func() bool {
		return g.pool.QueryRow(g.api.t.Context(), "SELECT count(*) FROM request_log").Scan(&count) == nil && count == n
	})
	if count != n {
		g.api.t.Fatalf("request_log = %d건, want %d", count, n)
	}
	if err := g.pool.QueryRow(g.api.t.Context(), `SELECT status, usage_source, coalesce(error_code, ''), http_status, prompt_tokens, completion_tokens, cache_read_tokens,
		cache_creation_tokens, reasoning_tokens, coalesce(diagnostics->>'upstream_request_id', ''), ttft_ms FROM request_log ORDER BY created_at DESC LIMIT 1`).
		Scan(&l.status, &l.source, &l.code, &l.httpStatus, &l.prompt, &l.completion, &l.read, &l.write, &l.reasons, &l.requestID, &l.ttft); err != nil {
		g.api.t.Fatal(err)
	}
	return l
}

// 세 API 는 usage 칸 이름도 캐시를 세는 법도 다르지만, 기록은 같아야 한다. 같은 요청을 두 번 보내 두 번째는 접두 캐시가 적중한다
func TestVLLM_UsageIsTheSameForEveryAPI(t *testing.T) {
	prompt := strings.Repeat("The quick brown fox. ", 20) + vllmtest.Reasons // 블록 여러 개
	for _, path := range vllmPaths {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s stream=%v", path, stream), func(t *testing.T) {
				g := newVLLMGateway(t, vllmtest.Options{PromptTokensDetails: true})
				if rec := g.call(path, prompt, stream); rec.Code != 200 || strings.Contains(rec.Body.String(), vllmtest.Model) {
					t.Errorf("응답 = %d %s(업스트림 모델 이름이 드러나면 안 된다)", rec.Code, rec.Body)
				}
				first := g.last(1)
				g.call(path, prompt, stream)
				second := g.last(2)
				if first.status != "success" || first.source != "provider" || first.prompt < 100 || first.completion != 12 || first.reasons != 4 || first.read != 0 || first.write != 96 {
					t.Errorf("첫 요청 = %+v", first)
				}
				if second.prompt != first.prompt || second.read != 96 || second.write != 0 {
					t.Errorf("캐시가 적중한 요청 = %+v, 전체 입력은 %d 그대로여야 한다", second, first.prompt)
				}
			})
		}
	}
}

// 캐시 수를 알리지 않는 기본 설정에서도 전체 입력은 맞다
func TestVLLM_PromptIsWholeWithoutCacheDetails(t *testing.T) {
	prompt := strings.Repeat("The quick brown fox. ", 20)
	for _, path := range vllmPaths[:2] {
		g := newVLLMGateway(t, vllmtest.Options{})
		g.call(path, prompt, true)
		first := g.last(1)
		g.call(path, prompt, true)
		if second := g.last(2); second.prompt != first.prompt || second.prompt < 100 || second.read != 0 {
			t.Errorf("%s: %+v → %+v", path, first, second)
		}
	}
}

func TestVLLM_RejectionsAreClassified(t *testing.T) {
	g := newVLLMGateway(t, vllmtest.Options{MaxModelLen: 50, RequestIDHeaders: true})
	n := 0
	for _, c := range []struct {
		name, prompt, code string
		status             int
	}{
		{"입력이 길다", strings.Repeat("long ", 100), "context_length_exceeded", 400},
		{"엔진 단계에서 길다", vllmtest.TooLong, "context_length_exceeded", 400},
		{"엔진 단계에서 길다(다른 문구)", vllmtest.TooLongRaw, "context_length_exceeded", 400},
		{"대기열이 가득 찼다", vllmtest.Overloaded, "upstream_error", 503},
	} {
		for _, path := range vllmPaths {
			for _, stream := range []bool{false, true} {
				rec := g.call(path, c.prompt, stream)
				n++
				if got := g.last(n); rec.Code != c.status || got.status != "error" || got.code != c.code || got.httpStatus != c.status || got.requestID == "" || got.prompt != 0 {
					t.Errorf("%s %s stream=%v: 응답 %d %s\n기록 %+v, want %s", c.name, path, stream, rec.Code, rec.Body, got, c.code)
				}
			}
		}
	}
	twice := `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":"a"},{"role":"user","content":"b"}]}`
	for _, path := range vllmPaths[:2] {
		postWithKey(g.api.h, path, testMasterKey, twice)
		n++
		if got := g.last(n); got.code != "invalid_history" {
			t.Errorf("%s 역할 순서 = %+v", path, got)
		}
	}
}

// 스트림 도중의 사고는 클라이언트에 오류로 알리고, 받은 만큼을 어림해 남긴다
func TestVLLM_MidStreamFailures(t *testing.T) {
	errorMark := map[string]string{"/v1/chat/completions": `data: {"error":`, "/v1/messages": "event: error\n", "/v1/responses": "event: response.failed\n"}
	g := newVLLMGateway(t, vllmtest.Options{})
	n := 0
	for _, path := range vllmPaths {
		for directive, code := range map[string]string{vllmtest.Dies: "upstream_stream_interrupted", vllmtest.FailsMid: "upstream_error", vllmtest.SaysNone: "upstream_empty_response"} {
			if path == "/v1/responses" && directive == vllmtest.FailsMid {
				code = "upstream_stream_interrupted" // vLLM 은 이때 오류 이벤트 없이 끊는다
			}
			rec := g.call(path, "please "+directive, true)
			n++
			got := g.last(n)
			if strings.Count(rec.Body.String(), errorMark[path]) != 1 {
				t.Errorf("%s %s: 오류 이벤트가 하나여야 한다\n%s", path, directive, rec.Body)
			}
			if got.status != "error" || got.httpStatus != 502 || got.code != code || got.prompt == 0 || (directive != vllmtest.SaysNone && got.completion == 0) {
				t.Errorf("%s %s: 기록 %+v, want %s", path, directive, got, code)
			}
		}
	}
}

// 도구만 부른 답과 길이 제한으로 끝난 답은 빈 답이 아니다
func TestVLLM_ToolCallsAndLengthLimitAreSuccess(t *testing.T) {
	g := newVLLMGateway(t, vllmtest.Options{})
	n := 0
	for _, path := range vllmPaths {
		rec := g.call(path, vllmtest.CallsTool, true)
		n++
		if got := g.last(n); got.status != "success" || got.completion != 12 || got.ttft == nil || !strings.Contains(rec.Body.String(), "get_weather") {
			t.Errorf("%s 도구 = %+v\n%s", path, got, rec.Body)
		}
	}
	for _, path := range vllmPaths[:2] {
		postWithKey(g.api.h, path, testMasterKey, strings.Replace(vllmBody(path, "hi", true), `"max_tokens":100`, `"max_tokens":0`, 1))
		n++
		if got := g.last(n); got.status != "success" || got.completion != 0 {
			t.Errorf("%s max_tokens=0 = %+v", path, got)
		}
	}
}

// 첫 토큰 시각은 먼저 오는 주석·role 조각·response.created 가 아니라 글이 온 때다
func TestVLLM_FirstTokenIgnoresKeepAliveAndOpeningEvents(t *testing.T) {
	const delay = 150 * time.Millisecond
	g := newVLLMGateway(t, vllmtest.Options{FirstTokenDelay: delay, KeepAlive: 20 * time.Millisecond})
	for i, path := range vllmPaths {
		rec := g.call(path, "hi", true)
		if got := g.last(i + 1); got.status != "success" || got.ttft == nil || *got.ttft < int(delay.Milliseconds()) || !strings.Contains(rec.Body.String(), ": keep-alive") {
			t.Errorf("%s = %+v ttft %v\n%s", path, got, got.ttft, rec.Body)
		}
	}
}

// 클라이언트가 끊으면 499 로 남고, 어림한 입력이 실제와 크게 다르지 않다
func TestVLLM_CancelledStreamIsEstimated(t *testing.T) {
	g := newVLLMGateway(t, vllmtest.Options{})
	gateway := httptest.NewServer(g.api.h)
	t.Cleanup(gateway.Close)
	prompt := strings.Repeat("The quick brown fox. ", 50)
	for i, path := range vllmPaths {
		g.call(path, prompt, true)
		real := g.last(2*i + 1)

		ctx, cancel := context.WithCancel(t.Context())
		req, _ := http.NewRequestWithContext(ctx, "POST", gateway.URL+path, strings.NewReader(vllmBody(path, prompt+vllmtest.Hangs, true)))
		req.Header.Set("Authorization", "Bearer "+testMasterKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		lines := bufio.NewScanner(resp.Body)
		for lines.Scan() && !strings.Contains(lines.Text(), "Hello") { // 첫 글자가 온 뒤에 끊는다
		}
		cancel()
		_ = resp.Body.Close()
		got := g.last(2*i + 2)
		if got.status != "cancelled" || got.httpStatus != 499 || got.source != "estimate" || got.completion != 1 || got.prompt < real.prompt*8/10 || got.prompt > real.prompt*12/10 {
			t.Errorf("%s: 끊은 요청 %+v, 끝까지 받은 요청의 입력 %d", path, got, real.prompt)
		}
	}
}
