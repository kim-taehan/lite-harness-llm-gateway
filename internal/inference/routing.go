package inference

import (
	"context"
	"math"
	"time"
)

// 라우팅 전략: 한 모델의 배포 가운데 이번 요청을 보낼 배포를 고르는 규칙(litellm router_settings.routing_strategy)
const (
	strategySimpleShuffle = "simple-shuffle" // weight 비율 무작위(기본)
	strategyLeastBusy     = "least-busy"     // 진행 중 요청이 가장 적은 배포
)

// RoutingStrategies 는 고를 수 있는 전략과 litellm 의 화면 설명(ROUTING_STRATEGY_DESCRIPTIONS)이다
var RoutingStrategies = map[string]string{
	strategySimpleShuffle: "Randomly picks a deployment from the list. Simple and fast.",
	strategyLeastBusy:     "Routes to the deployment with the lowest number of ongoing requests.",
}

// inflightLease 는 진행 중 표시의 최대 수명이다. 반납 없이 인스턴스가 죽어도 이 시간이 지나면 풀린다(litellm IN_FLIGHT_COUNT_TTL_SECONDS)
const inflightLease = time.Hour

// inflightCounter 는 배포마다 진행 중인 요청 수다(limits.CounterStore 의 슬롯). Redis 저장소면 인스턴스들이 함께 센다
type inflightCounter interface {
	AcquireSlot(ctx context.Context, key string, limit int64, lease time.Duration) (release func(), held int64, ok bool)
	HeldSlots(ctx context.Context, keys []string) []int64
}

// inflightKey 는 litellm 처럼 모델(모델 그룹)과 배포마다 따로 센다
func inflightKey(model string, d Deployment) string {
	return "lb:" + model + ":" + d.ID
}

// picker 는 전략에 맞는 고르기 함수다
func (h *Handlers) picker(ctx context.Context, strategy, model string) func([]Deployment) Deployment {
	if strategy != strategyLeastBusy {
		return pick
	}
	return func(pool []Deployment) Deployment {
		keys := make([]string, len(pool))
		for i, d := range pool {
			keys[i] = inflightKey(model, d)
		}
		return leastBusy(pool, h.inflight.HeldSlots(ctx, keys))
	}
}

// leastBusy 는 진행 중 요청이 가장 적은 배포다. 같으면 앞의 배포이고 weight 는 보지 않는다(litellm least_busy.py 와 같다)
func leastBusy(pool []Deployment, counts []int64) Deployment {
	best, lowest := 0, int64(math.MaxInt64)
	for i, n := range counts {
		if n < lowest {
			best, lowest = i, n
		}
	}
	return pool[best]
}

// enter 는 least-busy 일 때 배포에 진행 중 표시를 한다. 응답을 다 보냈거나 실패하면 돌려받은 함수로 지운다
func (h *Handlers) enter(ctx context.Context, strategy, model string, d Deployment) func() {
	if strategy != strategyLeastBusy {
		return func() {}
	}
	release, _, _ := h.inflight.AcquireSlot(ctx, inflightKey(model, d), math.MaxInt64, inflightLease)
	return release
}
