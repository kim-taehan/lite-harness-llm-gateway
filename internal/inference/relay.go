package inference

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"llm-gateway/internal/auth"
	"llm-gateway/internal/core"
	"llm-gateway/internal/limits"
)

// usageSink 는 사용량을 받는 곳이다(limits.UsageRecorder). 막히지 않아야 한다
type usageSink interface {
	Record(limits.UsageEvent)
}

// exchange 는 요청 하나를 중계하며 사용량을 모은다
type exchange struct {
	requestID  string
	started    time.Time
	principal  auth.Principal
	deployment Deployment // 마지막으로 보낸 배포(폴백했으면 폴백 모델의 배포)
	model      string     // 실제로 처리한 모델. 폴백하지 않았으면 클라이언트가 부른 모델이다
	// 재시도·폴백 횟수(litellm x-litellm-attempted-retries·fallbacks 헤더)
	attemptedRetries   int
	attemptedFallbacks int
	firstToken         *time.Time
	chunks             int // 내용이 있는 청크 수. usage 를 받기 전에 끊기면 이것으로 어림한다
	usage              *upstreamUsage
	progress           streamProgress // 스트림이 제대로 끝났는지(streamend.go)
	status             string
	httpStatus         int
	errorCode          string
	permit             *limits.Permit
	capture            *bodyCapture // 본문 저장을 켰을 때만 있다
	sessionID          string
	// leaveDeployment 는 성공한 배포의 진행 중 표시(least-busy)를 지운다. 응답을 다 보내거나 끊긴 뒤 부른다
	leaveDeployment func()
}

// upstreamUsage 는 두 모양을 함께 읽는다: Chat Completions·Embeddings(prompt/completion), Responses(input/output)
type upstreamUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
}

func (u upstreamUsage) tokens() (prompt, completion int) {
	return u.PromptTokens + u.InputTokens, u.CompletionTokens + u.OutputTokens
}

// keepingInput 은 스트림의 나중 usage 다. Anthropic 스트림은 입력 토큰을 message_start 에, 출력 토큰을 message_delta 에 나눠 싣고
// message_delta 에는 입력이 빠질 수 있어, 나중 usage 에 입력이 없으면 앞에서 받은 입력을 잇는다
func keepingInput(earlier, later *upstreamUsage) *upstreamUsage {
	if earlier == nil || later.PromptTokens != 0 || later.InputTokens != 0 {
		return later
	}
	merged := *later
	merged.PromptTokens, merged.InputTokens = earlier.PromptTokens, earlier.InputTokens
	return &merged
}

// upstreamAPI 는 중계할 OpenAI API 하나다
type upstreamAPI struct {
	path string
	// injectUsage 면 스트림에 stream_options.include_usage 를 켠다(Chat Completions). Responses 는 completed 이벤트에 늘 usage 가 있다
	injectUsage bool
}

var (
	apiChat       = upstreamAPI{path: "chat/completions", injectUsage: true}
	apiResponses  = upstreamAPI{path: "responses"}
	apiEmbeddings = upstreamAPI{path: "embeddings"}
	// apiMessages 는 Anthropic Messages 다. 업스트림(vLLM)의 /v1/messages 에 그대로 보낸다(messages.go)
	apiMessages    = upstreamAPI{path: "messages"}
	apiCountTokens = upstreamAPI{path: "messages/count_tokens"}
)

// relayRequest 는 중계할 요청 하나다. requested 는 클라이언트가 부른 이름이고, body["model"] 은 보낼 때마다 그 배포의 업스트림 이름으로 바뀐다
type relayRequest struct {
	api       upstreamAPI
	body      map[string]any
	requested string
	stream    bool
	permit    *limits.Permit
	// active 는 지금 쓸 수 있는 배포 전부다(예산을 다 쓴 프로바이더의 것은 뺐다). 폴백 모델의 배포도 여기서 고른다
	active []Deployment
	// 요청 본문의 disable_fallbacks·mock_testing_fallbacks(litellm 과 같은 이름)
	disableFallbacks bool
	mockFallbacks    bool
	// guardrails 는 이 요청에 적용된 가드레일이다. 응답은 이 가운데 post_call 로 검사한다(스트림은 Chat Completions 만. litellm 과 같다)
	guardrails []*Guardrail
	sessionID  string // 요청이 밝힌 대화 id(session.go). 없으면 빈 문자열
}

// relay 는 업스트림에 보내고 응답을 그대로 흘려 준다. 실패하면 응답을 쓰기 전까지 다른 배포·폴백 모델로 다시 보낸다(failover.go).
// 클라이언트가 끊으면 r.Context() 가 취소되어 업스트림 요청도 끊긴다(설계 4.2). 끝나면(끊겨도) 사용량을 기록한다
func (h *Handlers) relay(w http.ResponseWriter, r *http.Request, req relayRequest) {
	body, api, permit := req.body, req.api, req.permit
	p, _ := auth.PrincipalFrom(r.Context())
	x := &exchange{requestID: core.NewUUID(), started: h.now(), principal: p, model: req.requested, status: "success", httpStatus: 200, permit: permit,
		sessionID: req.sessionID, progress: newStreamProgress(api, body)}
	// litellm 과 같은 이름의 요청 ID 헤더(설계 11.3)
	w.Header().Set("x-litellm-call-id", x.requestID)
	for name, value := range permit.Headers() {
		w.Header().Set(name, value)
	}
	defer func() { h.record(r, x) }()
	defer func() {
		if x.leaveDeployment != nil {
			x.leaveDeployment()
		}
	}()

	if h.bodyLog.Enabled(r.Context()) {
		x.capture = newBodyCapture(api, body, req.requested) // usage 청크를 켜기 전, 클라이언트가 보낸 모습으로 뜬다
	}
	clientWantsUsage := requestUsageChunk(body, api, req.stream)
	globalKeepalive := h.router.Current(r.Context()).Keepalive
	interval := keepaliveInterval(req.stream, globalKeepalive, deploymentsOf(req.active, req.requested))
	w, result := h.dispatchKeepingAlive(r.Context(), w, req, x, interval)
	if opened, ok := w.(*openedStream); ok {
		defer opened.finish()
	}
	resp, failure, err := result.resp, result.failure, result.err
	// keepalive 로 응답을 먼저 열었으면 헤더가 이미 나가 이 두 헤더는 실리지 않는다(litellm 도 같다)
	w.Header().Set("x-litellm-attempted-retries", strconv.Itoa(x.attemptedRetries))
	w.Header().Set("x-litellm-attempted-fallbacks", strconv.Itoa(x.attemptedFallbacks))
	switch {
	case err != nil:
		x.cancel()
		return
	case failure != nil:
		h.writeFailure(w, x, failure)
		return
	}
	defer resp.Body.Close()

	if !req.stream || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		h.relayWhole(r.Context(), w, resp, x, api, req.guardrails)
		return
	}
	var guard *streamGuard
	if api == apiChat {
		guard = newStreamGuard(req.guardrails)
	}
	h.relayStream(w, r, resp, x, clientWantsUsage, streamKeepalive(globalKeepalive, x.deployment), guard)
}

// writeFailure 는 모든 시도가 실패했을 때의 응답이다. 업스트림이 오류로 답했으면 그 본문을 그대로, 아니면 게이트웨이 문구로 답한다
func (h *Handlers) writeFailure(w http.ResponseWriter, x *exchange, f *upstreamFailure) {
	status, body, isUpstream := f.response()
	if isUpstream {
		x.fail(status, "upstream_error")
		if x.capture != nil {
			x.capture.setResponse(body)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return
	}
	e := core.ProxyError{Status: status, Type: "server_error", Param: nil, Message: f.message()}
	code := "upstream_unavailable"
	switch {
	case f.mock:
		code = "mock_fallback"
	case f.outcome.internal:
		code = "internal_error"
	case f.coolingFor > 0:
		e.Type, code = "all_deployments_in_cooldown", "no_deployments_available"
		e.Headers = map[string]string{"retry-after": strconv.Itoa(int(f.coolingFor))}
	}
	x.fail(status, code)
	if x.capture != nil {
		x.capture.setError(e)
	}
	e.Write(w)
}

// requestUsageChunk 는 스트림이면 업스트림이 마지막에 usage 청크를 주도록 켠다(body 를 고친다).
// 클라이언트가 켜지 않았으면 그 청크는 걸러 내야 하므로 클라이언트가 원했는지를 돌려준다(설계 4.4)
func requestUsageChunk(body map[string]any, api upstreamAPI, stream bool) (clientWantsUsage bool) {
	if !stream || !api.injectUsage {
		return true
	}
	options, _ := body["stream_options"].(map[string]any)
	if options == nil {
		options = map[string]any{}
	}
	clientWantsUsage, _ = options["include_usage"].(bool)
	options["include_usage"] = true
	body["stream_options"] = options
	return clientWantsUsage
}

// send 는 업스트림을 부르는 단 하나의 지점이다(추론 중계와 헬스 체크가 같이 쓴다). 주소 조립·헤더·(뒤에 붙일) 업스트림 인증이
// 여기에만 있다. 클라이언트의 Authorization 은 업스트림에 넘기지 않는다(설계 5장 4번). 배포에 저장한 업스트림 키가 있으면 그것만 붙인다
func (h *Handlers) send(ctx context.Context, d Deployment, path string, payload []byte) (*http.Response, error) {
	key, err := h.deployments.upstreamKey(d)
	if err != nil {
		return nil, fmt.Errorf("%w: 배포 %s: %w", errUpstreamKey, d.ID, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.endpoint(path), bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	return h.upstream.Do(req)
}

func (x *exchange) fail(status int, code string) {
	x.status, x.httpStatus, x.errorCode = "error", status, code
}

// cancel 은 클라이언트가 끊은 요청이다. litellm 처럼 499 로 남긴다(설계 4.4)
func (x *exchange) cancel() {
	x.status, x.httpStatus = "cancelled", 499
}

// relayWhole 은 성공한 스트림이 아닌 응답이다. model 을 처리한 모델 이름으로 되돌린다(설계 5장 1번)
func (h *Handlers) relayWhole(ctx context.Context, w http.ResponseWriter, resp *http.Response, x *exchange, api upstreamAPI, guardrails []*Guardrail) {
	data, err := io.ReadAll(resp.Body)
	if err != nil && ctx.Err() != nil {
		x.cancel() // 본문을 받는 중에 클라이언트가 끊었다. 업스트림 오류로 세지 않는다
		return
	}
	if err != nil {
		x.fail(502, "upstream_error")
		core.ProxyError{Status: 502, Type: "server_error", Message: "Upstream response could not be read."}.Write(w)
		return
	}
	now := h.now()
	x.firstToken = &now
	var parsed struct {
		Usage *upstreamUsage `json:"usage"`
	}
	if json.Unmarshal(data, &parsed) == nil {
		x.usage = parsed.Usage
	}
	data = withModel(data, x.model)
	// 토큰은 이미 썼으므로 사용량은 그대로 남기고, 막힌 응답만 400 으로 바꿔 돌려준다
	checked, err := applyToResponse(guardrails, data, api)
	var blocked *BlockedError
	if errors.As(err, &blocked) {
		x.fail(400, "guardrail_blocked")
		h.guardrails.blocked(blocked.Guardrail, blocked.Mode)
		if x.capture != nil {
			x.capture.setError(blocked.ProxyError())
		}
		blocked.ProxyError().Write(w)
		return
	}
	data = checked
	if x.capture != nil {
		x.capture.setResponse(data)
	}
	var prompt, completion int
	if x.usage != nil {
		prompt, completion = x.usage.tokens()
	}
	responseCost := cost(x.deployment, prompt, completion)
	h.setLitellmHeaders(w.Header(), x, &responseCost)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}

// relayStream 은 SSE 를 줄 단위로 읽어 바로 쓰고 이벤트마다 내보낸다. 모아서 보내지 않는다(설계 4.4).
// keepalive 가 있으면 업스트림이 그 시간 동안 조용할 때 이벤트 사이에 ": ping" 을 끼운다.
// guard 가 있으면 모델이 쓴 글을 가려 보내고, 막아야 하면 업스트림을 끊고 오류 이벤트로 끝낸다
func (h *Handlers) relayStream(w http.ResponseWriter, r *http.Request, resp *http.Response, x *exchange, clientWantsUsage bool, keepalive time.Duration, guard *streamGuard) {
	h.setLitellmHeaders(w.Header(), x, nil) // 비용은 스트림이 끝나야 알므로 싣지 않는다
	startSSE(w)
	out := newSSEWriter(w)

	next, stop := streamReader(&idleLimitedBody{body: resp.Body, limit: h.streamIdleLimit}, keepalive)
	defer stop()
	for {
		line, idle, err := next()
		if idle {
			if out.ping() != nil {
				x.cancel()
				return
			}
			continue
		}
		if err != nil && !wholeLine(line) {
			line = nil // 줄 가운데서 끊겼다. 잘린 JSON 을 보내면 클라이언트가 뒤의 오류 이벤트 대신 파싱 오류를 본다
		}
		if len(line) > 0 {
			fixed, keep, blocked := h.streamLine(line, x, clientWantsUsage, guard)
			if blocked != nil {
				h.blockStream(w, x, blocked)
				out.flush()
				return // defer 가 업스트림 본문을 닫아 업스트림도 끊긴다
			}
			if x.progress.closing && x.progress.empty() {
				h.failStream(out, x, streamEmpty, err) // 끝 표시를 보내면 클라이언트가 빈 답을 정상으로 받는다
				return
			}
			if !keep {
				out.drop()
			} else if out.write(fixed) != nil {
				x.cancel()
				return // 클라이언트가 끊었다. defer 가 업스트림 본문을 닫는다
			}
		}
		if err != nil {
			if r.Context().Err() != nil {
				x.cancel()
				return
			}
			if failure := x.progress.failureAtEnd(err); failure != nil {
				h.failStream(out, x, *failure, err)
				return
			}
			if x.progress.failed {
				x.fail(502, "upstream_error")
			}
			out.end()
			return
		}
	}
}

// sseWriter 는 SSE 줄을 클라이언트에 쓰고 이벤트 끝(빈 줄)마다 내보낸다.
// 걸러 낸 이벤트는 끝 빈 줄까지 보내지 않고, ping 은 이벤트 사이에만 끼운다
type sseWriter struct {
	w         http.ResponseWriter
	flusher   *http.ResponseController
	skipBlank bool // 바로 앞 이벤트를 걸러 냈다. 그 이벤트의 끝 빈 줄도 보내지 않는다
	// atBoundary 는 마지막으로 쓴 줄이 이벤트 끝이라는 뜻이다. ping 을 이벤트 한가운데 끼우지 않는다
	atBoundary bool
	// event 는 아직 보내지 않은 "event:" 줄이다. data 줄과 함께 보내야, 그 이벤트를 오류로 바꿀 때 이름만 먼저 나가 있지 않다
	event []byte
}

func newSSEWriter(w http.ResponseWriter) *sseWriter {
	return &sseWriter{w: w, flusher: http.NewResponseController(w), atBoundary: true}
}

// drop 은 지금 이벤트를 보내지 않는다고 표시한다
func (s *sseWriter) drop() { s.skipBlank, s.event = true, nil }

// write 는 한 줄을 쓴다. 쓰기 오류는 클라이언트가 끊었다는 뜻이다
func (s *sseWriter) write(line []byte) error {
	blank := len(bytes.TrimSpace(line)) == 0
	if s.skipBlank {
		s.skipBlank = false
		if blank {
			return nil
		}
	}
	if bytes.HasPrefix(line, []byte("event:")) {
		s.event = append(s.event, line...)
		return nil
	}
	if len(s.event) > 0 {
		line, s.event = append(s.event, line...), nil
	}
	if _, err := s.w.Write(line); err != nil {
		return err
	}
	s.atBoundary = blank
	if blank {
		s.flush()
	}
	return nil
}

// ping 은 이벤트 사이일 때만 ": ping" 을 쓰고 내보낸다
func (s *sseWriter) ping() error {
	if !s.atBoundary {
		return nil
	}
	if _, err := s.w.Write(ssePing); err != nil {
		return err
	}
	s.flush()
	return nil
}

// end 는 스트림을 끝낸다. 업스트림이 마지막 이벤트의 빈 줄을 빼먹었으면 채운다. 빈 줄이 없으면 클라이언트가 그 이벤트를 버린다
func (s *sseWriter) end() {
	if !s.atBoundary {
		_, _ = s.w.Write([]byte("\n")) // 마지막 쓰기다. 실패는 클라이언트가 끊은 것이라 할 일이 없다
	}
	s.flush()
}

// replaceEvent 는 보내다 만 이벤트를 닫고 frames 로 스트림을 끝낸다
func (s *sseWriter) replaceEvent(frames []byte) {
	s.event = nil
	s.end()
	_, _ = s.w.Write(frames) // 마지막 쓰기다. 실패는 클라이언트가 끊은 것이라 할 일이 없다
	s.flush()
}

func (s *sseWriter) flush() {
	_ = s.flusher.Flush() // 내보내기 실패는 클라이언트가 끊은 것이고, 다음 쓰기가 오류로 알린다
}

// streamLine 은 SSE 한 줄을 고친다: model 을 요청 이름으로, usage 를 기록하고, guard 가 있으면 모델이 쓴 글을 가린다.
// keep=false 면 보내지 않는다(클라이언트가 원하지 않은 usage 청크). 가드레일이 막으면 BlockedError 다
func (h *Handlers) streamLine(line []byte, x *exchange, clientWantsUsage bool, guard *streamGuard) ([]byte, bool, *BlockedError) {
	payload, ok := dataOf(line)
	if !ok {
		return line, true, nil
	}
	x.progress.observe(payload)
	if isDone(payload) {
		return []byte("data: [DONE]\n"), true, nil
	}
	var chunk struct {
		Choices  []json.RawMessage `json:"choices"`
		Usage    *upstreamUsage    `json:"usage"`
		Delta    json.RawMessage   `json:"delta"` // Responses 의 *.delta 이벤트
		Response *struct {
			Usage *upstreamUsage `json:"usage"`
		} `json:"response"` // Responses 의 response.completed 이벤트
		Message *struct {
			Usage *upstreamUsage `json:"usage"`
		} `json:"message"` // Anthropic Messages 의 message_start 이벤트(입력 토큰)
	}
	if json.Unmarshal(payload, &chunk) == nil {
		if guard != nil && len(chunk.Choices) > 0 {
			filtered, blocked := guard.filter(payload)
			if blocked != nil {
				return nil, false, blocked
			}
			payload = filtered
		}
		if x.capture != nil {
			x.capture.addChunk(payload)
		}
		if chunk.Response != nil && chunk.Response.Usage != nil {
			x.usage = chunk.Response.Usage
		}
		if chunk.Message != nil && chunk.Message.Usage != nil {
			x.usage = chunk.Message.Usage
		}
		if len(chunk.Choices) > 0 || len(chunk.Delta) > 0 {
			x.chunks++
			if x.firstToken == nil {
				now := h.now()
				x.firstToken = &now
			}
		}
		if chunk.Usage != nil {
			x.usage = keepingInput(x.usage, chunk.Usage)
			if len(chunk.Choices) == 0 && !clientWantsUsage {
				return nil, false, nil
			}
		}
	}
	return append(append([]byte("data: "), withModel(payload, x.model)...), '\n'), true, nil
}

// dataOf 는 SSE data 줄의 값이다. "data:" 뒤 공백은 있어도 없어도 된다(SSE 표준)
func dataOf(line []byte) (payload []byte, ok bool) {
	payload, ok = bytes.CutPrefix(line, []byte("data:"))
	return bytes.TrimRight(bytes.TrimPrefix(payload, []byte(" ")), "\r\n"), ok
}

// wholeLine 은 줄바꿈까지 왔거나, 줄바꿈만 빠지고 값은 온전한 줄이다
func wholeLine(line []byte) bool {
	if bytes.HasSuffix(line, []byte("\n")) {
		return true
	}
	payload, ok := dataOf(line)
	return ok && (isDone(payload) || json.Valid(payload))
}

// blockStream 은 가드레일이 스트림 도중에 막았을 때다. 응답은 이미 200 으로 열렸으므로 litellm 처럼 오류를 이벤트로 보내고 끝낸다.
// 걸린 글은 오류에 싣지 않는다
func (h *Handlers) blockStream(w http.ResponseWriter, x *exchange, blocked *BlockedError) {
	x.fail(400, "guardrail_blocked")
	h.guardrails.blocked(blocked.Guardrail, blocked.Mode)
	e := blocked.ProxyError()
	if x.capture != nil {
		x.capture.setError(e)
	}
	event, _ := json.Marshal(e.Body()) // 문자열·숫자로만 된 값이라 실패하지 않는다
	_, _ = w.Write(append(append([]byte("data: "), event...), "\n\ndata: [DONE]\n\n"...))
}

// record 는 사용량을 채널에 넣는다. 끊긴 요청도 그때까지의 부분 사용량을 남긴다(설계 4.2)
func (h *Handlers) record(r *http.Request, x *exchange) {
	if r.Context().Err() != nil && x.status == "success" {
		x.cancel()
	}
	event := limits.UsageEvent{
		RequestID: x.requestID, CreatedAt: x.started, KeyToken: x.principal.KeyToken, UserID: x.principal.UserID, TeamID: x.principal.TeamID, ProjectID: x.principal.ProjectID, OrganizationID: x.principal.OrganizationID,
		Model: x.model, DeploymentID: x.deployment.ID, Provider: x.deployment.Provider, Status: x.status, HTTPStatus: x.httpStatus, ErrorCode: x.errorCode,
		LatencyMS: int(h.now().Sub(x.started).Milliseconds()), SessionID: x.sessionID,
	}
	if x.permit != nil {
		event.EndUserID, event.Tags = x.permit.EndUserID(), x.permit.Tags()
	}
	if x.usage != nil {
		event.PromptTokens, event.CompletionTokens = x.usage.tokens()
	} else if x.chunks > 0 {
		// usage 를 받기 전에 끊겼다. 내용 청크 하나를 토큰 하나로 어림한다(Ollama 는 청크마다 토큰 하나를 보낸다)
		event.CompletionTokens, event.Estimated = x.chunks, true
	}
	if x.firstToken != nil {
		ms := int(x.firstToken.Sub(x.started).Milliseconds())
		event.TTFTMS = &ms
	}
	event.Cost = cost(x.deployment, event.PromptTokens, event.CompletionTokens)
	if x.capture != nil {
		event.Body = x.capture.finish(x.model)
	}
	// 요청이 끊긴 뒤에도 토큰은 정산해야 한다
	x.permit.AddTokens(context.WithoutCancel(r.Context()), event.PromptTokens+event.CompletionTokens)
	h.usage.Record(event)
}

// cost 는 배포에 넣은 단가로 계산한다. 단가가 없으면 0 이다(설계 7장: 가격표를 내려받지 않는다)
func cost(d Deployment, prompt, completion int) float64 {
	var total float64
	if d.InputCostPerToken != nil {
		total += *d.InputCostPerToken * float64(prompt)
	}
	if d.OutputCostPerToken != nil {
		total += *d.OutputCostPerToken * float64(completion)
	}
	return total
}

// withModel 은 JSON 객체의 model 을 바꾼다. 객체가 아니면 그대로 둔다
func withModel(data []byte, model string) []byte {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber() // 숫자를 float 로 바꿔 값이 달라지지 않게
	var obj map[string]any
	if err := decoder.Decode(&obj); err != nil {
		return data
	}
	changed := false
	if _, has := obj["model"]; has {
		obj["model"] = model
		changed = true
	}
	// Responses 스트림 이벤트는 response 객체 안에, Anthropic message_start 는 message 객체 안에 model 이 있다
	for _, key := range []string{"response", "message"} {
		if inner, ok := obj[key].(map[string]any); ok {
			if _, has := inner["model"]; has {
				inner["model"] = model
				changed = true
			}
		}
	}
	if !changed {
		return data
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return data
	}
	return out
}
