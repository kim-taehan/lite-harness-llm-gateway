package limits

import (
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"llm-gateway/internal/core"
)

// 대시보드 사용량·로그 화면용 조회(N 문서). litellm 은 일별 집계 표를 미리 쌓지만 우리는 request_log 를 그때그때 묶는다.
// 키 별명·팀 이름·제공자 같은 다른 모듈의 값은 여기서 조인하지 않는다. admin 이 각 모듈 API 로 붙인다(설계 3장 모듈 경계)

// ActivityRow 는 (UTC 날짜, 모델 그룹, 배포, 키, 팀, 사용자) 하나의 합계다. 사용량 화면의 모든 분해를 이것으로 만든다
type ActivityRow struct {
	Date         string // YYYY-MM-DD
	Model        string // 모델 그룹 이름
	DeploymentID *string
	KeyToken     *string
	TeamID       *string
	UserID       *string
	Metrics      Metrics
}

// ActivityFilter 는 조회 범위다. 슬라이스가 nil 이면 거르지 않고, 비어 있으면 아무것도 맞지 않는다
type ActivityFilter struct {
	Start, End     time.Time // UTC 날짜, 양 끝 포함
	UserID         *string
	TeamIDs        []string
	ExcludeTeamIDs []string
	KeyTokens      []string
}

// Activity 는 기간의 묶음 합계다. litellm 처럼 응답 시간은 성공한 요청만 센다(N 2.1)
func (q *UsageQuery) Activity(ctx context.Context, f ActivityFilter) ([]ActivityRow, error) {
	rows, err := q.db.Q(ctx).Query(ctx, `
		SELECT to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD'), model, deployment_id, key_token, team_id, user_id,
		       coalesce(sum(cost), 0)::float8, sum(prompt_tokens), sum(completion_tokens),
		       sum(cache_read_tokens), sum(cache_creation_tokens),
		       count(*) FILTER (WHERE status = 'success'), count(*) FILTER (WHERE status <> 'success'),
		       coalesce(sum(latency_ms) FILTER (WHERE status = 'success'), 0), count(*) FILTER (WHERE status = 'success')
		FROM request_log
		WHERE created_at >= $1 AND created_at < $2
		  AND ($3::text IS NULL OR user_id = $3)
		  AND ($4::text[] IS NULL OR team_id = ANY($4))
		  AND ($5::text[] IS NULL OR team_id IS NULL OR NOT (team_id = ANY($5)))
		  AND ($6::text[] IS NULL OR key_token = ANY($6))
		GROUP BY 1, 2, 3, 4, 5, 6`,
		f.Start, f.End.AddDate(0, 0, 1), f.UserID, f.TeamIDs, f.ExcludeTeamIDs, f.KeyTokens)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ActivityRow, error) {
		var a ActivityRow
		m := &a.Metrics
		err := row.Scan(&a.Date, &a.Model, &a.DeploymentID, &a.KeyToken, &a.TeamID, &a.UserID, &m.Spend, &m.PromptTokens, &m.CompletionTokens,
			&m.CacheReadTokens, &m.CacheCreationTokens, &m.SuccessfulRequests, &m.FailedRequests, &m.TotalResponseTimeMS, &m.TimedRequests)
		return a, err
	})
}

// LogScope 는 비관리자가 볼 수 있는 로그다: 자기 요청 또는 열람할 수 있는 팀의 요청(N 6.4)
type LogScope struct {
	UserID  string
	TeamIDs []string
}

// LogQuery 는 /spend/logs/ui 의 조건이다. nil 은 거르지 않는다
type LogQuery struct {
	Start, End    *time.Time // 양 끝 포함
	RequestID     *string
	UserID        *string
	TeamID        *string
	KeyToken      *string
	KeyTokens     []string // 키 별명 필터를 admin 이 키 해시로 바꿔 준다
	DeploymentIDs []string // 모델 필터를 admin 이 배포 id 로 바꿔 준다
	Model         *string  // 모델 그룹 이름
	Failed        *bool
	HTTPStatus    *int
	Search        *string
	SessionID     *string // 세션 서랍: 정확히 일치
	SessionLike   *string // 로그 화면 session_id 필터: litellm 처럼 부분 일치
	Scope         *LogScope
	SortBy        string // created_at·cost·total_tokens·latency_ms·ttft_ms·ended_at
	Desc          bool
	// GroupBySession 이면 세션마다 가장 최근 행 하나만 내고 개수도 세션 수로 센다(N 6.3)
	GroupBySession bool
	Offset, Limit  int
}

// sessionKey 는 세션 묶음의 키다. 세션 id 가 없는 요청은 혼자 한 세션이다(N 6.3). 같은 id 라도 키가 다르면 다른 세션이라 key_token 과 함께 묶는다
const sessionKey = "COALESCE(NULLIF(session_id, ''), request_id)"

// MaxLogTotal 은 litellm 처럼 개수를 이만큼에서 자른다(N 6.2)
const MaxLogTotal = 10_000

var logSortColumns = map[string]string{
	"created_at": "created_at", "cost": "cost", "total_tokens": "(prompt_tokens + completion_tokens)",
	"latency_ms": "latency_ms", "ttft_ms": "ttft_ms", "ended_at": "(created_at + latency_ms * interval '1 millisecond')", "model": "model",
}

const logColumns = `request_id, created_at, key_token, user_id, team_id, model, deployment_id, prompt_tokens, completion_tokens,
	cost::float8, status, latency_ms, ttft_ms, http_status, session_id, cache_read_tokens, reasoning_tokens, error_code, diagnostics`

func scanLog(row pgx.CollectableRow) (LogRow, error) {
	var r LogRow
	err := row.Scan(&r.RequestID, &r.CreatedAt, &r.KeyToken, &r.UserID, &r.TeamID, &r.Model, &r.DeploymentID, &r.PromptTokens,
		&r.CompletionTokens, &r.Cost, &r.Status, &r.LatencyMS, &r.TTFTMS, &r.HTTPStatus, &r.SessionID, &r.CacheReadTokens, &r.ReasoningTokens,
		&r.ErrorCode, &r.Diagnostics)
	return r, err
}

// logSource 는 조건에 맞는 행을 읽을 FROM 절이다. 세션으로 묶으면 세션마다 가장 최근 행 하나가 대표다
func logSource(lq LogQuery, w *core.ListQuery) string {
	if !lq.GroupBySession {
		return "request_log " + w.Clause()
	}
	return "(SELECT DISTINCT ON (" + sessionKey + ", key_token) * FROM request_log " + w.Clause() +
		" ORDER BY " + sessionKey + ", key_token, created_at DESC, request_id DESC) latest"
}

// LogRows 는 조건에 맞는 요청 행을 정렬해 Offset 부터 Limit 개 읽는다
func (q *UsageQuery) LogRows(ctx context.Context, lq LogQuery) ([]LogRow, error) {
	w := logWhere(lq)
	order, ok := logSortColumns[lq.SortBy]
	if !ok {
		order = "created_at"
	}
	dir := "ASC"
	if lq.Desc {
		dir = "DESC"
	}
	rows, err := q.db.Q(ctx).Query(ctx, "SELECT "+logColumns+" FROM "+logSource(lq, w)+
		" ORDER BY "+order+" "+dir+" NULLS LAST, request_id "+dir+w.LimitOffset(lq.Limit, lq.Offset), w.Args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanLog)
}

// LogCount 는 조건에 맞는 행 수(세션으로 묶으면 세션 수)다. litellm 처럼 MaxLogTotal 에서 자른다
func (q *UsageQuery) LogCount(ctx context.Context, lq LogQuery) (int, error) {
	w := logWhere(lq)
	selected := "1"
	if lq.GroupBySession {
		selected = "DISTINCT " + sessionKey + ", key_token"
	}
	var total int
	err := q.db.Q(ctx).QueryRow(ctx, "SELECT count(*) FROM (SELECT "+selected+" FROM request_log "+w.Clause()+" LIMIT "+strconv.Itoa(MaxLogTotal)+") t", w.Args...).Scan(&total)
	return total, err
}

// SessionKey 는 세션 하나다. 같은 세션 id 라도 키가 다르면 다른 세션이다(N 6.2). 키가 없는 요청은 KeyToken 이 빈 문자열이다
type SessionKey struct{ SessionID, KeyToken string }

// SessionCounts 는 행들이 속한 세션마다 요청 수다(기간과 상관없이 전부 센다). 세션 id 가 없는 행의 세션은 넣지 않는다(혼자 한 세션이라 1 이다)
func (q *UsageQuery) SessionCounts(ctx context.Context, logs []LogRow) (map[SessionKey]int, error) {
	counts := map[SessionKey]int{}
	var ids []string
	for _, l := range logs {
		if l.SessionID != nil && *l.SessionID != "" && !slices.Contains(ids, *l.SessionID) {
			ids = append(ids, *l.SessionID)
		}
	}
	if len(ids) == 0 {
		return counts, nil
	}
	rows, err := q.db.Q(ctx).Query(ctx, `SELECT session_id, coalesce(key_token, ''), count(*) FROM request_log
		WHERE session_id = ANY($1) GROUP BY 1, 2`, ids)
	if err != nil {
		return nil, err
	}
	var key SessionKey
	var n int
	_, err = pgx.ForEachRow(rows, []any{&key.SessionID, &key.KeyToken, &n}, func() error {
		counts[key] = n
		return nil
	})
	return counts, err
}

// LogPage 는 한 쪽의 행과 전체 개수(MaxLogTotal 에서 자름), 다음 쪽이 있는지다
func (q *UsageQuery) LogPage(ctx context.Context, lq LogQuery) ([]LogRow, int, bool, error) {
	total, err := q.LogCount(ctx, lq)
	if err != nil {
		return nil, 0, false, err
	}
	probe := lq
	probe.Limit = lq.Limit + 1 // 하나 더 읽어 다음 쪽이 있는지 안다
	logs, err := q.LogRows(ctx, probe)
	if err != nil {
		return nil, 0, false, err
	}
	hasMore := len(logs) > lq.Limit
	if hasMore {
		logs = logs[:lq.Limit]
	}
	return logs, total, hasMore, nil
}

// logWhere 는 조건이 있는 것만 WHERE 에 더한다. 슬라이스는 nil 이면 거르지 않고 비어 있으면 아무것도 맞지 않는다
func logWhere(lq LogQuery) *core.ListQuery {
	var w core.ListQuery
	if lq.Start != nil {
		w.Where("created_at >= ?", *lq.Start)
	}
	if lq.End != nil {
		w.Where("created_at <= ?", *lq.End)
	}
	if lq.RequestID != nil {
		w.Where("request_id = ?", *lq.RequestID)
	}
	if lq.UserID != nil {
		w.Where("user_id = ?", *lq.UserID)
	}
	if lq.TeamID != nil {
		w.Where("team_id = ?", *lq.TeamID)
	}
	if lq.KeyToken != nil {
		w.Where("key_token = ?", *lq.KeyToken)
	}
	if lq.DeploymentIDs != nil {
		w.Where("deployment_id = ANY(?)", lq.DeploymentIDs)
	}
	if lq.Model != nil {
		w.Where("model = ?", *lq.Model)
	}
	if lq.Failed != nil {
		w.Where("(status = 'success') = ?", !*lq.Failed)
	}
	if lq.HTTPStatus != nil {
		w.Where("http_status = ?", *lq.HTTPStatus)
	}
	if lq.Search != nil {
		w.Where("?::text IN (request_id, key_token, team_id, user_id, deployment_id, session_id)", *lq.Search)
	}
	if lq.SessionID != nil {
		w.Where("session_id = ?", *lq.SessionID)
	}
	if lq.SessionLike != nil {
		w.Where("session_id LIKE ?", core.LikeContains(*lq.SessionLike))
	}
	if lq.Scope != nil {
		w.Where("(user_id = ? OR team_id = ANY(?))", lq.Scope.UserID, lq.Scope.TeamIDs)
	}
	if lq.KeyTokens != nil {
		w.Where("key_token = ANY(?)", lq.KeyTokens)
	}
	return &w
}

// UserLogQuery 는 로그 화면 사용자 필터의 조회 조건이다. Search 는 사용자 id 에 들어 있는 글자다
type UserLogQuery struct {
	Start, End    time.Time
	Search        *string
	Scope         *LogScope
	Offset, Limit int
}

// LogUsers 는 기간 안 요청의 사용자 id 다(로그 화면 사용자 필터). litellm 처럼 최근 MaxLogTotal 행 안에서 고르고 오름차순으로 쪽을 나눈다
func (q *UsageQuery) LogUsers(ctx context.Context, uq UserLogQuery) ([]string, bool, error) {
	limit := uq.Limit
	w := logWhere(LogQuery{Start: &uq.Start, End: &uq.End, Scope: uq.Scope})
	w.Where("user_id IS NOT NULL AND user_id <> ''")
	outer := ""
	if uq.Search != nil {
		outer = "WHERE user_id ILIKE " + w.Arg(core.LikeContains(*uq.Search))
	}
	rows, err := q.db.Q(ctx).Query(ctx, `
		SELECT DISTINCT user_id FROM (SELECT user_id FROM request_log `+w.Clause()+`
		                              ORDER BY created_at DESC LIMIT `+strconv.Itoa(MaxLogTotal)+`) recent `+outer+`
		ORDER BY user_id`+w.LimitOffset(limit+1, uq.Offset), w.Args...)
	if err != nil {
		return nil, false, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, false, err
	}
	if len(ids) > limit {
		return ids[:limit], true, nil
	}
	return ids, false, nil
}
