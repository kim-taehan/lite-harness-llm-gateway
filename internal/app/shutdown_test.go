package app

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// 정상 종료(설계 3.3): drain 안에 끝나지 않은 요청은 취소하고, 취소된 요청이 정리(부분 사용량 기록)를 마칠 때까지 기다린다
func TestShutdown_CancelsRequestsThatOutliveTheDrain(t *testing.T) {
	requests, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	started := make(chan struct{})
	var cleanedUp atomic.Bool
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done() // 끝없는 스트림
			cleanedUp.Store(true)
		}),
		BaseContext: func(net.Listener) context.Context { return requests },
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	go func() { _, _ = http.Get("http://" + listener.Addr().String()) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("요청이 시작되지 않았다")
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := shutdown(server, 50*time.Millisecond, cancelRequests, logger); err != nil {
		t.Fatalf("종료 = %v", err)
	}
	if !cleanedUp.Load() {
		t.Error("남은 요청이 취소되지 않았거나 정리를 마치기 전에 종료했다")
	}
}
