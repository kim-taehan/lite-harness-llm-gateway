package inference

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTakeSessionID_FollowsLitellmOrder(t *testing.T) {
	long := strings.Repeat("a", maxSessionIDLength+1)
	cases := []struct {
		name, body string
		headers    map[string]string
		want       string
	}{
		{"세션 없음", `{"model":"m"}`, nil, ""},
		{"trace 헤더가 가장 먼저", `{"litellm_session_id":"body-1"}`, map[string]string{"x-litellm-trace-id": "t1", "x-litellm-session-id": "s1"}, "t1"},
		{"session 헤더", `{}`, map[string]string{"x-litellm-session-id": "s1"}, "s1"},
		{"opencode 헤더", `{}`, map[string]string{"x-opencode-session-id": "ses_0abcdef123"}, "ses_0abcdef123"},
		{"하위 에이전트는 자기 세션", `{}`, map[string]string{"x-opencode-session-id": "ses_child0001", "x-opencode-parent-session-id": "ses_parent001"}, "ses_child0001"},
		{"id 같지 않은 값은 무시", `{}`, map[string]string{"x-claude-code-session-id": "짧다"}, ""},
		{"Anthropic user_id 의 세션", `{"metadata":{"user_id":"user_abc_account_x_session_9f8e-77"}}`, nil, "9f8e-77"},
		{"Anthropic user_id 객체", `{"metadata":{"user_id":{"session_id":"obj-1"}}}`, nil, "obj-1"},
		{"본문 litellm_session_id", `{"litellm_session_id":"b1","litellm_trace_id":"b2"}`, nil, "b1"},
		{"본문 litellm_trace_id", `{"litellm_trace_id":"b2","metadata":{"session_id":"m1"}}`, nil, "b2"},
		{"metadata.session_id", `{"metadata":{"session_id":"m1","trace_id":"m2"}}`, nil, "m1"},
		{"metadata.trace_id", `{"metadata":{"trace_id":"m2"}}`, nil, "m2"},
		{"너무 긴 값은 없는 것", `{"litellm_session_id":"` + long + `"}`, nil, ""},
	}
	for _, c := range cases {
		r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		for k, v := range c.headers {
			r.Header.Set(k, v)
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(c.body), &body); err != nil {
			t.Fatal(err)
		}
		if got := takeSessionID(r, body); got != c.want {
			t.Errorf("%s: %q, 기대 %q", c.name, got, c.want)
		}
		if _, left := body["litellm_session_id"]; left {
			t.Errorf("%s: litellm_session_id 가 업스트림 본문에 남았다", c.name)
		}
	}
}
