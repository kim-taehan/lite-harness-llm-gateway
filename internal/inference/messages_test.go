package inference

import (
	"encoding/json"
	"errors"
	"testing"
)

// Anthropic Messages 의 오류 변환은 litellm transform_to_anthropic_error 와 같아야 한다
func TestAnthropicErrorBody_FollowsLitellm(t *testing.T) {
	cases := []struct {
		name, body, requestID string
		status                int
		want                  string
	}{
		{"게이트웨이 오류는 상태로 type 을 정한다", `{"error":{"message":"Rate limit","type":"x","code":"429"}}`, "", 429,
			`{"error":{"message":"Rate limit","type":"rate_limit_error"},"type":"error"}`},
		{"가드레일 차단의 provider_specific_fields 를 잇는다", `{"error":{"message":"Content blocked","provider_specific_fields":{"guardrail_name":"g"}}}`, "", 400,
			`{"error":{"message":"Content blocked","provider_specific_fields":{"guardrail_name":"g"},"type":"invalid_request_error"},"type":"error"}`},
		{"FastAPI detail 글", `{"detail":"messages parameter is required"}`, "", 400,
			`{"error":{"message":"messages parameter is required","type":"invalid_request_error"},"type":"error"}`},
		{"모르는 상태는 api_error, JSON 이 아니면 본문 그대로", `upstream down`, "", 502,
			`{"error":{"message":"upstream down","type":"api_error"},"type":"error"}`},
		{"이미 Anthropic 모양이면 그대로", `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`, "", 503,
			`{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`},
		{"x-request-id 를 request_id 로 싣는다", `{"error":{"message":"no"}}`, "req-1", 403,
			`{"error":{"message":"no","type":"permission_error"},"request_id":"req-1","type":"error"}`},
	}
	for _, c := range cases {
		if got := string(anthropicErrorBody(c.status, []byte(c.body), c.requestID)); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}

// 가드레일은 messages 와 함께 messages 밖 system 의 글도 본다
func TestRewriteRequestTexts_MessagesCoversSystem(t *testing.T) {
	var body map[string]any
	_ = json.Unmarshal([]byte(`{"system":[{"type":"text","text":"secret system"}],"messages":[{"role":"user","content":"hello"}]}`), &body)
	var seen []string
	_ = rewriteRequestTexts(body, apiMessages, func(s string) (string, error) {
		seen = append(seen, s)
		return s, nil
	})
	if len(seen) != 2 || seen[0] != "secret system" || seen[1] != "hello" {
		t.Errorf("검사한 글 = %v", seen)
	}

	blocked := rewriteRequestTexts(map[string]any{"system": "bad"}, apiMessages, func(string) (string, error) { return "", errors.New("blocked") })
	if blocked == nil {
		t.Error("system 글이 걸려도 막아야 한다")
	}
}

// Anthropic 스트림의 message_delta 는 출력 토큰만 실을 수 있어 앞의 입력 토큰을 잇는다. 입력이 있는 usage 는 그대로 쓴다
func TestKeepingInput(t *testing.T) {
	start := &upstreamUsage{InputTokens: 12}
	if got := keepingInput(start, &upstreamUsage{OutputTokens: 5}); got.InputTokens != 12 || got.OutputTokens != 5 {
		t.Errorf("이은 usage = %+v", got)
	}
	if got := keepingInput(start, &upstreamUsage{PromptTokens: 7, CompletionTokens: 2}); got.InputTokens != 0 || got.PromptTokens != 7 {
		t.Errorf("입력이 있는 usage 는 그대로 = %+v", got)
	}
	if got := keepingInput(nil, &upstreamUsage{OutputTokens: 1}); got.OutputTokens != 1 {
		t.Errorf("앞 usage 가 없으면 그대로 = %+v", got)
	}
}
