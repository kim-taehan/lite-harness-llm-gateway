package app

import (
	"math"
	"strconv"
	"testing"
)

// litellm 처럼 성공 응답에 배포·키 정보 헤더(x-litellm-*)를 싣는다. 비용은 스트림이 아닌 응답에만 있다. 정하지 않은 한도는 싣지 않는다
func TestChat_ResponseCarriesLitellmDeploymentAndKeyHeaders(t *testing.T) {
	upstream, _ := fakeOllama(t)
	h, _, _ := testGateway(t)
	api := apiClient{t: t, h: h}
	api.ok("POST", "/model/new", map[string]any{"model_name": "m1", "litellm_params": map[string]any{"model": "ollama/tiny:1b", "api_base": upstream.URL + "?token=secret"},
		"model_info": map[string]any{"input_cost_per_token": 0.001, "output_cost_per_token": 0.002}})
	key := api.ok("POST", "/key/generate", map[string]any{"tpm_limit": 1000, "max_budget": 10})["key"].(string)

	rec := chatWithTags(api, key, tagBody(""), nil)
	if rec.Code != 200 {
		t.Fatalf("chat = %d %s", rec.Code, rec.Body)
	}
	got := rec.Header()
	want := map[string]string{"x-litellm-model-name": "ollama/tiny:1b", "x-litellm-model-api-base": upstream.URL, "x-litellm-version": "dev",
		"x-litellm-key-tpm-limit": "1000", "x-litellm-key-max-budget": "10.0", "x-litellm-key-spend": got.Get("x-litellm-response-cost")}
	for name, value := range want {
		if got.Get(name) != value {
			t.Errorf("%s = %q, 기대 %q", name, got.Get(name), value)
		}
	}
	// fakeOllama 는 prompt 5·completion 1 토큰을 쓴다
	if c, err := strconv.ParseFloat(got.Get("x-litellm-response-cost"), 64); err != nil || math.Abs(c-0.007) > 1e-12 {
		t.Errorf("x-litellm-response-cost = %q", got.Get("x-litellm-response-cost"))
	}
	if got.Get("x-litellm-model-id") == "" || got.Get("x-litellm-response-duration-ms") == "" || got.Get("x-litellm-key-rpm-limit") != "" {
		t.Errorf("헤더 = %v", got)
	}

	stream := chatWithTags(api, key, tagBody(`"stream":true,`), nil)
	if stream.Code != 200 || stream.Header().Get("x-litellm-response-cost") != "" || stream.Header().Get("x-litellm-model-name") != "ollama/tiny:1b" ||
		stream.Header().Get("x-litellm-key-spend") == "" {
		t.Errorf("스트림 헤더 = %d %v", stream.Code, stream.Header())
	}
}
