package core_test

import (
	"context"
	"errors"
	"testing"

	"llm-gateway/internal/core/dbtest"
)

// 캐시 지우기처럼 커밋한 값을 전제로 하는 일은 가장 바깥 트랜잭션이 커밋된 뒤에 돌아야 한다.
// 안쪽 InTx 가 끝난 시점은 아직 커밋 전이라, 그때 캐시를 지우면 다른 요청이 옛 행을 다시 캐시에 넣는다
func TestAfterCommit_RunsOnlyAfterOutermostCommit(t *testing.T) {
	db, _ := dbtest.Open(t)
	ctx := t.Context()

	ran := false
	db.AfterCommit(ctx, func() { ran = true })
	if !ran {
		t.Error("트랜잭션 밖에서는 바로 돌아야 한다")
	}

	ran = false
	err := db.InTx(ctx, func(ctx context.Context) error {
		if err := db.InTx(ctx, func(ctx context.Context) error {
			db.AfterCommit(ctx, func() { ran = true })
			return nil
		}); err != nil {
			return err
		}
		if ran {
			t.Error("안쪽 InTx 가 끝났을 때는 아직 커밋 전이다")
		}
		return nil
	})
	if err != nil || !ran {
		t.Errorf("커밋 뒤에 돌지 않았다: ran=%v err=%v", ran, err)
	}

	ran = false
	failed := errors.New("되돌린다")
	err = db.InTx(ctx, func(ctx context.Context) error {
		db.AfterCommit(ctx, func() { ran = true })
		return failed
	})
	if !errors.Is(err, failed) || ran {
		t.Errorf("되돌린 트랜잭션의 일이 돌았다: ran=%v err=%v", ran, err)
	}
}
