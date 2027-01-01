package app

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"llm-gateway/internal/inference/vllmtest"
)

// 모델 기능 점검(POST /gateway/models/{id}/check): 적어 둔 기능이 아니라 실제로 불러 본 결과를 준다

func checkedModel(t *testing.T, upstream http.Handler, info map[string]any) (apiClient, map[string]any) {
	t.Helper()
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	api := newAPI(t)
	id := addModel(api, srv.URL, info)
	return api, api.ok("POST", "/gateway/models/"+id+"/check", nil)
}

func addModel(api apiClient, baseURL string, info map[string]any) (id string) {
	created := api.ok("POST", "/model/new", map[string]any{"model_name": "m", "litellm_params": map[string]any{"model": "hosted_vllm/" + vllmtest.Model, "api_base": baseURL}, "model_info": info})
	return created["model_info"].(map[string]any)["id"].(string)
}

// statusOf 는 "상태/이유" 다
func statusOf(check map[string]any, feature string) string {
	result := check[feature].(map[string]any)
	return fmt.Sprintf("%v/%v", result["status"], result["reason"])
}

func TestModelCheck_FullyFeaturedModel(t *testing.T) {
	_, check := checkedModel(t, vllmtest.New(vllmtest.Options{Vision: true, AutoToolChoice: true, ReasoningParser: true}), nil)
	for _, feature := range []string{"streaming", "vision", "function_calling", "reasoning"} {
		if got := statusOf(check, feature); got != "supported/<nil>" {
			t.Errorf("%s = %s: %v", feature, got, check[feature])
		}
	}
	if got := fmt.Sprint(check["reasoning_efforts"]); got != "[none minimal low medium high xhigh max]" {
		t.Errorf("reasoning_efforts = %s", got)
	}
}

// vLLM 은 추론하지 않는 모델에도 모든 reasoning_effort 를 받아 준다. 그것만 보고 추론 모델이라 하면 안 된다
func TestModelCheck_PlainModel(t *testing.T) {
	_, check := checkedModel(t, vllmtest.New(vllmtest.Options{}), map[string]any{"supports_vision": true})
	for feature, want := range map[string]string{"streaming": "supported/<nil>", "vision": "unsupported/rejected", "function_calling": "unsupported/rejected", "reasoning": "unsupported/no_reasoning"} {
		if got := statusOf(check, feature); got != want {
			t.Errorf("%s = %s, want %s", feature, got, want)
		}
	}
	if efforts := check["reasoning_efforts"].([]any); len(efforts) != 0 {
		t.Errorf("reasoning_efforts = %v", efforts)
	}
	if detail := check["vision"].(map[string]any)["detail"].(string); !strings.Contains(detail, "is not a multimodal model") {
		t.Errorf("업스트림 오류 원문이 보여야 한다: %q", detail)
	}
}

// chatUpstream 은 스트림 요청에는 정상으로, 나머지에는 next 로 답한다
func chatUpstream(next func(w http.ResponseWriter, body string)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		if strings.Contains(string(data), `"stream":true`) {
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"1"}}]}`+"\n\n"+`data: {"choices":[{"delta":{"content":" 2"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
			return
		}
		next(w, string(data))
	})
}

func replyWith(message, reason string) func(http.ResponseWriter, string) {
	return func(w http.ResponseWriter, _ string) {
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":%s,"finish_reason":%q}]}`, message, reason)
	}
}

func TestModelCheck_JudgesTheAnswerNotJustTheStatus(t *testing.T) {
	for _, c := range []struct {
		name               string
		next               func(http.ResponseWriter, string)
		vision, tools, why string
	}{
		{"그림을 못 보고 찍었다", replyWith(`{"content":"Blue"}`, "stop"), "unsupported/wrong_answer", "unsupported/no_tool_call", "unsupported/no_reasoning"},
		{"보기를 모두 되뇌었다", replyWith(`{"content":"red, orange, green, blue, purple"}`, "stop"), "unsupported/wrong_answer", "unsupported/no_tool_call", "unsupported/no_reasoning"},
		{"답이 잘렸다", replyWith(`{"content":"The"}`, "length"), "unknown/truncated", "unknown/truncated", "unsupported/no_reasoning"},
		{"서버 오류는 기능과 무관하다", func(w http.ResponseWriter, _ string) { http.Error(w, "busy", 503) }, "unknown/failed", "unknown/failed", "unknown/failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, check := checkedModel(t, chatUpstream(c.next), nil)
			if v, f, r := statusOf(check, "vision"), statusOf(check, "function_calling"), statusOf(check, "reasoning"); v != c.vision || f != c.tools || r != c.why {
				t.Errorf("vision %s, function_calling %s, reasoning %s", v, f, r)
			}
		})
	}
}

// 일부 강도만 받는 모델, 그리고 none 을 받고도 추론하는 모델
func TestModelCheck_ReasoningEfforts(t *testing.T) {
	_, check := checkedModel(t, chatUpstream(func(w http.ResponseWriter, body string) {
		if strings.Contains(body, `"reasoning_effort":"max"`) || strings.Contains(body, `"reasoning_effort":"minimal"`) {
			http.Error(w, `{"error":"unsupported value"}`, 400)
			return
		}
		replyWith(`{"content":"391","reasoning":"17*23"}`, "stop")(w, body)
	}), nil)
	if got := statusOf(check, "reasoning") + fmt.Sprint(check["reasoning_efforts"]); got != "supported/<nil>[low medium high xhigh]" {
		t.Errorf("= %s", got)
	}
	efforts := check["efforts"].(map[string]any)
	if none, highest := statusOf(efforts, "none"), statusOf(efforts, "max"); none != "unsupported/ignored" || highest != "unsupported/rejected" {
		t.Errorf("none = %s, max = %s", none, highest)
	}
}

func TestModelCheck_StopsWhenTheModelDoesNotAnswer(t *testing.T) {
	calls := 0
	_, check := checkedModel(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		http.Error(w, "down", 502)
	}), nil)
	if calls != 1 || statusOf(check, "streaming") != "unknown/failed" || statusOf(check, "vision") != "unknown/failed" {
		t.Errorf("호출 %d번, %v", calls, check)
	}
}

func TestModelCheck_RefusesUnknownAndEmbeddingModels(t *testing.T) {
	api := newAPI(t)
	if status, _ := api.do("POST", "/gateway/models/nope/check", nil); status != 404 {
		t.Errorf("없는 모델 = %d", status)
	}
	id := addModel(api, "http://127.0.0.1:1", map[string]any{"mode": "embedding"})
	if status, _ := api.do("POST", "/gateway/models/"+id+"/check", nil); status != 400 {
		t.Errorf("임베딩 모델 = %d", status)
	}
	key := api.ok("POST", "/key/generate", map[string]any{"user_id": "u"})["key"].(string)
	if rec := postWithKey(api.h, "/gateway/models/"+id+"/check", key, ""); rec.Code != 401 && rec.Code != 403 {
		t.Errorf("일반 키 = %d", rec.Code)
	}
}

// litellm 처럼 그룹의 배포 하나라도 기능이 있으면 참이다. 정하지 않으면 거짓이다
func TestModelGroupInfo_FeaturesFromModelInfo(t *testing.T) {
	api := newAPI(t)
	addModel(api, "http://127.0.0.1:1", nil)
	row := func() map[string]any {
		return api.ok("GET", "/model_group/info", nil)["data"].([]any)[0].(map[string]any)
	}
	features := []string{"supports_vision", "supports_function_calling", "supports_parallel_function_calling"}
	if got := row(); slices.ContainsFunc(features, func(f string) bool { return got[f] != false }) {
		t.Errorf("정하지 않은 모델 = %v", got)
	}
	addModel(api, "http://127.0.0.1:2", map[string]any{"supports_vision": true, "supports_function_calling": true, "supports_parallel_function_calling": true})
	if got := row(); slices.ContainsFunc(features, func(f string) bool { return got[f] != true }) {
		t.Errorf("한 배포가 지원하는 모델 = %v", got)
	}
}
