package inference

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestRejectionCode(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"vLLM 문맥 초과", 400, `{"error":{"message":"This model's maximum context length is 4096 tokens. However, your prompt contains 5000 input tokens"}}`, codeContextLength},
		{"vLLM 엔진의 문맥 초과", 400, `{"error":{"message":"The decoder prompt (length 5000) is longer than the maximum model length of 4096."}}`, codeContextLength},
		{"OpenAI 코드", 400, `{"error":{"message":"too many","code":"context_length_exceeded"}}`, codeContextLength},
		{"필터", 400, `{"error":{"code":"content_filter","message":"filtered"}}`, codeContentFilter},
		{"역할 순서", 400, `{"error":{"message":"Conversation roles must alternate user/assistant/user/assistant/..."}}`, codeInvalidHistory},
		{"짝 없는 도구 결과", 400, `{"error":{"message":"messages with role 'tool' must be a response to a preceeding message with 'tool_calls'."}}`, codeInvalidHistory},
		{"본문이 큼", 413, ``, codeTooLarge},
		{"422 도 요청 탓", 422, `{"detail":"prompt is too long"}`, codeContextLength},
		{"모르는 400", 400, `{"error":{"message":"temperature must be non-negative"}}`, codeUpstreamError},
		{"5xx 는 문구를 보지 않음", 500, `maximum context length is`, codeUpstreamError},
	} {
		if got := rejectionCode(c.status, []byte(c.body)); got != c.want {
			t.Errorf("%s = %s, want %s", c.name, got, c.want)
		}
	}
}

// 첫 이벤트가 늦은 것, 도중에 느린 것, 마지막에 멈춘 것이 서로 다른 값으로 드러난다
func TestDiagnostics_TellWhereTheStreamStopped(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	x := &exchange{started: start}
	if x.diagnostics(start) != nil {
		t.Error("이벤트도 요청 ID 도 없는데 진단값이 있다")
	}
	for _, at := range []time.Duration{2 * time.Second, 3 * time.Second, 10 * time.Second} {
		x.events.observe(start.Add(at))
	}
	d := x.diagnostics(start.Add(11 * time.Second))
	if *d.FirstEventMS != 2000 || *d.MaxGapMS != 7000 || *d.TailGapMS != 1000 || d.Events != 3 {
		t.Errorf("도중에 느림 = 첫 %d 공백 %d 끝 %d 수 %d", *d.FirstEventMS, *d.MaxGapMS, *d.TailGapMS, d.Events)
	}
	d = x.diagnostics(start.Add(40 * time.Second))
	if *d.MaxGapMS != 30000 || *d.TailGapMS != 30000 {
		t.Errorf("끝에서 멈춤 = 공백 %d 끝 %d", *d.MaxGapMS, *d.TailGapMS)
	}
}

func TestRelayStream_CountsUpstreamEvents(t *testing.T) {
	got := relayed(t, apiChat, nil, chatRole+": ping\n\n"+chatHello, io.ErrUnexpectedEOF)
	if got.exchange.events.count != 2 || got.exchange.errorCode != "upstream_stream_interrupted" {
		t.Errorf("이벤트 %d개, 원인 %s", got.exchange.events.count, got.exchange.errorCode)
	}
}

func TestUpstreamRequestID_IsCapped(t *testing.T) {
	if got := upstreamRequestID(http.Header{"X-Request-Id": {strings.Repeat("a", 500)}}); len(got) != maxUpstreamRequestID {
		t.Errorf("길이 = %d", len(got))
	}
	if got := upstreamRequestID(http.Header{}); got != "" {
		t.Errorf("헤더가 없는데 %q", got)
	}
}

// 쿨다운 중에 끝난 다른 요청의 실패는 새로 들어간 것으로 세지 않는다
func TestCooldowns_ReportsOnlyNewCooldowns(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	c := NewCooldowns(func() time.Time { return now })
	s := RouterSettings{CooldownTime: 5 * time.Second}
	limited := attemptOutcome{status: 429}
	if !c.record("a", 2, limited, s) || c.record("a", 2, limited, s) {
		t.Error("첫 실패만 새 쿨다운이어야 한다")
	}
	now = now.Add(6 * time.Second)
	if !c.record("a", 2, limited, s) {
		t.Error("풀린 뒤의 실패는 새 쿨다운이다")
	}
	if c.record("b", 1, limited, s) {
		t.Error("배포가 하나면 쿨다운하지 않는다")
	}
}
