package core

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"
)

type fakeSource struct {
	mu      sync.Mutex
	value   string
	err     error
	calls   int
	block   chan struct{} // 있으면 load 가 닫힐 때까지 멈춘다(느린 DB)
	entered chan struct{}
}

func (f *fakeSource) load(ctx context.Context) (string, error) {
	f.mu.Lock()
	f.calls++
	value, err, block, entered := f.value, f.err, f.block, f.entered
	f.mu.Unlock()
	if block != nil {
		entered <- struct{}{}
		select {
		case <-block:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return value, err
}

func newTestCache(src *fakeSource, now *time.Time) *CachedValue[string] {
	return NewCachedValue("test", "initial", src.load, 30*time.Second, 5*time.Second, func() time.Time { return *now }, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestCachedValue_FirstFailureIsAnErrorLaterFailuresKeepTheLastValue(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	src := &fakeSource{err: errors.New("db down")}
	c := newTestCache(src, &now)
	if v, err := c.Get(t.Context()); err == nil || v != "initial" {
		t.Fatalf("한 번도 못 읽었으면 initial 과 오류 = %q %v", v, err)
	}
	src.value, src.err = "v1", nil
	if v, err := c.Get(t.Context()); err != nil || v != "v1" {
		t.Fatalf("읽은 값 = %q %v", v, err)
	}
	now = now.Add(30 * time.Second)
	src.value, src.err = "", errors.New("db down")
	if v, err := c.Get(t.Context()); err != nil || v != "v1" {
		t.Fatalf("다시 읽기 실패면 마지막 값 = %q %v", v, err)
	}
	calls := src.calls
	c.Get(t.Context())
	if src.calls != calls {
		t.Error("실패한 뒤 retry 간격 안에 다시 읽었다")
	}
	now = now.Add(5 * time.Second)
	src.value, src.err = "v2", nil
	if v, _ := c.Get(t.Context()); v != "v2" {
		t.Errorf("retry 간격이 지나면 다시 읽는다 = %q", v)
	}
}

func TestCachedValue_OthersDoNotWaitWhileOneRequestRefreshes(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	src := &fakeSource{value: "v1"}
	c := newTestCache(src, &now)
	c.Get(t.Context())
	now = now.Add(time.Minute)
	src.mu.Lock()
	src.value, src.block, src.entered = "v2", make(chan struct{}), make(chan struct{}, 1)
	src.mu.Unlock()

	done := make(chan string)
	go func() { v, _ := c.Get(t.Context()); done <- v }()
	<-src.entered // 한 요청이 느린 DB 를 읽는 중
	if v, err := c.Get(t.Context()); err != nil || v != "v1" {
		t.Errorf("갱신 중 다른 요청은 기다리지 않고 마지막 값 = %q %v", v, err)
	}
	close(src.block)
	if v := <-done; v != "v2" {
		t.Errorf("갱신한 요청 = %q", v)
	}
	if v, _ := c.Get(t.Context()); v != "v2" {
		t.Errorf("갱신 뒤 = %q", v)
	}
}

func TestCachedValue_LateReadDoesNotOverwriteAValueSetMeanwhile(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	src := &fakeSource{value: "old"}
	c := newTestCache(src, &now)
	c.Get(t.Context())
	now = now.Add(time.Minute)
	src.mu.Lock()
	src.block, src.entered = make(chan struct{}), make(chan struct{}, 1)
	src.mu.Unlock()
	done := make(chan struct{})
	go func() { c.Get(t.Context()); close(done) }()
	<-src.entered // 옛 값을 읽는 중에
	c.Set("new")  // 관리자가 저장했다
	close(src.block)
	<-done
	if v, _ := c.Get(t.Context()); v != "new" {
		t.Errorf("늦게 끝난 읽기가 저장한 값을 덮었다: %q", v)
	}
}

func TestCachedValue_CancelledReadIsRetriedByTheNextRequest(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	src := &fakeSource{value: "v1"}
	c := newTestCache(src, &now)
	c.Get(t.Context())
	now = now.Add(time.Minute)
	src.mu.Lock()
	src.value, src.block, src.entered = "v2", make(chan struct{}), make(chan struct{}, 1)
	src.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { c.Get(ctx); close(done) }()
	<-src.entered
	cancel() // 갱신하던 클라이언트가 끊었다
	<-done
	src.mu.Lock()
	src.block = nil
	src.mu.Unlock()
	if v, _ := c.Get(t.Context()); v != "v2" {
		t.Errorf("취소된 읽기 뒤 다음 요청이 바로 다시 읽어야 한다 = %q", v)
	}
	c.Invalidate()
	src.value = "v3"
	if v, _ := c.Get(t.Context()); v != "v3" {
		t.Errorf("Invalidate 뒤 = %q", v)
	}
}
