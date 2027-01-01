package app

import (
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// cachingUpstream 은 입력 대부분을 캐시에서 읽었다고 알리는 vLLM 이다. vLLM 은 캐시 수를 message_delta 에서야 알린다
func cachingUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"c1","choices":[{"index":0,"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":100,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":80},"completion_tokens_details":{"reasoning_tokens":6}}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg1\",\"usage\":{\"input_tokens\":100,\"output_tokens\":0}}}\n\n"+
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hi\"}}\n\n"+
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"input_tokens\":20,\"cache_read_input_tokens\":80,\"output_tokens\":10}}\n\n"+
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// 캐시에서 읽은 토큰은 어느 API 로 불러도 전체 입력에 들어가고, 캐시 단가로 계산되고, 사용량·로그 화면에 나온다
func TestUsage_CachedTokensAreCountedPricedAndShown(t *testing.T) {
	h, _, pool := testGateway(t)
	api := apiClient{t: t, h: h}
	api.ok("POST", "/model/new", map[string]any{"model_name": "m", "litellm_params": map[string]any{"model": "hosted_vllm/x", "api_base": cachingUpstream(t).URL},
		"model_info": map[string]any{"input_cost_per_token": 1, "output_cost_per_token": 2, "cache_read_input_token_cost": 0.1}})
	info := api.ok("GET", "/v2/model/info", nil)["data"].([]any)[0].(map[string]any)["model_info"].(map[string]any)
	if info["cache_read_input_token_cost"] != 0.1 {
		t.Errorf("저장한 캐시 단가 = %v", info["cache_read_input_token_cost"])
	}

	chat := chatStream(api, false)
	if got := chat.Header().Get("x-litellm-response-cost"); chat.Code != 200 || got != "48.0" {
		t.Errorf("chat = %d, 비용 헤더 %q, want 48.0(20×1 + 80×0.1 + 10×2)", chat.Code, got)
	}
	key := api.ok("POST", "/key/generate", map[string]any{})["key"].(string)
	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"m","stream":true,"max_tokens":50,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	h.ServeHTTP(httptest.NewRecorder(), req)

	var rows, prompt, cached, reasoning int
	var spent float64
	eventually(func() bool {
		err := pool.QueryRow(t.Context(), "SELECT count(*), coalesce(sum(prompt_tokens), 0), coalesce(sum(cache_read_tokens), 0), coalesce(sum(reasoning_tokens), 0), coalesce(sum(cost), 0)::float8 FROM request_log").
			Scan(&rows, &prompt, &cached, &reasoning, &spent)
		return err == nil && rows == 2
	})
	if rows != 2 || prompt != 200 || cached != 160 || reasoning != 6 || math.Abs(spent-96) > 1e-6 {
		t.Errorf("request_log %d건: 입력 %d 캐시 %d 추론 %d 비용 %v, want 2건 200 160 6 96", rows, prompt, cached, reasoning, spent)
	}

	now := time.Now().UTC()
	today := now.Format(time.DateOnly)
	if total := api.ok("GET", "/user/daily/activity?start_date="+today+"&end_date="+today, nil)["metadata"].(map[string]any)["total_cache_read_input_tokens"]; total != 160.0 {
		t.Errorf("일별 사용량의 캐시 토큰 = %v", total)
	}
	stamp := func(at time.Time) string { return strings.ReplaceAll(at.Format(time.DateTime), " ", "%20") }
	logs := api.ok("GET", "/spend/logs/ui?start_date="+stamp(now.Add(-time.Hour))+"&end_date="+stamp(now.Add(time.Hour)), nil)["data"].([]any)
	for _, l := range logs {
		usage := l.(map[string]any)["metadata"].(map[string]any)["usage_object"].(map[string]any)
		if usage["prompt_tokens_details"].(map[string]any)["cached_tokens"] != 80.0 {
			t.Errorf("로그의 usage_object = %v", usage)
		}
	}
	if len(logs) != 2 {
		t.Errorf("로그 = %d건", len(logs))
	}
}
