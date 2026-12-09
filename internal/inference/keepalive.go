package inference

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"time"
)

// SSE keepalive(설계 4.4, litellm common_request_processing.py _await_with_ttft_keepalive).
// 로컬 모델은 첫 토큰까지 오래 걸리고, 업스트림은 첫 토큰을 낼 때까지 응답 헤더를 주지 않는다. 그동안 게이트웨이가 한 바이트도 쓰지 않으면
// 앞단 프록시의 idle 타임아웃(nginx 기본 60초)에 멀쩡한 연결이 끊긴다. 간격을 정하면 그 간격 안에 업스트림이 답하지 않을 때
// 200 SSE 응답을 먼저 열고 ": ping" 주석을 보낸다. 그 대가로 뒤에 난 실패는 HTTP 상태가 아니라 SSE 프레임으로 간다. 그래서 litellm 처럼 기본은 끈다

var ssePing = []byte(": ping\n\n")

// keepaliveInterval 은 이 요청에 쓸 간격이다. 스트림이 아니면 0 이다. 아직 어느 배포로 갈지 모르므로,
// 부른 모델의 배포가 모두 같은 keepalive_seconds 를 가졌을 때만 그 값을 쓰고 아니면 전역 값을 쓴다. 0 이하는 끈다(litellm resolve_ttft_keepalive_interval)
func keepaliveInterval(stream bool, global time.Duration, group []Deployment) time.Duration {
	if !stream {
		return 0
	}
	interval := global
	if agreed, ok := agreedKeepalive(group); ok {
		interval = agreed
	}
	return max(interval, 0)
}

// agreedKeepalive 는 배포들이 모두 같은 keepalive_seconds 를 정했으면 그 값이다. 하나라도 다르거나 정하지 않았으면 ok=false
func agreedKeepalive(group []Deployment) (time.Duration, bool) {
	var agreed *float64
	for _, d := range group {
		v, ok := number(d.ExtraParams["keepalive_seconds"])
		if !ok || (agreed != nil && *agreed != v) {
			return 0, false
		}
		agreed = &v
	}
	if agreed == nil {
		return 0, false
	}
	return seconds(*agreed), true
}

// streamKeepalive 는 스트림 도중 청크 사이가 빌 때의 간격이다. 응답한 배포의 keepalive_seconds 가 먼저고(0 이하는 끔), 없으면 전역 값이다.
// 1~300초로 자른다(litellm proxy_server.py _resolve_keepalive_seconds). 첫 응답 전 간격은 자르지 않는 것도 litellm 과 같다
func streamKeepalive(global time.Duration, served Deployment) time.Duration {
	interval := global
	if v, ok := number(served.ExtraParams["keepalive_seconds"]); ok {
		interval = seconds(v)
	}
	if interval <= 0 {
		return 0
	}
	return min(max(interval, time.Second), 300*time.Second)
}

// lineRead 는 업스트림 본문에서 읽은 줄 하나다
type lineRead struct {
	line []byte
	err  error
}

// streamReader 는 업스트림 SSE 를 줄 단위로 읽는다. interval 이 있으면 그 시간 동안 줄이 없을 때 idle=true 로 돌아온다(읽기는 goroutine 이 이어 간다).
// stop 은 본문을 닫고 읽는 goroutine 이 끝나기를 기다린다. 그래서 goroutine 이 요청보다 오래 살지 않는다
func streamReader(body io.ReadCloser, interval time.Duration) (next func() (line []byte, idle bool, err error), stop func()) {
	reader := bufio.NewReaderSize(body, 64<<10)
	if interval <= 0 {
		next = func() ([]byte, bool, error) {
			line, err := reader.ReadBytes('\n')
			return line, false, err
		}
		return next, func() {}
	}
	reads, quit, finished := make(chan lineRead), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		for {
			line, err := reader.ReadBytes('\n')
			select {
			case reads <- lineRead{line, err}:
			case <-quit:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	timer := time.NewTimer(interval)
	next = func() ([]byte, bool, error) {
		timer.Reset(interval)
		select {
		case got := <-reads:
			return got.line, false, got.err
		case <-timer.C:
			return nil, true, nil
		}
	}
	stop = func() {
		timer.Stop()
		close(quit)
		_ = body.Close() // 막힌 읽기를 풀려고 닫는다. 닫기 오류는 쓸 데가 없다
		<-finished
	}
	return next, stop
}

// dispatched 는 dispatch 의 결과다
type dispatched struct {
	resp    *http.Response
	failure *upstreamFailure
	err     error
}

// dispatchKeepingAlive 는 dispatch 를 부르고, interval 안에 답이 없으면 응답을 열어 interval 마다 ping 을 보낸다.
// 응답을 열었으면 뒤 응답을 쓸 writer 로 openedStream 을 돌려준다(열지 않았으면 w 그대로). dispatch 가 끝날 때까지 기다리므로 goroutine 이 요청보다 오래 살지 않는다
func (h *Handlers) dispatchKeepingAlive(ctx context.Context, w http.ResponseWriter, req relayRequest, x *exchange, interval time.Duration) (http.ResponseWriter, dispatched) {
	if interval <= 0 {
		resp, failure, err := h.dispatch(ctx, req, x)
		return w, dispatched{resp, failure, err}
	}
	done := make(chan dispatched, 1)
	go func() {
		resp, failure, err := h.dispatch(ctx, req, x)
		done <- dispatched{resp, failure, err}
	}()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var opened *openedStream
	for {
		select {
		case result := <-done:
			if opened == nil {
				return w, result
			}
			return opened, result
		case <-ticker.C:
			if opened == nil {
				h.logger.Info("업스트림이 답하지 않아 SSE 응답을 먼저 열고 keepalive 를 보낸다", "interval", interval.String(), "model", req.requested)
				startSSE(w)
				opened = &openedStream{ResponseWriter: w}
			}
			// 쓰기가 실패하면 클라이언트가 끊은 것이다. 서버가 ctx 를 취소해 dispatch 도 곧 끝난다
			if _, err := w.Write(ssePing); err == nil {
				_ = http.NewResponseController(w).Flush()
			}
		}
	}
}

// startSSE 는 SSE 응답의 헤더를 쓰고 200 을 보낸다
func startSSE(w http.ResponseWriter) {
	header := w.Header()
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-cache")
	header.Set("Connection", "keep-alive")
	header.Set("X-Accel-Buffering", "no") // nginx 가 앞에 있어도 모으지 않게
	w.WriteHeader(http.StatusOK)
}

// openedStream 은 keepalive 로 200 SSE 응답을 이미 연 뒤의 writer 다. 상태 줄은 이미 나갔으므로 WriteHeader 는 상태를 보내지 않는다.
// SSE 가 아닌 본문(실패·스트림이 아닌 응답)은 모았다가 finish 에서 litellm 처럼 data 프레임 하나와 [DONE] 으로 보낸다(_relay_late_response)
type openedStream struct {
	http.ResponseWriter
	sse   bool // 뒤 응답이 SSE 라고 밝혔다(WriteHeader 때의 Content-Type)
	whole bytes.Buffer
}

func (o *openedStream) WriteHeader(int) {
	o.sse = strings.HasPrefix(o.Header().Get("Content-Type"), "text/event-stream")
}

func (o *openedStream) Write(p []byte) (int, error) {
	if o.sse {
		return o.ResponseWriter.Write(p)
	}
	return o.whole.Write(p)
}

// Unwrap 은 http.ResponseController 가 Flush 를 찾게 한다
func (o *openedStream) Unwrap() http.ResponseWriter { return o.ResponseWriter }

func (o *openedStream) finish() {
	body := bytes.TrimSpace(o.whole.Bytes())
	if o.sse || len(body) == 0 {
		return
	}
	var frames bytes.Buffer
	frames.WriteString("data: ")
	frames.Write(body)
	frames.WriteString("\n\ndata: [DONE]\n\n")
	if _, err := o.ResponseWriter.Write(frames.Bytes()); err == nil {
		_ = http.NewResponseController(o.ResponseWriter).Flush()
	}
}
