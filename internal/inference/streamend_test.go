package inference

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"llm-gateway/internal/limits"
)

// streamResult 는 업스트림 스트림 하나를 중계한 결과다
type streamResult struct {
	body     string // 클라이언트가 받은 본문
	exchange *exchange
}

// relayed 는 업스트림이 upstream 을 보냈을 때(다 보낸 뒤 readErr, nil 이면 정상 끝)의 중계 결과다
func relayed(t *testing.T, api upstreamAPI, request map[string]any, upstream string, readErr error) streamResult {
	t.Helper()
	if readErr == nil {
		readErr = io.EOF
	}
	return relayedBody(t, api, request, io.NopCloser(io.MultiReader(strings.NewReader(upstream), failingReader{readErr})), time.Minute)
}

func relayedBody(t *testing.T, api upstreamAPI, request map[string]any, body io.ReadCloser, idleLimit time.Duration) streamResult {
	t.Helper()
	h := &Handlers{now: time.Now, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), streamIdleLimit: idleLimit}
	rec := httptest.NewRecorder()
	x := &exchange{model: "m1", status: "success", httpStatus: 200, permit: &limits.Permit{}, progress: newStreamProgress(api, request)}
	h.relayStream(rec, httptest.NewRequest("POST", "/", nil), &http.Response{Body: body}, x, true, 0, nil)
	return streamResult{rec.Body.String(), x}
}

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

const (
	chatHello      = "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hel\"}}]}\n\n"
	chatRole       = "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n"
	chatStop       = "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
	chatDone       = "data: [DONE]\n\n"
	responsesStart = "event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"r1\",\"created_at\":1700000000,\"status\":\"in_progress\"}}\n\n"
	responsesDelta = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":4,\"delta\":\"Hi\"}\n\n"
	messagesStart  = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg1\",\"usage\":{\"input_tokens\":12}}}\n\n"
	messagesDelta  = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hi\"}}\n\n"
	messagesEnd    = "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n"
	messagesStop   = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
)

// 응답이 시작된 뒤의 실패는 HTTP 상태로 알릴 수 없다. 그 API 의 클라이언트가 아는 오류 이벤트로 알리고 끝낸다
func TestRelayStream_InterruptedStreamEndsWithAnErrorEvent(t *testing.T) {
	const message = "The upstream stream was interrupted before it finished."
	cases := []struct {
		name, upstream, want string
		api                  upstreamAPI
		err                  error
	}{
		{"chat 은 error 와 [DONE]", chatHello,
			`data: {"error":{"code":"502","message":"` + message + `","param":null,"type":"server_error"}}` + "\n\ndata: [DONE]\n\n", apiChat, io.ErrUnexpectedEOF},
		{"종료 표시 없이 정상으로 닫힌 것도 끊긴 것이다", chatHello,
			`data: {"error":{"code":"502","message":"` + message + `","param":null,"type":"server_error"}}` + "\n\ndata: [DONE]\n\n", apiChat, nil},
		{"responses 는 받은 id 와 번호를 잇는 response.failed", responsesStart + responsesDelta,
			"event: response.failed\ndata: " + `{"response":{"created_at":1700000000,"error":{"code":"server_error","message":"` + message +
				`"},"id":"r1","model":"m1","object":"response","output":[],"status":"failed"},"sequence_number":5,"type":"response.failed"}` + "\n\ndata: [DONE]\n\n", apiResponses, io.ErrUnexpectedEOF},
		{"messages 는 Anthropic error 이벤트", messagesStart + messagesDelta,
			"event: error\ndata: " + `{"error":{"message":"` + message + `","type":"api_error"},"type":"error"}` + "\n\n", apiMessages, io.ErrUnexpectedEOF},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := relayed(t, c.api, nil, c.upstream, c.err)
			if !strings.HasSuffix(got.body, "}\n\n"+c.want) {
				t.Errorf("본문 =\n%s\n끝이 이래야 한다:\n%s", got.body, c.want)
			}
			if got.exchange.status != "error" || got.exchange.httpStatus != 502 || got.exchange.errorCode != "upstream_stream_interrupted" {
				t.Errorf("기록 = %s %d %s", got.exchange.status, got.exchange.httpStatus, got.exchange.errorCode)
			}
		})
	}
}

// 이벤트 한가운데서 끊기면 잘린 줄은 버린다. 그대로 보내면 클라이언트가 오류 대신 JSON 파싱 실패를 본다
func TestRelayStream_DropsTheTruncatedEvent(t *testing.T) {
	chat := relayed(t, apiChat, nil, chatHello+`data: {"id":"c1","choi`, io.ErrUnexpectedEOF)
	if strings.Contains(chat.body, "choi\n") || strings.Contains(chat.body, `"choidata`) || !strings.Contains(chat.body, "}\n\ndata: {\"error\"") {
		t.Errorf("잘린 data 줄 = %q", chat.body)
	}
	messages := relayed(t, apiMessages, nil, messagesDelta+"event: content_block_delta\n", io.ErrUnexpectedEOF)
	if strings.Count(messages.body, "event: content_block_delta") != 1 || !strings.Contains(messages.body, "}\n\nevent: error\n") {
		t.Errorf("data 없는 event 줄 = %q", messages.body)
	}
	unterminated := relayed(t, apiChat, nil, strings.TrimSuffix(chatHello, "\n"), io.ErrUnexpectedEOF)
	if !strings.Contains(unterminated.body, "\"Hel\"") || !strings.Contains(unterminated.body, "}\n\ndata: {\"error\"") {
		t.Errorf("빈 줄이 빠진 이벤트 = %q", unterminated.body)
	}
}

func TestRelayStream_FinishedStreamsAreSuccess(t *testing.T) {
	completed := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"status\":\"completed\",\"error\":null,\"output\":[]}}\n\n"
	cases := []struct {
		name, upstream string
		api            upstreamAPI
		request        map[string]any
		err            error
	}{
		{"chat", chatHello + chatStop + chatDone, apiChat, nil, nil},
		{"finish_reason 뒤 [DONE] 을 빼먹는 업스트림", chatHello + chatStop, apiChat, nil, nil},
		{"다 보낸 뒤 연결이 끊김", chatHello + chatStop + chatDone, apiChat, nil, io.ErrUnexpectedEOF},
		{"responses", responsesStart + responsesDelta + completed, apiResponses, nil, nil},
		{"messages", messagesStart + messagesDelta + messagesEnd + messagesStop, apiMessages, nil, nil},
		{"추론만 있는 응답", "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"hmm\"}}]}\n\n" + chatStop + chatDone, apiChat, nil, nil},
		{"도구 호출만 있는 응답", "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0}]}}]}\n\n" + chatStop + chatDone, apiChat, nil, nil},
		{"인자 없는 도구 호출", messagesStart + "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"content_block\":{\"type\":\"tool_use\",\"input\":{}}}\n\n" + messagesEnd + messagesStop, apiMessages, nil, nil},
		{"글자 수 제한으로 빈 응답", chatRole + strings.Replace(chatStop, "stop", "length", 1) + chatDone, apiChat, nil, nil},
		{"stop 문자열이 첫 글자부터 걸린 빈 응답", chatRole + chatStop + chatDone, apiChat, map[string]any{"stop": "\n"}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := relayed(t, c.api, c.request, c.upstream, c.err)
			if got.exchange.status != "success" || got.body != c.upstream {
				t.Errorf("기록 = %s %s\n본문 = %q\n원문 = %q", got.exchange.status, got.exchange.errorCode, got.body, c.upstream)
			}
		})
	}
}

// 정상으로 끝났는데 내용이 없으면 에이전트가 빈 턴을 저장하고 되풀이한다. 끝 표시 대신 오류로 알린다
func TestRelayStream_EmptyAnswerIsAnError(t *testing.T) {
	completed := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"status\":\"completed\",\"output\":[]}}\n\n"
	cases := []struct {
		name, upstream, mustNot, mustHave string
		api                               upstreamAPI
	}{
		{"chat", chatRole + chatStop + chatDone, "", `data: {"error":`, apiChat},
		{"[DONE] 이 없는 chat", chatRole + chatStop, "", `data: {"error":`, apiChat},
		{"responses", responsesStart + completed, "response.completed", "event: response.failed\n", apiResponses},
		{"messages", messagesStart + messagesEnd + messagesStop, "message_stop", "event: error\n", apiMessages},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := relayed(t, c.api, nil, c.upstream, nil)
			if got.exchange.status != "error" || got.exchange.httpStatus != 502 || got.exchange.errorCode != "upstream_empty_response" {
				t.Errorf("기록 = %s %d %s", got.exchange.status, got.exchange.httpStatus, got.exchange.errorCode)
			}
			if !strings.Contains(got.body, c.mustHave) || (c.mustNot != "" && strings.Contains(got.body, c.mustNot)) {
				t.Errorf("본문 = %q", got.body)
			}
			if n := strings.Count(got.body, "[DONE]"); n > 1 {
				t.Errorf("[DONE] 이 %d 번", n)
			}
		})
	}
}

// 업스트림이 200 스트림 안에서 알린 오류는 그대로 넘기고(오류를 덧붙이지 않는다) 실패로 기록한다
func TestRelayStream_ErrorInsideTheStreamIsRecorded(t *testing.T) {
	cases := []struct {
		name, upstream string
		api            upstreamAPI
	}{
		{"chat", chatHello + "data: {\"error\":{\"message\":\"out of memory\"}}\n\n" + chatDone, apiChat},
		{"뒤에 아무것도 없는 chat", "data: {\"error\":{\"message\":\"out of memory\"}}\n\n", apiChat},
		{"responses", responsesStart + "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"r1\",\"status\":\"failed\"}}\n\n", apiResponses},
		{"messages", messagesStart + "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"x\"}}\n\n", apiMessages},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := relayed(t, c.api, nil, c.upstream, nil)
			if got.exchange.status != "error" || got.exchange.errorCode != "upstream_error" || got.body != c.upstream {
				t.Errorf("기록 = %s %s\n본문 = %q", got.exchange.status, got.exchange.errorCode, got.body)
			}
		})
	}
}

// 업스트림이 스트림을 연 채 멈추면 상한 뒤에 끊는다. 아니면 연결과 동시성 슬롯을 클라이언트가 끊을 때까지 붙잡는다
func TestRelayStream_StalledUpstreamIsCutAfterTheIdleLimit(t *testing.T) {
	reader, writer := io.Pipe()
	go func() { _, _ = io.WriteString(writer, chatHello) }() // 이어서 아무것도 보내지 않는다
	got := relayedBody(t, apiChat, nil, reader, 50*time.Millisecond)
	if got.exchange.status != "error" || got.exchange.httpStatus != 504 || got.exchange.errorCode != "upstream_stream_timeout" {
		t.Errorf("기록 = %s %d %s", got.exchange.status, got.exchange.httpStatus, got.exchange.errorCode)
	}
	if !strings.Contains(got.body, `"Hel"`) || !strings.Contains(got.body, `"code":"504"`) || !strings.HasSuffix(got.body, chatDone) {
		t.Errorf("본문 = %q", got.body)
	}
}

// 상한은 조용한 시간만 센다. 상한보다 오래 걸려도 계속 보내는 스트림은 끊지 않는다
func TestIdleLimitedBody_ActiveStreamOutlivesTheLimit(t *testing.T) {
	reader, writer := io.Pipe()
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for range 15 {
			<-ticker.C
			_, _ = io.WriteString(writer, "x")
		}
		_ = writer.Close()
	}()
	got, err := io.ReadAll(&idleLimitedBody{body: reader, limit: 200 * time.Millisecond})
	if err != nil || len(got) != 15 {
		t.Errorf("읽은 것 = %q %v", got, err)
	}
}

// SSE 의 data: 뒤 공백은 없어도 된다. 공백 없는 줄도 모델 이름·사용량·가드레일을 똑같이 거쳐야 한다
func TestStreamLine_DataWithoutSpace(t *testing.T) {
	upstream := `data:{"model":"x","choices":[{"index":0,"delta":{"content":"Hi"}}],"usage":{"prompt_tokens":3,"completion_tokens":1}}` + "\n\n" + "data:[DONE]\n\n"
	got := relayed(t, apiChat, nil, upstream, nil)
	if got.exchange.status != "success" || got.exchange.usage == nil || got.exchange.usage.PromptTokens != 3 || got.exchange.chunks != 1 {
		t.Errorf("기록 = %+v", got.exchange)
	}
	if !strings.Contains(got.body, `"model":"m1"`) || !strings.HasSuffix(got.body, "data: [DONE]\n\n") {
		t.Errorf("본문 = %q", got.body)
	}
}

// 클라이언트가 끊은 것은 업스트림 탓으로 기록하지 않는다
func TestRelayStream_ClientDisconnectIsCancelled(t *testing.T) {
	h := &Handlers{now: time.Now, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), streamIdleLimit: time.Minute}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	x := &exchange{status: "success", permit: &limits.Permit{}, progress: newStreamProgress(apiChat, nil)}
	rec := httptest.NewRecorder()
	body := io.NopCloser(io.MultiReader(strings.NewReader(chatHello), failingReader{errors.New("context canceled")}))
	h.relayStream(rec, httptest.NewRequest("POST", "/", nil).WithContext(ctx), &http.Response{Body: body}, x, true, 0, nil)
	if x.status != "cancelled" || strings.Contains(rec.Body.String(), "error") {
		t.Errorf("기록 = %s, 본문 = %q", x.status, rec.Body)
	}
}
