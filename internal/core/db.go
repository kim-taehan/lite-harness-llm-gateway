package core

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Querier 는 풀과 트랜잭션이 함께 가진 쿼리 메서드다. 저장소는 이것만 쓴다
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// DB 는 커넥션 풀이다. 트랜잭션은 ctx 에 실어 나른다.
// 여러 모듈의 쓰기를 한 트랜잭션으로 묶을 때(예: 팀 삭제 + 그 팀 한도 삭제) 모듈 API 에 tx 를 인자로 넘기지 않아도 되게 하려는 것이다
type DB struct {
	pool *pgxpool.Pool
}

func NewDB(pool *pgxpool.Pool) *DB { return &DB{pool: pool} }

type txKey struct{}

// txState 는 진행 중인 트랜잭션과 커밋한 뒤에 할 일이다. 한 요청의 goroutine 만 만지므로 잠그지 않는다
type txState struct {
	tx          pgx.Tx
	afterCommit []func()
}

func txOf(ctx context.Context) (*txState, bool) {
	state, ok := ctx.Value(txKey{}).(*txState)
	return state, ok
}

// Q 는 ctx 에 진행 중인 트랜잭션이 있으면 그것을, 없으면 풀을 돌려준다
func (d *DB) Q(ctx context.Context) Querier {
	if state, ok := txOf(ctx); ok {
		return state.tx
	}
	return d.pool
}

// InTx 는 fn 을 한 트랜잭션에서 실행한다. 이미 트랜잭션 안이면 그 트랜잭션에 참여한다.
// fn 이 오류를 돌려주면 되돌리고 그 오류를 그대로 돌려준다
func (d *DB) InTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if _, ok := txOf(ctx); ok {
		return fn(ctx)
	}
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("트랜잭션 시작: %w", err)
	}
	// 커밋한 뒤의 Rollback 은 아무 일도 하지 않는다. 취소된 ctx 에서도 되돌리도록 WithoutCancel 로 부른다
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	state := &txState{tx: tx}
	if err := fn(context.WithValue(ctx, txKey{}, state)); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	for _, run := range state.afterCommit {
		run()
	}
	return nil
}

// AfterCommit 은 ctx 의 트랜잭션이 커밋된 뒤에 run 을 부른다. 되돌리면 부르지 않고, 트랜잭션 밖이면 바로 부른다.
// 캐시 지우기처럼 커밋한 값을 전제로 하는 일에 쓴다. 바깥 트랜잭션이 커밋하기 전에 지우면 다른 요청이 옛 행을 다시 캐시에 넣는다
func (d *DB) AfterCommit(ctx context.Context, run func()) {
	if state, ok := txOf(ctx); ok {
		state.afterCommit = append(state.afterCommit, run)
		return
	}
	run()
}
