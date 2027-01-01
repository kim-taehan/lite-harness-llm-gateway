package inference

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"llm-gateway/internal/limits"
)

// 실패한 요청의 원인을 나중에 가르기 위한 값이다: 어디서 멈췄는지(eventTiming), 업스트림이 왜 거절했는지(rejectionCode),
// 재시도가 무엇을 흡수했는지(DispatchReport). 요청·응답의 글은 담지 않는다

// eventTiming 은 업스트림 이벤트가 온 시각들이다
type eventTiming struct {
	count       int
	first, last time.Time
	maxGap      time.Duration
}

func (t *eventTiming) observe(now time.Time) {
	if t.count == 0 {
		t.first = now
	} else {
		t.maxGap = max(t.maxGap, now.Sub(t.last))
	}
	t.last = now
	t.count++
}

// diagnostics 는 실패·취소한 요청의 진단값이다. 알려 줄 것이 없으면 nil 이다
func (x *exchange) diagnostics(ended time.Time) *limits.Diagnostics {
	if x.events.count == 0 && x.upstreamRequestID == "" {
		return nil
	}
	d := &limits.Diagnostics{Events: x.events.count, UpstreamRequestID: x.upstreamRequestID}
	if x.events.count > 0 {
		first, tail := x.events.first.Sub(x.started).Milliseconds(), ended.Sub(x.events.last).Milliseconds()
		longest := max(x.events.maxGap.Milliseconds(), tail) // 마지막 이벤트 뒤의 침묵도 공백이다
		d.FirstEventMS, d.MaxGapMS, d.TailGapMS = &first, &longest, &tail
	}
	return d
}

// maxUpstreamRequestID 는 저장하는 요청 ID 의 길이 상한이다. 헤더는 업스트림이 정하는 값이라 길이를 믿지 않는다
const maxUpstreamRequestID = 128

// upstreamRequestID 는 업스트림이 응답에 붙인 요청 ID 다. 업스트림 로그에서 같은 요청을 찾는 데 쓴다(vLLM 은 --enable-request-id-headers 를 켜야 준다)
func upstreamRequestID(header http.Header) string {
	id := header.Get("X-Request-Id")
	return id[:min(len(id), maxUpstreamRequestID)]
}

// 업스트림이 요청을 거절한 이유다(request_log 의 error_code). 클라이언트에는 업스트림 본문을 그대로 준다
const (
	codeContextLength  = "context_length_exceeded"
	codeContentFilter  = "content_filter"
	codeInvalidHistory = "invalid_history"
	codeTooLarge       = "request_too_large"
	codeUpstreamError  = "upstream_error"
)

// rejectionPhrases 는 오류 본문(소문자)에서 찾는 문구다. 문맥 초과와 필터는 litellm exception_mapping_utils.py 의 목록에
// vLLM 소스의 문구 셋("longer than the maximum model length of"·"exceeds model's maximum context length"·"exceeds the max_model_len")을 더했다
var rejectionPhrases = []struct {
	code    string
	phrases []string
}{
	{codeContextLength, []string{
		"context_length_exceeded", "maximum context length is", "longer than the maximum model length of",
		"exceeds model's maximum context length", "exceeds the max_model_len", "exceed context limit",
		"model's maximum context limit", "is longer than the model's context length", "exceeds the available context size",
		"input tokens exceed the configured limit", "exceeds the maximum number of tokens allowed",
		"exceeds the context window", "prompt is too long",
	}},
	{codeContentFilter, []string{
		"content_policy_violation", "content_filter", "responsibleaipolicyviolation", "rejected as a result of our safety system",
	}},
	{codeInvalidHistory, []string{
		"roles must alternate", "must be followed by tool messages", "no tool call found for function call output",
		"must be a response to a preceeding message", "must be a response to a preceding message", // preceeding 은 OpenAI 원문의 오타다
		"ids were found without `tool_result` blocks", "must have a corresponding `tool_result` block", "must have a corresponding `tool_use` block",
	}},
}

// rejectionCode 는 업스트림 오류 응답을 가른다. 요청 탓인 4xx 만 보고, 모르는 것은 upstream_error 로 둔다
func rejectionCode(status int, body []byte) string {
	switch status {
	case http.StatusRequestEntityTooLarge:
		return codeTooLarge
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
	default:
		return codeUpstreamError
	}
	text := strings.ToLower(string(body))
	for _, r := range rejectionPhrases {
		for _, phrase := range r.phrases {
			if strings.Contains(text, phrase) {
				return r.code
			}
		}
	}
	return codeUpstreamError
}

// FailedAttempt 는 실패한 업스트림 호출 한 번이다
type FailedAttempt struct {
	Model  string
	Status string // 업스트림 HTTP 상태, 연결하지 못했으면 "connection"
	Cooled bool   // 이 실패로 배포가 쿨다운에 들어갔다
}

// DispatchReport 는 요청 하나를 업스트림에 보낸 결과다(지표용)
type DispatchReport struct {
	Model     string // 클라이언트가 부른 모델
	Retries   int
	Fallbacks int
	Failed    []FailedAttempt
	Recovered bool // 실패가 있었어도 결국 성공 응답을 받았다
}

// OnDispatch 는 요청을 보낸 결과가 정해질 때마다 부를 함수를 정한다. 요청을 받기 전에 한 번 정한다
func (h *Handlers) OnDispatch(f func(DispatchReport)) { h.onDispatch = f }

func (h *Handlers) reportDispatch(requested string, x *exchange, recovered bool) {
	if h.onDispatch != nil {
		h.onDispatch(DispatchReport{Model: requested, Retries: x.attemptedRetries, Fallbacks: x.attemptedFallbacks, Failed: x.failedAttempts, Recovered: recovered})
	}
}

// addFailedAttempt 는 실패한 호출을 남긴다. 보내기 전에 게이트웨이 쪽에서 실패한 것은 업스트림 호출이 아니라 세지 않는다
func (x *exchange) addFailedAttempt(model string, o attemptOutcome, cooled bool) {
	if o.internal {
		return
	}
	status := "connection"
	if !o.connError {
		status = strconv.Itoa(o.status)
	}
	x.failedAttempts = append(x.failedAttempts, FailedAttempt{Model: model, Status: status, Cooled: cooled})
}
