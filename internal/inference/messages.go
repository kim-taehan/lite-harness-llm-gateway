package inference

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"

	"llm-gateway/internal/auth"
	"llm-gateway/internal/core"
)

// Anthropic Messages(/v1/messages)는 Claude Code 같은 Anthropic 클라이언트가 쓴다. litellm 은 Ollama·vLLM 앞에서 이 요청을
// Chat Completions 로 바꿔 보내지만, 우리 업스트림(vLLM)은 /v1/messages 를 직접 받으므로 본문을 바꾸지 않고 중계한다
// (설계 4장, 사용자 결정 2026-12-28). 인증·모델 권한·한도·사용량 기록·폴백은 다른 API 와 같은 경로를 탄다.
// 오류 모양만 litellm 처럼 Anthropic 모양으로 바꾼다

// messages 는 POST /v1/messages 다
func (h *Handlers) messages(w http.ResponseWriter, r *http.Request) {
	out := &anthropicErrors{ResponseWriter: w, requestID: r.Header.Get("x-request-id")}
	defer out.finish()
	h.handle(out, r, apiMessages)
}

// countTokens 는 POST /v1/messages/count_tokens 다. litellm 처럼 한도를 보지 않고 사용량도 남기지 않는다.
// litellm 은 토크나이저로 직접 세지만, 우리는 모델을 띄운 업스트림에 물어 그 모델의 토크나이저로 센다
func (h *Handlers) countTokens(w http.ResponseWriter, r *http.Request) {
	out := &anthropicErrors{ResponseWriter: w, requestID: r.Header.Get("x-request-id")}
	defer out.finish()
	body, err := readJSONObject(out, r)
	if err != nil {
		core.ProxyError{Status: 400, Message: "Invalid JSON body: " + err.Error(), Type: "invalid_request_error"}.Write(out)
		return
	}
	model, _ := body["model"].(string)
	messages, _ := body["messages"].([]any)
	// litellm 문구(anthropic_endpoints/endpoints.py count_tokens)
	switch {
	case model == "":
		core.DetailError{Status: 400, Detail: "model parameter is required"}.Write(out)
		return
	case len(messages) == 0:
		core.DetailError{Status: 400, Detail: "messages parameter is required"}.Write(out)
		return
	}
	p, _ := auth.PrincipalFrom(r.Context())
	usable, rejection, err := h.usableDeployments(r.Context(), r.URL.Path, p, model)
	switch {
	case err != nil:
		h.internalError(out, r, err)
		return
	case rejection != nil:
		rejection.Write(out)
		return
	}
	x := &exchange{principal: p, model: model}
	resp, failure, err := h.dispatch(r.Context(), relayRequest{api: apiCountTokens, body: body, requested: model, active: usable}, x)
	if x.leaveDeployment != nil {
		defer x.leaveDeployment()
	}
	switch {
	case err != nil:
		return // 클라이언트가 끊었다
	case failure != nil:
		h.writeFailure(out, x, failure)
		return
	}
	defer resp.Body.Close()
	out.Header().Set("Content-Type", "application/json")
	out.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(out, resp.Body)
}

// anthropicErrors 는 오류 응답(400 이상)을 모았다가 finish 에서 Anthropic 모양으로 바꿔 쓴다. 성공 응답(스트림 포함)은 그대로 흘린다.
// 인증 실패는 이 핸들러 앞(auth.Guard)에서 끝나므로 litellm 처럼 OpenAI 모양 그대로다
type anthropicErrors struct {
	http.ResponseWriter
	requestID string
	status    int // 0 이면 아직 상태를 정하지 않았다
	body      bytes.Buffer
}

func (a *anthropicErrors) WriteHeader(status int) {
	a.status = status
	if status < http.StatusBadRequest {
		a.ResponseWriter.WriteHeader(status)
	}
}

func (a *anthropicErrors) Write(p []byte) (int, error) {
	if a.status == 0 {
		a.WriteHeader(http.StatusOK)
	}
	if a.status >= http.StatusBadRequest {
		return a.body.Write(p)
	}
	return a.ResponseWriter.Write(p)
}

// Unwrap 은 http.ResponseController 가 스트림을 내보낼 수 있게 감싼 writer 를 준다
func (a *anthropicErrors) Unwrap() http.ResponseWriter { return a.ResponseWriter }

func (a *anthropicErrors) finish() {
	if a.status < http.StatusBadRequest {
		return
	}
	a.Header().Set("Content-Type", "application/json")
	a.Header().Del("Content-Length")
	a.ResponseWriter.WriteHeader(a.status)
	_, _ = a.ResponseWriter.Write(anthropicErrorBody(a.status, a.body.Bytes(), a.requestID))
}

// anthropicErrorTypes 는 litellm ANTHROPIC_ERROR_TYPE_MAP 이다. 없는 상태는 api_error
var anthropicErrorTypes = map[int]string{
	400: "invalid_request_error",
	401: "authentication_error",
	403: "permission_error",
	404: "not_found_error",
	413: "request_too_large",
	429: "rate_limit_error",
	500: "api_error",
	529: "overloaded_error",
}

// anthropicErrorBody 는 오류 본문을 {"type":"error","error":{"type","message"}} 로 바꾼다(litellm transform_to_anthropic_error).
// 이미 그 모양이면(업스트림이 Anthropic 모양으로 답했다) 그대로 둔다. 게이트웨이 오류의 provider_specific_fields(가드레일 차단 등)는
// litellm 처럼 error 안에 잇는다
func anthropicErrorBody(status int, body []byte, requestID string) []byte {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var parsed map[string]any
	if decoder.Decode(&parsed) != nil {
		parsed = nil
	}
	if isAnthropicError(parsed) {
		if _, has := parsed["request_id"]; requestID == "" || has {
			return body
		}
		parsed["request_id"] = requestID
		data, _ := json.Marshal(parsed) // JSON 에서 읽은 값이라 실패하지 않는다
		return data
	}
	errorType, known := anthropicErrorTypes[status]
	if !known {
		errorType = "api_error"
	}
	detail := map[string]any{"type": errorType, "message": errorMessage(parsed, string(body))}
	if inner, ok := parsed["error"].(map[string]any); ok && inner["provider_specific_fields"] != nil {
		detail["provider_specific_fields"] = inner["provider_specific_fields"]
	}
	out := map[string]any{"type": "error", "error": detail}
	if requestID != "" {
		out["request_id"] = requestID
	}
	data, _ := json.Marshal(out) // 문자열과 JSON 에서 읽은 값뿐이라 실패하지 않는다
	return data
}

func isAnthropicError(parsed map[string]any) bool {
	inner, ok := parsed["error"].(map[string]any)
	if !ok || parsed["type"] != "error" {
		return false
	}
	_, hasType := inner["type"]
	_, hasMessage := inner["message"]
	return hasType && hasMessage
}

// errorMessage 는 오류 본문의 문구다. 게이트웨이·OpenAI 모양 {"error":{"message"}}, FastAPI {"detail"}, 그 밖의 {"message"} 를 읽고,
// 못 읽으면 본문 그대로다(litellm _extract_message_from_dict 와 같은 순서)
func errorMessage(parsed map[string]any, raw string) string {
	if inner, ok := parsed["error"].(map[string]any); ok {
		if message, ok := inner["message"].(string); ok {
			return message
		}
	}
	switch detail := parsed["detail"].(type) {
	case string:
		return detail
	case map[string]any:
		if message, ok := detail["message"].(string); ok {
			return message
		}
	}
	for _, key := range []string{"Message", "message"} {
		if message, ok := parsed[key].(string); ok && message != "" {
			return message
		}
	}
	return raw
}
