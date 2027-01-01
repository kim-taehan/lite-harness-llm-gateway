package inference

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"time"

	"llm-gateway/internal/core"
)

// 스트림이 제대로 끝났는지를 판단하고, 아니면 클라이언트에 알린다(설계 4.2). 200 으로 열린 스트림은 연결이 조용히 닫히면
// 클라이언트가 잘린 답을 다 받은 답으로 저장한다. 그래서 종료 표시를 받았는지, 내용이 있었는지를 이벤트마다 본다

// streamIdleLimit 은 업스트림이 스트림 도중 한 바이트도 보내지 않아도 기다리는 시간이다. 오래 생각하는 모델도 그동안 추론 조각을 보내므로 넉넉하다
const streamIdleLimit = 600 * time.Second

var errStreamIdle = errors.New("업스트림이 스트림 도중 멈췄다")

// idleLimitedBody 는 읽기 하나가 limit 을 넘으면 본문을 닫고 errStreamIdle 을 준다. 읽는 동안만 재므로 클라이언트가 느린 시간은 세지 않는다
type idleLimitedBody struct {
	body  io.ReadCloser
	limit time.Duration
}

func (b *idleLimitedBody) Read(p []byte) (int, error) {
	timer := time.AfterFunc(b.limit, func() { _ = b.body.Close() }) // 막힌 읽기를 풀려고 닫는다. 닫기 오류는 쓸 데가 없다
	n, err := b.body.Read(p)
	if !timer.Stop() {
		return n, errStreamIdle
	}
	return n, err
}

func (b *idleLimitedBody) Close() error { return b.body.Close() }

// streamProgress 는 스트림이 어디까지 왔는지다
type streamProgress struct {
	api           upstreamAPI
	stopRequested bool // 요청에 stop 문자열이 있다. 첫 글자부터 걸리면 빈 답이 정상이다
	started       bool // 오류가 아닌 이벤트를 받았다. 업스트림이 입력을 처리했다는 뜻이다
	output        bool // 글·추론·도구 호출이 하나라도 왔다
	finished      bool // 모델이 답을 끝냈다고 알렸다(finish_reason·종료 이벤트)
	natural       bool // 그 이유가 길이 제한·필터가 아니라 스스로 끝낸 것이다
	closing       bool // 지금 이벤트가 스트림의 마지막 이벤트다
	failed        bool // 업스트림이 스트림 안에서 오류를 알렸다

	// Responses 의 response.failed 를 만들 때 잇는 값
	responseID   string
	createdAt    int64
	lastSequence int
}

func newStreamProgress(api upstreamAPI, body map[string]any) streamProgress {
	return streamProgress{api: api, lastSequence: -1, stopRequested: hasStop(body["stop"]) || hasStop(body["stop_sequences"])}
}

func hasStop(v any) bool {
	list, isList := v.([]any)
	return (isList && len(list) > 0) || (!isList && v != nil && v != "")
}

// empty 는 모델이 스스로 끝냈는데 내용이 하나도 없다는 뜻이다
func (p *streamProgress) empty() bool {
	return p.natural && !p.output && !p.stopRequested && !p.failed
}

// streamEvent 는 세 API(Chat Completions·Responses·Anthropic Messages)의 이벤트에서 진행을 아는 데 필요한 칸이다
type streamEvent struct {
	Type           string          `json:"type"`
	Error          json.RawMessage `json:"error"`
	SequenceNumber *int            `json:"sequence_number"`
	Choices        []struct {
		Delta        map[string]json.RawMessage `json:"delta"`
		FinishReason string                     `json:"finish_reason"`
	} `json:"choices"`
	Delta        json.RawMessage `json:"delta"` // Responses 는 글, Messages 는 객체다
	ContentBlock struct {
		Type string `json:"type"`
	} `json:"content_block"`
	Response struct {
		ID        string            `json:"id"`
		CreatedAt json.Number       `json:"created_at"`
		Output    []json.RawMessage `json:"output"`
	} `json:"response"`
}

// observe 는 이벤트 하나(data: 뒤의 값)를 본다. 이 이벤트가 글·추론·도구 호출 조각을 실었으면 true 다
func (p *streamProgress) observe(payload []byte) (output bool) {
	if isDone(payload) {
		p.finished, p.closing = true, true
		return false
	}
	var e streamEvent
	_ = json.Unmarshal(payload, &e) // 모르는 모양의 칸이 있어도 읽은 만큼으로 판단한다
	if hasValue(e.Error) || e.Type == "error" || e.Type == "response.failed" {
		p.failed = true
		return false
	}
	p.started = true
	for _, choice := range e.Choices {
		p.finish(choice.FinishReason, "stop")
	}
	switch {
	case strings.HasPrefix(e.Type, "response."):
		p.observeResponse(e)
	case e.Type == "message_delta":
		var delta struct {
			StopReason string `json:"stop_reason"`
		}
		_ = json.Unmarshal(e.Delta, &delta) // 못 읽으면 끝난 이유를 모르는 것으로 둔다
		p.finish(delta.StopReason, "end_turn")
	case e.Type == "message_stop":
		p.finished, p.closing = true, true
	}
	output = e.hasOutput()
	p.output = p.output || output
	return output
}

// hasOutput 은 이벤트가 모델이 낸 글·추론·도구 호출 조각을 실었다는 뜻이다
func (e streamEvent) hasOutput() bool {
	for _, choice := range e.Choices {
		for field, value := range choice.Delta {
			if field != "role" && hasValue(value) {
				return true
			}
		}
	}
	switch {
	case strings.HasPrefix(e.Type, "response."):
		return hasValue(e.Delta)
	case e.Type == "content_block_start":
		// 글·생각 블록은 빈 채로 열리고 내용은 delta 로 온다. 도구 블록은 인자가 없으면 이것이 전부다
		return e.ContentBlock.Type != "text" && e.ContentBlock.Type != "thinking"
	}
	return e.Type == "content_block_delta"
}

func (p *streamProgress) observeResponse(e streamEvent) {
	if e.SequenceNumber != nil {
		p.lastSequence = max(p.lastSequence, *e.SequenceNumber)
	}
	if e.Response.ID != "" {
		p.responseID = e.Response.ID
	}
	if at, err := e.Response.CreatedAt.Float64(); err == nil {
		p.createdAt = int64(at)
	}
	p.output = p.output || len(e.Response.Output) > 0
	switch e.Type {
	case "response.completed":
		p.finished, p.natural, p.closing = true, true, true
	case "response.incomplete":
		p.finished, p.closing = true, true
	}
}

// finish 는 끝난 이유를 기록한다. 아직 끝나지 않았으면 reason 이 비어 있다
func (p *streamProgress) finish(reason, natural string) {
	if reason != "" {
		p.finished, p.natural = true, reason == natural
	}
}

func isDone(payload []byte) bool { return bytes.HasPrefix(payload, []byte("[DONE]")) }

// hasValue 는 JSON 값이 있고 비어 있지 않다는 뜻이다
func hasValue(v json.RawMessage) bool {
	return len(v) > 0 && !slices.Contains([]string{"null", `""`, "[]", "{}"}, string(v))
}

// streamFailure 는 응답을 시작한 뒤 난 실패다
type streamFailure struct {
	status  int
	code    string // request_log 의 error_code
	message string
}

var (
	streamInterrupted = streamFailure{502, "upstream_stream_interrupted", "The upstream stream was interrupted before it finished."}
	streamStalled     = streamFailure{504, "upstream_stream_timeout", "The upstream stopped sending data before the stream finished."}
	streamEmpty       = streamFailure{502, "upstream_empty_response", "The upstream finished the stream without any output."}
)

// failureAtEnd 는 읽기가 readErr 로 끝났을 때 클라이언트에 알릴 실패다. 다 받았거나 업스트림이 이미 오류를 알렸으면 nil 이다
func (p *streamProgress) failureAtEnd(readErr error) *streamFailure {
	switch {
	case p.failed:
		return nil
	case p.empty():
		return &streamEmpty
	case p.finished:
		return nil
	case errors.Is(readErr, errStreamIdle):
		return &streamStalled
	}
	return &streamInterrupted
}

// failStream 은 실패를 기록하고(readErr 는 로그에만 남는다. 읽기 오류가 아니면 nil), 그 API 의 클라이언트가 아는 오류 이벤트로 스트림을 끝낸다. 모양은 litellm 과 같다
func (h *Handlers) failStream(out *sseWriter, x *exchange, f streamFailure, readErr error) {
	h.logger.Warn("업스트림 스트림이 제대로 끝나지 않았다", "request_id", x.requestID, "model", x.model, "deployment_id", x.deployment.ID, "error_code", f.code, "err", readErr)
	x.fail(f.status, f.code)
	out.replaceEvent(x.progress.errorEvent(f, x.model, h.now()))
}

func (p *streamProgress) errorEvent(f streamFailure, model string, now time.Time) []byte {
	const done = "data: [DONE]\n\n"
	body, _ := json.Marshal(core.ProxyError{Status: f.status, Type: "server_error", Message: f.message}.Body()) // 문자열뿐이라 실패하지 않는다
	switch p.api {
	case apiMessages:
		return sseEvent("error", anthropicErrorBody(f.status, body, ""), "")
	case apiResponses:
		return sseEvent("response.failed", p.failedResponse(f, model, now), done)
	}
	return sseEvent("", body, done)
}

// failedResponse 는 litellm ResponsesStreamErrorState.format_failure 다. 받은 응답의 id 와 이벤트 번호를 잇는다
func (p *streamProgress) failedResponse(f streamFailure, model string, now time.Time) []byte {
	id, createdAt := p.responseID, p.createdAt
	if id == "" {
		id = "resp_" + strings.ReplaceAll(core.NewUUID(), "-", "")
	}
	if createdAt == 0 {
		createdAt = now.Unix()
	}
	data, _ := json.Marshal(map[string]any{"type": "response.failed", "sequence_number": p.lastSequence + 1, "response": map[string]any{
		"id": id, "object": "response", "created_at": createdAt, "model": model, "status": "failed", "output": []any{},
		"error": map[string]any{"code": "server_error", "message": f.message}}}) // 문자열·숫자뿐이라 실패하지 않는다
	return data
}

func sseEvent(name string, data []byte, trailer string) []byte {
	var out bytes.Buffer
	if name != "" {
		out.WriteString("event: " + name + "\n")
	}
	out.WriteString("data: ")
	out.Write(data)
	out.WriteString("\n\n" + trailer)
	return out.Bytes()
}
