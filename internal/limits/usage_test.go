package limits

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"llm-gateway/internal/core"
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

// 요청이 적는 값(세션 id·태그·본문)에 Postgres 가 받지 않는 NUL·잘못된 UTF-8 이 있어도 그 요청과 같은 배치의 다른 기록이 사라지면 안 된다
func TestUsageRecorder_UnstorableTextDoesNotDropTheBatch(t *testing.T) {
	db, pool := dbtest.Open(t)
	u := NewUsageRecorder(db, slog.New(slog.NewTextHandler(io.Discard, nil)), UsageOptions{BatchSize: 10, FlushInterval: time.Hour, QueueCapacity: 10})
	go u.Run(t.Context())
	base := UsageEvent{CreatedAt: time.Now(), KeyToken: "k1", Model: "m1", Cost: 1, Status: "success", HTTPStatus: 200}
	poisoned, normal := base, base
	poisoned.RequestID, poisoned.SessionID, poisoned.Tags = "poisoned", "ses\x00sion", []string{"bad\xfftag"}
	poisoned.Body = &RequestBody{Messages: []byte(`[{"content":"a\u0000b"}]`)}
	normal.RequestID = "normal"
	// 고치지 않는 칸에 들어간 값이라 DB 가 거절한다. 반으로 나눠 다시 써서 이 행만 버린다
	rejected := base
	rejected.RequestID, rejected.ErrorCode, rejected.Cost = "rejected", "bad\x00code", 0
	u.Record(poisoned)
	u.Record(rejected)
	u.Record(normal)
	u.Close() // 한 배치로 쓴다

	var logged []string
	rows, err := pool.Query(t.Context(), "SELECT request_id FROM request_log ORDER BY request_id")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		logged = append(logged, id)
	}
	if strings.Join(logged, ",") != "normal,poisoned" {
		t.Errorf("기록 = %v(기대 normal,poisoned) %v", logged, rows.Err())
	}
	var spend float64
	if err := pool.QueryRow(t.Context(), "SELECT spend FROM limit_policy WHERE scope = 'key' AND target_id = 'k1'").Scan(&spend); err != nil || spend != 2 {
		t.Errorf("키 사용액 %v(기대 2) %v", spend, err)
	}
}

// DB 가 잠깐 닿지 않아도(연결 실패) 배치를 버리지 않고 다시 쓴다. 버리면 그 사용액이 예산에 들어가지 않는다
func TestUsageRecorder_RetriesBatchAfterTransientConnectionFailure(t *testing.T) {
	_, pool := dbtest.Open(t)
	cfg := pool.Config()
	var connects atomic.Int32
	cfg.BeforeConnect = func(context.Context, *pgx.ConnConfig) error {
		if connects.Add(1) == 1 {
			return errors.New("잠깐 닿지 않는 DB")
		}
		return nil
	}
	flaky, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(flaky.Close)
	u := NewUsageRecorder(core.NewDB(flaky), slog.New(slog.NewTextHandler(io.Discard, nil)), UsageOptions{BatchSize: 10, FlushInterval: time.Hour, QueueCapacity: 10})
	u.retryWait = time.Millisecond
	go u.Run(t.Context())
	u.Record(UsageEvent{RequestID: "r1", CreatedAt: time.Now(), KeyToken: "k1", Model: "m1", Cost: 1, Status: "success", HTTPStatus: 200})
	u.Close()

	var spend float64
	if err := pool.QueryRow(t.Context(), "SELECT spend FROM limit_policy WHERE scope = 'key' AND target_id = 'k1'").Scan(&spend); err != nil || spend != 1 {
		t.Errorf("연결이 한 번 실패한 배치의 사용액 %v(기대 1) %v", spend, err)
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
