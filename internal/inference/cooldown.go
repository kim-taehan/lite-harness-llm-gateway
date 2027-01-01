package inference

import (
	"math"
	"sync"
	"time"
)

// 배포 쿨다운: 실패한 배포를 잠시 후보에서 뺀다. 상태는 인스턴스마다 메모리에 둔다(설계 3.3, litellm 도 Redis 가 없으면 같다).
// 조건은 litellm cooldown_handlers.py 와 같고 한 가지만 다르다: 연결 오류(서버가 꺼짐)도 바로 뺀다.
// litellm 은 연결 오류로 빼지 않아 꺼진 서버로 매번 먼저 가서 연결 타임아웃을 기다릴 수 있다. 폐쇄망의 가장 흔한 장애라 뺀다.
// 배포가 하나뿐인 모델은 litellm 처럼 빼지 않는다(빼면 그 모델이 통째로 안 된다)

const (
	failureRateThreshold   = 0.5 // DEFAULT_FAILURE_THRESHOLD_PERCENT
	failureRateMinRequests = 5   // DEFAULT_FAILURE_THRESHOLD_MINIMUM_REQUESTS
)

// attemptOutcome 은 업스트림 호출 한 번의 결과다
type attemptOutcome struct {
	status    int  // 업스트림 HTTP 상태. 연결하지 못했으면 0
	connError bool // 연결·응답 헤더를 받지 못했다
	// internal 은 보내기 전에 게이트웨이 쪽에서 실패했다(저장한 업스트림 키를 풀지 못함 등 설정 문제).
	// 배포 탓이 아니라 다시 보내도 같으므로 재시도·쿨다운·폴백하지 않는다
	internal bool
	err      error // 연결 실패·내부 실패의 원인(로그용)
}

func (o attemptOutcome) failed() bool { return o.connError || o.internal || o.status >= 400 }

type deploymentHealth struct {
	minute    int64 // 아래 수를 세는 분(유닉스 분)
	successes int
	failures  int
	until     time.Time // 이 시각까지 쿨다운
}

// Cooldowns 는 배포마다 이번 분의 성공·실패 수와 쿨다운 끝 시각을 든다
type Cooldowns struct {
	now func() time.Time

	mu     sync.Mutex
	health map[string]*deploymentHealth
}

func NewCooldowns(now func() time.Time) *Cooldowns {
	return &Cooldowns{now: now, health: map[string]*deploymentHealth{}}
}

func (c *Cooldowns) entry(id string, now time.Time) *deploymentHealth {
	h := c.health[id]
	if h == nil {
		h = &deploymentHealth{}
		c.health[id] = h
	}
	if minute := now.Unix() / 60; h.minute != minute {
		h.minute, h.successes, h.failures = minute, 0, 0
	}
	return h
}

// record 는 호출 결과를 세고, 조건이 되면 그 배포를 쿨다운에 넣는다. groupSize 는 같은 모델의 배포 수다.
// 쉬고 있지 않던 배포가 이번에 들어갔으면 cooled 다(쿨다운 중에 끝난 다른 요청의 실패는 시간을 늘릴 뿐이라 다시 세지 않는다)
func (c *Cooldowns) record(id string, groupSize int, o attemptOutcome, s RouterSettings) (cooled bool) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	h := c.entry(id, now)
	if !o.failed() {
		h.successes++
		return false
	}
	h.failures++
	if groupSize <= 1 || !shouldCool(h, o, s) {
		return false
	}
	cooled = !now.Before(h.until)
	h.until = now.Add(s.CooldownTime)
	return cooled
}

// shouldCool 은 litellm _should_cooldown_deployment 의 v2 규칙이다(allowed_fails 를 정했으면 v1: 이번 분 실패 수가 그보다 많으면)
func shouldCool(h *deploymentHealth, o attemptOutcome, s RouterSettings) bool {
	switch {
	case o.connError, o.status == 429:
		return true
	case o.status == 401, o.status == 402, o.status == 404, o.status == 408:
		return true // 재시도해도 같은 결과일 오류(litellm: should_retry 가 거짓이거나 _is_cooldown_required)
	case s.AllowedFails != nil:
		return h.failures > *s.AllowedFails
	}
	total := h.successes + h.failures
	return total >= failureRateMinRequests && float64(h.failures)/float64(total) > failureRateThreshold
}

// available 은 쿨다운이 아닌 배포다. 모두 쿨다운이면 빈 목록과 가장 먼저 풀리는 때까지 남은 초다
func (c *Cooldowns) available(group []Deployment) ([]Deployment, float64) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []Deployment
	soonest := math.MaxFloat64
	for _, d := range group {
		h := c.health[d.ID]
		if h == nil || !now.Before(h.until) {
			out = append(out, d)
			continue
		}
		soonest = math.Min(soonest, h.until.Sub(now).Seconds())
	}
	if len(out) > 0 {
		return out, 0
	}
	return nil, math.Ceil(soonest)
}
