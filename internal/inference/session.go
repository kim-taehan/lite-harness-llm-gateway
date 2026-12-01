package inference

import (
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
)

// 세션(대화) id 를 알리는 litellm 헤더. 이 둘을 먼저 보고, 없으면 x-<무엇>-session-id 꼴의 헤더를 본다(litellm get_chain_id_from_headers)
var explicitSessionHeaders = []string{"X-Litellm-Trace-Id", "X-Litellm-Session-Id"}

var (
	genericSessionHeader = regexp.MustCompile(`^X-.+-Session-Id$`)
	// litellm 과 같은 값 규칙: 다른 헤더의 아무 값이나 세션으로 잡지 않게 id 처럼 생긴 것만 받는다
	genericSessionValue   = regexp.MustCompile(`^[A-Za-z0-9_-]{8,}$`)
	anthropicSessionValue = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// maxSessionIDLength 를 넘는 값은 세션이 없는 것으로 본다. 호출자가 정하는 값이라 아무 길이나 쌓지 않게 막는다(자르면 다른 대화가 섞일 수 있다)
const maxSessionIDLength = 200

// takeSessionID 는 요청이 속한 대화 id 다. litellm 과 같은 순서로 본다:
// x-litellm-trace-id, x-litellm-session-id, x-<무엇>-session-id 헤더, Anthropic metadata.user_id 의 세션,
// 본문 litellm_session_id, litellm_trace_id, metadata.session_id, metadata.trace_id.
// 본문의 litellm_session_id·litellm_trace_id 는 litellm 처럼 업스트림에 보내지 않으려고 지운다
func takeSessionID(r *http.Request, body map[string]any) string {
	id := firstSessionID(r, body)
	delete(body, "litellm_session_id")
	delete(body, "litellm_trace_id")
	if len(id) > maxSessionIDLength {
		return ""
	}
	return id
}

func firstSessionID(r *http.Request, body map[string]any) string {
	for _, name := range explicitSessionHeaders {
		if id := strings.TrimSpace(r.Header.Get(name)); id != "" {
			return id
		}
	}
	if id := genericHeaderSessionID(r.Header); id != "" {
		return id
	}
	metadata := objectOf(body["metadata"])
	if id := anthropicSessionID(metadata); id != "" {
		return id
	}
	for _, v := range []any{body["litellm_session_id"], body["litellm_trace_id"], metadata["session_id"], metadata["trace_id"]} {
		if id := idString(v); id != "" {
			return id
		}
	}
	return ""
}

// genericHeaderSessionID 는 x-<무엇>-session-id 헤더의 값이다. litellm 은 헤더가 온 순서로 첫 것을 고르지만 Go 헤더는 순서가 없어
// 이름순으로 고르고, 부모 세션 헤더(*-parent-session-id)는 뺀다. opencode 는 하위 에이전트 요청에 x-opencode-session-id 와 함께
// x-opencode-parent-session-id 도 보내는데, litellm 에서는 먼저 온 자기 세션 id 가 잡히기 때문이다
func genericHeaderSessionID(header http.Header) string {
	for _, name := range slices.Sorted(maps.Keys(header)) {
		if !genericSessionHeader.MatchString(name) || strings.HasSuffix(name, "-Parent-Session-Id") {
			continue
		}
		if value := header.Get(name); genericSessionValue.MatchString(value) {
			return value
		}
	}
	return ""
}

// anthropicSessionID 는 Claude Code 가 metadata.user_id 에 싣는 세션이다: 객체면 그 session_id, 글이면 "…_session_<id>" 의 끝
func anthropicSessionID(metadata map[string]any) string {
	var id string
	switch userID := metadata["user_id"].(type) {
	case map[string]any:
		id, _ = userID["session_id"].(string)
	case string:
		if i := strings.LastIndex(userID, "_session_"); i >= 0 {
			id = userID[i+len("_session_"):]
		}
	}
	if !anthropicSessionValue.MatchString(id) {
		return ""
	}
	return id
}
