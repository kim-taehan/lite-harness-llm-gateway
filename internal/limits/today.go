package limits

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// 관리 화면 "오늘" 의 집계(오늘·최근 7일·최근 30일). 하루 토큰 한도(tpd)가 UTC 0시에 다시 세므로 날짜 경계도 UTC 0시다.
// 한도가 없는 대상도 보여야 해서 카운터가 아니라 request_log 를 센다(배치만큼, 최대 1초 늦다).
// 한도 검사에서 거절한 요청은 request_log 에 남지 않으므로 "막힌 요청 수"는 세지 않는다. 막힘은 쓴 양이 한도에 닿았는지로 본다

// TodayRow 는 (UTC 한 시간, 사용자, 팀, 키, 모델) 하나의 합계다. admin 이 사람·팀·키·모델별, 시간·날짜별로 접는다
type TodayRow struct {
	Hour      time.Time // 그 시간의 시작(UTC, 정시)
	UserID    *string
	TeamID    *string
	KeyToken  *string
	Model     string
	Tokens    int64
	Requests  int64
	Failed    int64
	TTFTSum   int64
	TTFTCount int64
}

// Today 는 since 부터 지금까지의 묶음 합계다. scope 가 있으면 그 사람의 요청과 그 팀들의 요청만 본다
func (q *UsageQuery) Today(ctx context.Context, since time.Time, scope *LogScope) ([]TodayRow, error) {
	userID, teamIDs := scopeArgs(scope)
	rows, err := q.db.Q(ctx).Query(ctx, `
		SELECT date_trunc('hour', created_at), user_id, team_id, key_token, model,
		       sum(prompt_tokens + completion_tokens), count(*), count(*) FILTER (WHERE status <> 'success'),
		       coalesce(sum(ttft_ms), 0), count(ttft_ms)
		FROM request_log
		WHERE created_at >= $1
		  AND ($2::text IS NULL OR user_id = $2 OR team_id = ANY($3))
		GROUP BY 1, 2, 3, 4, 5`, since, userID, teamIDs)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (TodayRow, error) {
		var r TodayRow
		err := row.Scan(&r.Hour, &r.UserID, &r.TeamID, &r.KeyToken, &r.Model, &r.Tokens, &r.Requests, &r.Failed, &r.TTFTSum, &r.TTFTCount)
		return r, err
	})
}

// TokensBetween 은 [from, to) 동안의 토큰 합이다("어제 이 시각까지"와 견주려고 쓴다). scope 는 Today 와 같다
func (q *UsageQuery) TokensBetween(ctx context.Context, from, to time.Time, scope *LogScope) (int64, error) {
	userID, teamIDs := scopeArgs(scope)
	var tokens int64
	err := q.db.Q(ctx).QueryRow(ctx, `
		SELECT coalesce(sum(prompt_tokens + completion_tokens), 0)
		FROM request_log
		WHERE created_at >= $1 AND created_at < $2
		  AND ($3::text IS NULL OR user_id = $3 OR team_id = ANY($4))`, from, to, userID, teamIDs).Scan(&tokens)
	return tokens, err
}

func scopeArgs(scope *LogScope) (*string, []string) {
	if scope == nil {
		return nil, nil
	}
	return &scope.UserID, append([]string{}, scope.TeamIDs...)
}
