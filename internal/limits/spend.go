package limits

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// SpendRow 는 기간 안의 (팀, 사용자, 모델) 하나의 비용 합계다. 관리 화면 월 지출 보고서가 팀 → 사람 → 모델로 접는다.
// 팀·사용자는 요청 당시 기록된 값이라, 사람이 팀을 옮겨도 지난 기간의 묶음은 바뀌지 않는다
type SpendRow struct {
	TeamID           *string
	UserID           *string
	Model            string
	Spend            float64
	Requests         int64
	PromptTokens     int64
	CompletionTokens int64
}

// SpendBetween 은 [from, to) 동안의 묶음 합계다. 실패·끊긴 요청도 기록된 비용만큼 센다
func (q *UsageQuery) SpendBetween(ctx context.Context, from, to time.Time) ([]SpendRow, error) {
	rows, err := q.db.Q(ctx).Query(ctx, `
		SELECT team_id, user_id, model, coalesce(sum(cost), 0)::float8, count(*),
		       coalesce(sum(prompt_tokens), 0), coalesce(sum(completion_tokens), 0)
		FROM request_log
		WHERE created_at >= $1 AND created_at < $2
		GROUP BY 1, 2, 3`, from, to)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (SpendRow, error) {
		var r SpendRow
		err := row.Scan(&r.TeamID, &r.UserID, &r.Model, &r.Spend, &r.Requests, &r.PromptTokens, &r.CompletionTokens)
		return r, err
	})
}

// TotalSpendBetween 은 [from, to) 동안의 비용 합이다(지난달 총액과 견주려고 쓴다)
func (q *UsageQuery) TotalSpendBetween(ctx context.Context, from, to time.Time) (float64, error) {
	var spend float64
	err := q.db.Q(ctx).QueryRow(ctx, `
		SELECT coalesce(sum(cost), 0)::float8 FROM request_log WHERE created_at >= $1 AND created_at < $2`, from, to).Scan(&spend)
	return spend, err
}
