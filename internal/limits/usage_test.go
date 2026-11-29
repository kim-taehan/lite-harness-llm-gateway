package limits

import (
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"llm-gateway/internal/core/dbtest"
)

// 종료 대기를 넘겨 남은 요청이 닫힌 뒤에 기록해도 panic 이 나지 않고 버린 수로 센다
func TestUsageRecorder_RecordAfterCloseIsDroppedNotPanic(t *testing.T) {
	u := NewUsageRecorder(nil, slog.New(slog.NewTextHandler(io.Discard, nil)), UsageOptions{BatchSize: 1, FlushInterval: time.Second, QueueCapacity: 1})
	go u.Run(t.Context())
	u.Close()
	u.Record(UsageEvent{RequestID: "late"})
	if u.Dropped() != 1 {
		t.Errorf("버린 수 = %d", u.Dropped())
	}
}

// 여러 인스턴스가 같은 키·팀·사용자의 사용액을 동시에 더해도 교착(40P01)으로 배치가 사라지지 않아야 한다.
// 행을 늘 같은 순서로 잠가야 한다(맵 순회 순서는 무작위다)
func TestUsageRecorder_ConcurrentBatchesOnSameRowsDoNotDeadlock(t *testing.T) {
	db, pool := dbtest.Open(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	recorders := []*UsageRecorder{NewUsageRecorder(db, logger, UsageOptions{}), NewUsageRecorder(db, logger, UsageOptions{})}
	event := func(id string) UsageEvent {
		return UsageEvent{RequestID: id, CreatedAt: time.Now(), KeyToken: "k1", UserID: "u1", TeamID: "t1", ProjectID: "p1", OrganizationID: "o1",
			Model: "m1", Cost: 0.01, Status: "success", HTTPStatus: 200}
	}
	const rounds = 40
	var wg sync.WaitGroup
	errs := make(chan error, rounds*len(recorders))
	for i := range rounds {
		for j, u := range recorders {
			wg.Go(func() {
				if err := u.write(t.Context(), []UsageEvent{event(time.Now().Format("150405.000000000") + string(rune('a'+j)) + string(rune('A'+i%26)) + string(rune('A'+i/26)))}); err != nil {
					errs <- err
				}
			})
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("배치 쓰기 실패: %v", err)
	}
	var logged int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM request_log").Scan(&logged); err != nil || logged != rounds*len(recorders) {
		t.Errorf("기록 %d 건(기대 %d) %v", logged, rounds*len(recorders), err)
	}
}
