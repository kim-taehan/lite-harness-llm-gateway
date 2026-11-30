package core

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// CachedValue 는 DB 에서 읽어 만든 값을 TTL 동안 기억한다(IP 허용 목록·본문 저장·라우터 설정처럼 요청마다 보는 설정).
// 읽는 동안 잠금을 쥐지 않는다: 만료되면 한 요청만 다시 읽고, 그동안 다른 요청은 마지막 값을 쓴다.
// 그래서 DB 가 느려도 모든 요청이 쿼리 하나 뒤에 줄 서지 않는다
type CachedValue[T any] struct {
	load  func(context.Context) (T, error)
	ttl   time.Duration
	retry time.Duration // 읽지 못했을 때 다시 읽기까지의 간격(DB 가 끊긴 동안 요청마다 두드리지 않게)
	now   func() time.Time
	log   *slog.Logger
	label string

	mu          sync.Mutex
	value       T
	loaded      bool
	refreshing  bool
	nextRefresh time.Time
	// generation 은 Set·Invalidate 마다 오른다. 읽는 사이 누가 새 값을 넣었으면 늦게 끝난 읽기가 그것을 옛 값으로 덮지 않게 한다
	generation uint64
}

// NewCachedValue 의 initial 은 한 번도 읽지 못했을 때 돌려줄 값이고, label 은 경고 로그에 남길 이름이다
func NewCachedValue[T any](label string, initial T, load func(context.Context) (T, error), ttl, retry time.Duration, now func() time.Time, logger *slog.Logger) *CachedValue[T] {
	return &CachedValue[T]{load: load, ttl: ttl, retry: retry, now: now, log: logger, label: label, value: initial}
}

// Get 은 지금 값이다. 한 번도 읽지 못했는데 읽기도 실패하면 initial 과 오류를 돌려준다(막을지 기본값으로 갈지는 부르는 쪽이 정한다).
// 한 번이라도 읽었으면 실패해도 마지막 값을 돌려주고 오류는 없다
func (c *CachedValue[T]) Get(ctx context.Context) (T, error) {
	c.mu.Lock()
	if c.loaded && (c.refreshing || c.now().Before(c.nextRefresh)) {
		defer c.mu.Unlock()
		return c.value, nil
	}
	c.refreshing = c.loaded // 처음 읽기는 모두 직접 읽는다(돌려줄 마지막 값이 없다)
	generation := c.generation
	c.mu.Unlock()

	value, err := c.load(ctx)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshing = false
	switch {
	case err == nil && generation != c.generation:
		return c.value, nil // 읽는 사이 새 값이 들어왔다
	case err == nil:
		c.value, c.loaded, c.nextRefresh = value, true, c.now().Add(c.ttl)
		return value, nil
	case ctx.Err() != nil:
		// 클라이언트가 끊어 읽기가 취소됐다. 설정 문제가 아니므로 다음 요청이 바로 다시 읽는다
	default:
		c.nextRefresh = c.now().Add(c.retry)
		if c.loaded {
			c.log.Warn("설정을 다시 읽지 못해 마지막 값을 쓴다", "setting", c.label, "err", err)
		}
	}
	if c.loaded {
		return c.value, nil
	}
	return c.value, err
}

// Set 은 이 인스턴스가 저장한 값을 바로 반영한다
func (c *CachedValue[T]) Set(value T) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.value, c.loaded, c.nextRefresh = value, true, c.now().Add(c.ttl)
	c.generation++
}

// Invalidate 는 다음 요청이 DB 에서 다시 읽게 한다(저장이 트랜잭션째 되돌려졌을 때)
func (c *CachedValue[T]) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextRefresh = time.Time{}
	c.generation++
}
