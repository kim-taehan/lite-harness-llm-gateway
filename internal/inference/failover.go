package inference

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// 재시도·폴백(litellm router.py 의 async_function_with_fallbacks·async_function_with_retries). 한 요청은
// 부른 모델 → 폴백 모델 순으로 가고, 모델마다 num_retries 번까지 다시 보낸다. 다시 보낼 때는 이미 실패한 배포를 먼저 피한다.
// 응답을 쓰기 시작한 뒤(스트림의 첫 조각이 나간 뒤)에는 다시 보내지 않는다: 여기서 고르는 것은 업스트림이 성공 상태로 답할 때까지다

const (
	initialRetryDelay = 500 * time.Millisecond // litellm INITIAL_RETRY_DELAY
	maxRetryDelay     = 8 * time.Second        // litellm MAX_RETRY_DELAY
	maxErrorBody      = 1 << 20
)

// nextStep 은 실패한 시도 다음에 할 일이다
type nextStep int

const (
	retrySameModel nextStep = iota // 같은 모델의 배포로 다시
	tryNextModel                   // 이 모델은 그만두고 폴백 모델로
	giveUp                         // 요청 자체의 문제(400 등)라 폴백해도 같다. 이 응답을 돌려준다
)

// nextAfter 는 litellm should_retry_this_error 의 분류다. 408·409·429·5xx·연결 오류는 다시 보내고, 401·403 은 배포가 둘 이상일 때만,
// 404 는 다시 보내지 않는다. 그 밖의 4xx(잘못된 요청)는 litellm 은 폴백하지만 우리는 폴백하지 않는다(다른 모델에도 같은 요청이라 같은 이유로 실패한다)
func nextAfter(o attemptOutcome, groupSize int) nextStep {
	switch {
	case o.internal:
		return giveUp
	case o.connError, o.status == 408, o.status == 409, o.status == 429, o.status >= 500:
		return retrySameModel
	case o.status == 401, o.status == 403:
		if groupSize > 1 {
			return retrySameModel
		}
		return tryNextModel
	case o.status == 402, o.status == 404:
		return tryNextModel
	}
	return giveUp
}

// upstreamFailure 는 마지막으로 실패한 시도다. 모든 시도가 실패하면 이것을 클라이언트에 돌려준다
type upstreamFailure struct {
	outcome    attemptOutcome
	body       []byte        // 업스트림 오류 본문
	retryAfter time.Duration // 업스트림이 준 Retry-After(60초 이하만)
	model      string
	step       nextStep
	coolingFor float64  // 모델의 배포가 모두 쿨다운이라 보내지 못했다(남은 초)
	mock       bool     // mock_testing_fallbacks 로 일부러 낸 실패
	fallbacks  []string // mock 실패의 메시지에 넣을 폴백 모델
}

// dispatch 는 업스트림이 성공 상태로 답할 때까지 배포·모델을 바꿔 가며 보낸다. 성공하면 본문을 읽지 않은 응답을,
// 아니면 마지막 실패를 돌려준다. 클라이언트가 끊으면 ctx 오류다
func (h *Handlers) dispatch(ctx context.Context, req relayRequest, x *exchange) (opened *http.Response, failed *upstreamFailure, err error) {
	defer func() { h.reportDispatch(req.requested, x, opened != nil) }()
	settings := h.router.Current(ctx)
	models := []string{req.requested}
	if !req.disableFallbacks {
		models = append(models, settings.fallbacksFor(req.requested)...)
	}
	var last *upstreamFailure
	for i, model := range models {
		if i == 0 && req.mockFallbacks {
			last = &upstreamFailure{mock: true, model: model, fallbacks: models[1:], step: tryNextModel}
			continue
		}
		group := deploymentsOf(req.active, model)
		if len(group) == 0 {
			continue // 폴백 모델에 배포가 없다(지웠거나 이름이 틀렸다)
		}
		if i > 0 {
			x.attemptedFallbacks++
		}
		resp, failure, err := h.tryModel(ctx, req, x, model, group, settings)
		if err != nil || resp != nil {
			return resp, nil, err
		}
		last = failure
		if failure.step == giveUp {
			break
		}
	}
	if last == nil {
		last = &upstreamFailure{model: req.requested, step: giveUp}
	}
	return nil, last, nil
}

// tryModel 은 한 모델의 배포에 num_retries 번까지 다시 보낸다
func (h *Handlers) tryModel(ctx context.Context, req relayRequest, x *exchange, model string, group []Deployment, s RouterSettings) (*http.Response, *upstreamFailure, error) {
	tried := map[string]bool{}
	var last *upstreamFailure
	for attempt := 0; attempt <= s.NumRetries; attempt++ {
		candidates, coolingFor := h.cooldowns.available(group)
		if len(candidates) == 0 {
			if last == nil {
				last = &upstreamFailure{model: model, coolingFor: coolingFor}
			}
			last.step = tryNextModel
			return nil, last, nil
		}
		if attempt > 0 {
			x.attemptedRetries++
			if err := h.wait(ctx, retryDelay(last, len(group), attempt, s)); err != nil {
				return nil, nil, err
			}
		}
		d := chooseDeployment(candidates, tried, h.picker(ctx, s.RoutingStrategy, model))
		tried[d.ID] = true
		x.deployment, x.model = d, model
		leave := h.enter(ctx, s.RoutingStrategy, model, d)
		resp, outcome := h.attempt(ctx, req, d)
		if ctx.Err() != nil {
			leave()
			if resp != nil {
				resp.Body.Close()
			}
			return nil, nil, ctx.Err()
		}
		x.upstreamRequestID = ""
		if resp != nil {
			x.upstreamRequestID = upstreamRequestID(resp.Header)
		}
		cooled := false
		if !outcome.internal {
			cooled = h.cooldowns.record(d.ID, len(group), outcome, s)
		}
		if !outcome.failed() {
			x.leaveDeployment = leave // 응답을 다 보낸 뒤 relay 가 부른다
			return resp, nil, nil
		}
		x.addFailedAttempt(model, outcome, cooled)
		leave()
		last = failureFrom(resp, outcome, model, h.now())
		last.step = nextAfter(outcome, len(group))
		if outcome.internal {
			h.logger.Error("업스트림에 보내기 전에 실패했다(배포 설정 확인)", "model", model, "deployment", d.ID, "err", outcome.err)
		} else {
			h.logger.Warn("업스트림 호출 실패", "model", model, "deployment", d.ID, "status", outcome.status, "conn_error", outcome.connError,
				"err", outcome.err, "attempt", attempt+1)
		}
		if last.step != retrySameModel {
			return nil, last, nil
		}
	}
	last.step = tryNextModel
	return nil, last, nil
}

// attempt 는 배포 하나에 한 번 보낸다. body 의 model 을 그 배포의 업스트림 이름으로 바꿔 보낸다
func (h *Handlers) attempt(ctx context.Context, req relayRequest, d Deployment) (*http.Response, attemptOutcome) {
	req.body["model"] = d.UpstreamModel
	payload, err := json.Marshal(req.body)
	if err != nil {
		return nil, attemptOutcome{internal: true, err: err}
	}
	resp, err := h.send(ctx, d, req.api.path, payload)
	switch {
	case errors.Is(err, errUpstreamKey):
		return nil, attemptOutcome{internal: true, err: err}
	case err != nil:
		return nil, attemptOutcome{connError: true, err: err}
	}
	if req.usageInjected && rejectsStreamOptions(resp) {
		resp.Body.Close()
		h.logger.Warn("업스트림이 stream_options 를 거절해 빼고 다시 보낸다. 사용량은 어림한다", "deployment", d.ID)
		plain := req
		plain.body, plain.usageInjected = maps.Clone(req.body), false // 다음 배포는 받을 수 있으니 원래 본문은 그대로 둔다
		delete(plain.body, "stream_options")
		return h.attempt(ctx, plain, d)
	}
	return resp, attemptOutcome{status: resp.StatusCode}
}

// rejectsStreamOptions 는 업스트림이 stream_options 를 몰라서 거절했다는 뜻이다. 클라이언트가 아니라 우리가 넣은 칸이라
// 그대로 돌려주면 그 모델의 스트림이 모두 실패한다. 오류 본문은 읽은 뒤 되돌려 놓는다
func rejectsStreamOptions(resp *http.Response) bool {
	if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusUnprocessableEntity {
		return false
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody)) // 읽다 끊겨도 받은 만큼으로 판단한다
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return bytes.Contains(body, []byte("stream_options"))
}

// errUpstreamKey 는 배포에 저장한 업스트림 키를 풀지 못했다(마스터 키가 바뀌었거나 값이 깨졌다)
var errUpstreamKey = errors.New("업스트림 키를 풀지 못했다")

// failureFrom 은 실패한 응답의 본문을 읽고 닫는다
func failureFrom(resp *http.Response, o attemptOutcome, model string, now time.Time) *upstreamFailure {
	f := &upstreamFailure{outcome: o, model: model}
	if resp == nil {
		return f
	}
	defer resp.Body.Close()
	f.body, _ = io.ReadAll(io.LimitReader(resp.Body, maxErrorBody)) // 읽다 끊겨도 받은 만큼만 돌려준다
	f.retryAfter = retryAfter(resp.Header.Get("Retry-After"), now)
	return f
}

// retryAfter 는 Retry-After 가 말하는 기다림이다. 초와 날짜 두 모양을 읽고, litellm 처럼 0초 초과 60초 이하가 아니면 없는 것으로 친다
func retryAfter(header string, now time.Time) time.Duration {
	var wait time.Duration
	if secs, err := strconv.Atoi(strings.TrimSpace(header)); err == nil {
		wait = time.Duration(secs) * time.Second
	} else if at, err := http.ParseTime(header); err == nil {
		wait = at.Sub(now)
	}
	if wait <= 0 || wait > time.Minute {
		return 0
	}
	return wait
}

// retryDelay 는 litellm _time_to_sleep_before_retry 다. 배포가 둘 이상이면(쿨다운이 아닌 배포가 남아 있으므로) 바로 다시 보낸다.
// 하나뿐이면 업스트림의 Retry-After, 없으면 0.5초부터 두 배씩 최대 8초를 기다리고, retry_after 설정보다 짧게 기다리지 않는다.
// litellm 은 기다림에 무작위 흔들림(최대 25%)을 넣지만 우리는 넣지 않는다(인스턴스가 적어 몰림이 작다)
func retryDelay(last *upstreamFailure, groupSize, attempt int, s RouterSettings) time.Duration {
	if groupSize > 1 {
		return 0
	}
	delay := last.retryAfter
	if delay == 0 {
		delay = time.Duration(math.Min(float64(initialRetryDelay)*math.Pow(2, float64(attempt-1)), float64(maxRetryDelay)))
	}
	return max(delay, s.RetryAfter)
}

// chooseDeployment 는 이번에 보낼 배포다. 이 요청에서 아직 보내지 않은 배포를 먼저 쓰고(litellm 의 재시도 제외),
// order 가 있는 배포가 있으면 가장 작은 order 의 배포만 쓴다(litellm get_order_filtered_deployments). 그 안에서는 라우팅 전략(choose)으로 고른다
func chooseDeployment(candidates []Deployment, tried map[string]bool, choose func([]Deployment) Deployment) Deployment {
	pool := make([]Deployment, 0, len(candidates))
	for _, d := range candidates {
		if !tried[d.ID] {
			pool = append(pool, d)
		}
	}
	if len(pool) == 0 {
		pool = candidates
	}
	lowest, found := 0, false
	for _, d := range pool {
		if o, ok := orderOf(d); ok && (!found || o < lowest) {
			lowest, found = o, true
		}
	}
	if found {
		var ordered []Deployment
		for _, d := range pool {
			if o, ok := orderOf(d); ok && o == lowest {
				ordered = append(ordered, d)
			}
		}
		pool = ordered
	}
	return choose(pool)
}

// orderOf 는 배포의 order 다. 대시보드는 litellm_params 에 넣고(우리는 extra_params 에 그대로 둔다), API 로 만든 배포는 model_info 에 둘 수 있다
func orderOf(d Deployment) (int, bool) {
	for _, source := range []map[string]any{d.ExtraParams, d.ExtraInfo} {
		if v, ok := source["order"]; ok && v != nil {
			return wholeNumber(v)
		}
	}
	return 0, false
}

// deploymentsOf 는 모델의 배포다
func deploymentsOf(active []Deployment, model string) []Deployment {
	var group []Deployment
	for _, d := range active {
		if d.ModelName == model {
			group = append(group, d)
		}
	}
	return group
}

// response 는 모든 시도가 실패했을 때 클라이언트에 줄 상태다. isUpstream 이면 업스트림 오류 본문을 그대로 주고, 아니면 게이트웨이가 문구를 만든다
func (f *upstreamFailure) response() (status int, body []byte, isUpstream bool) {
	switch {
	case f.mock, f.outcome.internal:
		return http.StatusInternalServerError, nil, false
	case f.coolingFor > 0:
		return http.StatusTooManyRequests, nil, false
	case f.outcome.connError || f.outcome.status == 0:
		return http.StatusServiceUnavailable, nil, false
	}
	return f.outcome.status, f.body, true
}

// message 는 게이트웨이가 만드는 오류의 문구다(litellm 과 같은 문구)
func (f *upstreamFailure) message() string {
	switch {
	case f.mock:
		return fmt.Sprintf("This is a mock exception for model=%s, to trigger a fallback. Fallbacks=%v", f.model, f.fallbacks)
	case f.coolingFor > 0:
		return fmt.Sprintf("No deployments available for selected model, Try again in %g seconds. All deployments for selected model are in cooldown. Passed model=%s.", f.coolingFor, f.model)
	case f.outcome.internal:
		return "Internal Server Error" // 원인(설정 문제)은 서버 로그에만 남긴다
	}
	return "Upstream unavailable for model=" + f.model + ". The model server did not respond."
}

// waitFor 는 d 만큼 기다린다. 클라이언트가 끊으면 바로 돌아온다
func waitFor(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
