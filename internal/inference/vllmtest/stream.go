package vllmtest

import (
	"net/http"
	"strings"
	"time"
)

const (
	toolName, toolArguments = "get_weather", `{"city":"Seoul"}`
	midStreamError          = "Internal server error" // vLLM GenerationError 의 기본 문구
)

// eventStream 은 SSE 응답 하나다
type eventStream struct {
	w http.ResponseWriter
	r *http.Request
}

func openStream(w http.ResponseWriter, r *http.Request) eventStream {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	return eventStream{w, r}
}

func (s eventStream) write(text string) {
	_, _ = s.w.Write([]byte(text)) // 클라이언트가 끊었으면 다음 기다림이 알아챈다
	_ = http.NewResponseController(s.w).Flush()
}

func (s eventStream) data(v any) { s.write("data: " + string(encode(v)) + "\n\n") }

func (s eventStream) event(name string, v any) {
	s.write("event: " + name + "\ndata: " + string(encode(v)) + "\n\n")
}

// waitFirstToken 은 첫 토큰까지 기다리며 keep-alive 주석을 보낸다. 클라이언트가 끊으면 거짓이다
func (s *Server) waitFirstToken(out eventStream) bool {
	interval := s.opts.KeepAlive
	if interval <= 0 {
		interval = s.opts.FirstTokenDelay + time.Hour
	}
	first, idle := time.NewTimer(s.opts.FirstTokenDelay), time.NewTicker(interval)
	defer first.Stop()
	defer idle.Stop()
	for {
		select {
		case <-out.r.Context().Done():
			return false
		case <-idle.C:
			out.write(": keep-alive\n\n")
		case <-first.C:
			return true
		}
	}
}

// interrupt 는 첫 조각을 보낸 뒤의 사고다. 사고가 났으면(스트림이 끝났으면) 참이다. fail 은 그 API 가 엔진 실패를 알리는 법이다
func (g generation) interrupt(out eventStream, fail func()) bool {
	switch {
	case g.wants(Dies):
		panic(http.ErrAbortHandler)
	case g.wants(Hangs):
		<-out.r.Context().Done()
	case g.wants(FailsMid):
		fail()
	default:
		return false
	}
	return true
}

// --- Chat Completions

// openAIUsage 는 UsageInfo 다. prompt_tokens 는 캐시까지 전부다
func (s *Server) openAIUsage(g generation) object {
	usage := object{"prompt_tokens": g.prompt, "completion_tokens": g.completion(), "total_tokens": g.prompt + g.completion(),
		"completion_tokens_details": object{"reasoning_tokens": len(g.reasoning)}}
	if s.opts.PromptTokensDetails {
		usage["prompt_tokens_details"] = object{"cached_tokens": g.cached, "created_cache_tokens": g.created}
	}
	return usage
}

func openAIError(f failure) object {
	return object{"error": object{"message": f.message, "type": f.kind, "param": f.param, "code": f.status}}
}

func (s *Server) chat(w http.ResponseWriter, r *http.Request) {
	g, bad := s.generate(r, "chatcmpl")
	switch {
	case bad != nil:
		writeJSON(w, bad.status, openAIError(*bad))
	case g.stream:
		s.streamChat(openStream(w, r), g)
	default:
		message := object{"role": "assistant", "content": strings.Join(g.answer, ""), "reasoning": nil, "tool_calls": []any{}}
		if g.reasoning != nil {
			message["reasoning"] = strings.Join(g.reasoning, "")
		}
		if g.tool {
			message["content"], message["tool_calls"] = nil, []any{object{"id": "call_1", "type": "function", "function": object{"name": toolName, "arguments": toolArguments}}}
		}
		writeJSON(w, http.StatusOK, object{"id": g.id, "object": "chat.completion", "created": time.Now().Unix(), "model": Model,
			"choices": []object{{"index": 0, "message": message, "logprobs": nil, "finish_reason": g.reason, "stop_reason": nil}}, "usage": s.openAIUsage(g)})
	}
}

func (s *Server) streamChat(out eventStream, g generation) {
	created := time.Now().Unix()
	chunk := func(choices []object) object {
		return object{"id": g.id, "object": "chat.completion.chunk", "created": created, "model": Model, "choices": choices}
	}
	send := func(delta object, reason any) {
		out.data(chunk([]object{{"index": 0, "delta": delta, "logprobs": nil, "finish_reason": reason}}))
	}
	if !s.waitFirstToken(out) {
		return
	}
	send(object{"role": "assistant", "content": ""}, nil)
	for _, token := range g.reasoning {
		send(object{"reasoning": token}, nil)
	}
	for i, token := range g.answer {
		send(object{"content": token}, nil)
		if i == 0 && g.interrupt(out, func() {
			out.data(openAIError(failure{500, "InternalServerError", midStreamError, nil}))
			out.write("data: [DONE]\n\n")
		}) {
			return
		}
	}
	if g.tool {
		send(object{"tool_calls": []object{{"id": "call_1", "type": "function", "index": 0, "function": object{"name": toolName, "arguments": ""}}}}, nil)
		send(object{"tool_calls": []object{{"index": 0, "function": object{"arguments": toolArguments}}}}, nil)
	}
	send(object{"content": ""}, g.reason)
	if g.usage {
		last := chunk([]object{})
		last["usage"] = s.openAIUsage(g)
		out.data(last)
	}
	out.write("data: [DONE]\n\n")
}

// --- Anthropic Messages

// anthropicUsage 는 _build_anthropic_usage 다. input_tokens 는 캐시를 뺀 수이고, 캐시 수를 알리지 않으면 전부다
func (s *Server) anthropicUsage(g generation, output int) object {
	usage := object{"input_tokens": g.prompt, "output_tokens": output}
	if s.opts.PromptTokensDetails {
		usage["input_tokens"] = g.prompt - g.cached - g.created
		usage["cache_read_input_tokens"], usage["cache_creation_input_tokens"] = g.cached, g.created
	}
	return usage
}

func anthropicError(f failure) object {
	kinds := map[int]string{400: "invalid_request_error", 404: "not_found_error", 500: "api_error", 503: "overloaded_error"}
	return object{"type": "error", "error": object{"type": kinds[f.status], "message": f.message}}
}

var anthropicReasons = map[string]string{"stop": "end_turn", "length": "max_tokens", "tool_calls": "tool_use"}

func (s *Server) countTokens(w http.ResponseWriter, r *http.Request) {
	g, bad := s.generate(r, "count")
	if bad != nil {
		writeJSON(w, bad.status, anthropicError(*bad))
		return
	}
	writeJSON(w, http.StatusOK, object{"input_tokens": g.prompt})
}

func (s *Server) messages(w http.ResponseWriter, r *http.Request) {
	g, bad := s.generate(r, "chatcmpl")
	switch {
	case bad != nil:
		writeJSON(w, bad.status, anthropicError(*bad))
	case g.stream:
		s.streamMessages(openStream(w, r), g)
	default:
		content := []object{}
		if g.reasoning != nil {
			content = append(content, object{"type": "thinking", "thinking": strings.Join(g.reasoning, ""), "signature": "sig"})
		}
		if g.answer != nil {
			content = append(content, object{"type": "text", "text": strings.Join(g.answer, "")})
		}
		if g.tool {
			content = append(content, object{"type": "tool_use", "id": "call_1", "name": toolName, "input": object{"city": "Seoul"}})
		}
		usage := s.anthropicUsage(g, g.completion())
		usage["output_tokens_details"] = object{"thinking_tokens": len(g.reasoning)}
		writeJSON(w, http.StatusOK, object{"id": g.id, "type": "message", "role": "assistant", "content": content, "model": Model,
			"stop_reason": anthropicReasons[g.reason], "usage": usage})
	}
}

func (s *Server) streamMessages(out eventStream, g generation) {
	if !s.waitFirstToken(out) {
		return
	}
	out.event("message_start", object{"type": "message_start", "message": object{"id": g.id, "type": "message", "role": "assistant", "content": []any{},
		"model": Model, "stop_reason": nil, "stop_sequence": nil, "usage": s.anthropicUsage(g, 0)}})
	index := 0
	block := func(start object, deltas []object) (interrupted bool) {
		out.event("content_block_start", object{"type": "content_block_start", "index": index, "content_block": start})
		for i, delta := range deltas {
			out.event("content_block_delta", object{"type": "content_block_delta", "index": index, "delta": delta})
			if i == 0 && start["type"] == "text" && g.interrupt(out, func() {
				out.event("content_block_stop", object{"type": "content_block_stop", "index": index})
				out.event("error", anthropicError(failure{500, "", midStreamError, nil}))
			}) {
				return true
			}
		}
		out.event("content_block_stop", object{"type": "content_block_stop", "index": index})
		index++
		return false
	}
	deltas := func(kind, field string, tokens []string) []object {
		var list []object
		for _, token := range tokens {
			list = append(list, object{"type": kind, field: token})
		}
		return list
	}
	if g.reasoning != nil {
		block(object{"type": "thinking", "thinking": ""}, append(deltas("thinking_delta", "thinking", g.reasoning), object{"type": "signature_delta", "signature": "sig"}))
	}
	if g.answer != nil && block(object{"type": "text", "text": ""}, deltas("text_delta", "text", g.answer)) {
		return
	}
	if g.tool {
		block(object{"type": "tool_use", "id": "call_1", "name": toolName, "input": object{}}, []object{{"type": "input_json_delta", "partial_json": toolArguments}})
	}
	usage := s.anthropicUsage(g, g.completion())
	usage["output_tokens_details"] = object{"thinking_tokens": len(g.reasoning)}
	out.event("message_delta", object{"type": "message_delta", "delta": object{"stop_reason": anthropicReasons[g.reason], "stop_sequence": nil}, "usage": usage})
	out.event("message_stop", object{"type": "message_stop"})
}

// --- Responses

// response 는 ResponsesResponse 다. 캐시 수는 --enable-prompt-tokens-details 와 무관하게 늘 있다
func (s *Server) response(g generation, done bool) object {
	body := object{"id": g.id, "object": "response", "created_at": time.Now().Unix(), "model": Model, "status": "in_progress", "output": []any{}, "usage": nil}
	if !done {
		return body
	}
	body["status"] = "completed"
	if g.reason == "length" {
		body["status"], body["incomplete_details"] = "incomplete", object{"reason": "max_output_tokens"}
	}
	output := []object{}
	if g.reasoning != nil {
		output = append(output, object{"type": "reasoning", "id": "rs_1", "summary": []any{}, "content": []object{{"type": "reasoning_text", "text": strings.Join(g.reasoning, "")}}})
	}
	if g.answer != nil {
		output = append(output, object{"type": "message", "id": "msg_1", "role": "assistant", "status": "completed",
			"content": []object{{"type": "output_text", "text": strings.Join(g.answer, ""), "annotations": []any{}}}})
	}
	if g.tool {
		output = append(output, object{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": toolName, "arguments": toolArguments})
	}
	body["output"] = output
	body["usage"] = object{"input_tokens": g.prompt, "output_tokens": g.completion(), "total_tokens": g.prompt + g.completion(),
		"input_tokens_details":  object{"cached_tokens": g.cached, "cache_write_tokens": g.created, "input_tokens_per_turn": []int{}, "cached_tokens_per_turn": []int{}},
		"output_tokens_details": object{"reasoning_tokens": len(g.reasoning), "tool_output_tokens": 0}}
	return body
}

func (s *Server) responses(w http.ResponseWriter, r *http.Request) {
	g, bad := s.generate(r, "resp")
	switch {
	case bad != nil:
		writeJSON(w, bad.status, openAIError(*bad))
	case g.stream:
		s.streamResponses(openStream(w, r), g)
	default:
		writeJSON(w, http.StatusOK, s.response(g, true))
	}
}

func (s *Server) streamResponses(out eventStream, g generation) {
	sequence := 0
	send := func(kind string, fields object) {
		fields["type"], fields["sequence_number"] = kind, sequence
		sequence++
		out.event(kind, fields)
	}
	// 두 이벤트는 모델이 답하기 전에 나간다
	send("response.created", object{"response": s.response(g, false)})
	send("response.in_progress", object{"response": s.response(g, false)})
	if !s.waitFirstToken(out) {
		return
	}
	for _, token := range g.reasoning {
		send("response.reasoning_text.delta", object{"item_id": "rs_1", "output_index": 0, "content_index": 0, "delta": token})
	}
	for i, token := range g.answer {
		send("response.output_text.delta", object{"item_id": "msg_1", "output_index": 0, "content_index": 0, "delta": token, "logprobs": []any{}})
		if i == 0 && g.interrupt(out, func() {
			// vLLM 은 오류 JSON 을 이벤트 형식으로 검사하다 실패한다. 그래서 오류 이벤트 없이 연결이 끊긴다
			panic(http.ErrAbortHandler)
		}) {
			return
		}
	}
	if g.tool {
		send("response.output_item.added", object{"output_index": 0, "item": object{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": toolName, "arguments": ""}})
		send("response.function_call_arguments.delta", object{"item_id": "fc_1", "output_index": 0, "delta": toolArguments})
	}
	terminal := "response.completed"
	if g.reason == "length" {
		terminal = "response.incomplete"
	}
	send(terminal, object{"response": s.response(g, true)})
}
