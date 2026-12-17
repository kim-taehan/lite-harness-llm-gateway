package admin

import (
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"

	"llm-gateway/internal/core"
	"llm-gateway/internal/limits"
)

// GET /gateway/today — 관리 화면 "오늘"·"사람"의 쿼터 미터 자료(litellm 에 없는 우리 API, docs/webui.md).
// 하루 토큰 한도가 다시 세는 UTC 0시부터의 사람·팀·키·모델별 토큰과 하루 한도(tpd_limit)를 한 번에 준다.
// ?days=7·30 이면 그만큼 앞 날짜의 0시부터 묶고, 시간 칸 대신 날짜 칸(series)을 준다.
// 관리자(읽기 전용 포함)는 전부, 그 밖의 사용자는 자기 사용량과 소속 팀의 합계만 받는다

type todaySum struct {
	tokens, requests, failed, ttftSum, ttftCount int64
}

func (s *todaySum) add(r limits.TodayRow) {
	s.tokens += r.Tokens
	s.requests += r.Requests
	s.failed += r.Failed
	s.ttftSum += r.TTFTSum
	s.ttftCount += r.TTFTCount
}

func (s *todaySum) row(extra row) row {
	out := row{"tokens": s.tokens, "requests": s.requests, "failed": s.failed}
	if s.ttftCount > 0 {
		out["avg_ttft_ms"] = s.ttftSum / s.ttftCount
	}
	maps.Copy(out, extra)
	return out
}

func sumInto(sums map[string]*todaySum, id *string, r limits.TodayRow) {
	if id == nil {
		return
	}
	if sums[*id] == nil {
		sums[*id] = &todaySum{}
	}
	sums[*id].add(r)
}

// todayDays 는 고를 수 있는 기간(일)이다. 그 밖의 값은 오늘(1)로 본다
var todayDays = []int{1, 7, 30}

func (h *reportHandlers) today(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p := principal(ctx)
	now := h.now().UTC()
	dayStart := now.Truncate(24 * time.Hour) // UTC 0시(하루 한도가 다시 세는 시각)
	days := 1
	if n, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil && slices.Contains(todayDays, n) {
		days = n
	}
	// 오늘이면 시간 칸 24개, 그보다 길면 날짜 칸. 한도(tpd_limit)는 하루 단위라 기간이 길어도 하루 값을 준다
	since := dayStart.AddDate(0, 0, -(days - 1))
	slots := todaySlots{since: since, size: time.Hour, count: 24, unit: "hour"}
	if days > 1 {
		slots.size, slots.count, slots.unit = 24*time.Hour, days, "day"
	}
	var scope *limits.LogScope
	if !p.CanViewAll() {
		teams, err := h.users.TeamIDs(ctx, []string{p.UserID})
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		scope = &limits.LogScope{UserID: p.UserID, TeamIDs: teams[p.UserID]}
	}
	rows, err := h.usage.Today(ctx, since, scope)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	// 견줄 값: 바로 앞 같은 길이의 기간에서 지금과 같은 시점까지(오늘이면 "어제 이 시각까지")
	window := time.Duration(days) * 24 * time.Hour
	previous, err := h.usage.TokensBetween(ctx, since.Add(-window), now.Add(-window), scope)
	if err != nil {
		h.internalError(w, r, err)
		return
	}

	var onlyUser *string
	if scope != nil {
		onlyUser = &p.UserID
	}
	sums := sumToday(rows, slots, onlyUser)

	userRows, err := h.todayUsers(r, sums.users)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	teamRows, err := h.todayTeams(r, sums.teams, scope)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	keyRows, err := h.todayKeys(r, sums.keys)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	core.WriteJSON(w, http.StatusOK, row{
		"days": days, "since": since, "resets_at": dayStart.Add(24 * time.Hour), "now": now,
		"totals":          sums.total.row(row{"users": len(sums.users)}),
		"previous_tokens": previous,
		"unit":            slots.unit, "series": sums.series(slots),
		"users": userRows, "teams": teamRows, "keys": keyRows, "models": sums.modelRows(),
	})
}

// todaySlots 는 그래프 칸이다. 오늘이면 시간 칸 24개, 그보다 길면 날짜 칸
type todaySlots struct {
	since time.Time
	size  time.Duration
	count int
	unit  string // "hour"·"day"
}

// todayTotals 는 기간의 행을 칸·대상별로 합친 것이다
type todayTotals struct {
	total                      todaySum
	slots                      []todaySum
	users, teams, keys, models map[string]*todaySum
}

// sumToday 는 행을 합친다. 팀 합계는 팀원 모두의 요청이고, 그 밖의 합계는 onlyUser 가 있으면 그 사람의 요청만 센다
func sumToday(rows []limits.TodayRow, slots todaySlots, onlyUser *string) todayTotals {
	t := todayTotals{slots: make([]todaySum, slots.count),
		users: map[string]*todaySum{}, teams: map[string]*todaySum{}, keys: map[string]*todaySum{}, models: map[string]*todaySum{}}
	for _, tr := range rows {
		sumInto(t.teams, tr.TeamID, tr)
		if onlyUser != nil && (tr.UserID == nil || *tr.UserID != *onlyUser) {
			continue
		}
		t.total.add(tr)
		if i := int(tr.Hour.Sub(slots.since) / slots.size); i >= 0 && i < slots.count {
			t.slots[i].add(tr)
		}
		sumInto(t.users, tr.UserID, tr)
		sumInto(t.keys, tr.KeyToken, tr)
		model := tr.Model
		sumInto(t.models, &model, tr)
	}
	return t
}

func (t todayTotals) series(slots todaySlots) []row {
	series := make([]row, len(t.slots))
	for i, s := range t.slots {
		series[i] = row{"start": slots.since.Add(time.Duration(i) * slots.size), "tokens": s.tokens, "requests": s.requests}
	}
	return series
}

func (t todayTotals) modelRows() []row {
	out := make([]row, 0, len(t.models))
	for _, name := range slices.Sorted(maps.Keys(t.models)) {
		out = append(out, t.models[name].row(row{"model": name}))
	}
	return out
}

// tpdLimits 는 대상별 하루 토큰 한도다. 없으면 맵에 없다
func (h *reportHandlers) tpdLimits(r *http.Request, scope limits.Scope, ids []string) (map[string]int64, error) {
	policies, err := h.limits.Find(r.Context(), scope, ids)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for id, p := range policies {
		if p.TPDLimit != nil {
			out[id] = *p.TPDLimit
		}
	}
	return out, nil
}

func limitOrNil(limits map[string]int64, id string) any {
	if v, ok := limits[id]; ok {
		return v
	}
	return nil
}

// todayUsers 는 오늘 요청이 있었던 사람이다. 요청이 없는 사람은 화면이 사용자 목록과 합쳐 0 으로 보인다
func (h *reportHandlers) todayUsers(r *http.Request, sums map[string]*todaySum) ([]row, error) {
	ids := slices.Sorted(maps.Keys(sums))
	found, err := h.users.FindAll(r.Context(), ids)
	if err != nil {
		return nil, err
	}
	emails := map[string]*string{}
	for _, u := range found {
		emails[u.UserID] = u.UserEmail
	}
	tpd, err := h.tpdLimits(r, limits.ScopeUser, ids)
	if err != nil {
		return nil, err
	}
	out := make([]row, 0, len(ids))
	for _, id := range ids {
		out = append(out, sums[id].row(row{"user_id": id, "user_email": emails[id], "tpd_limit": limitOrNil(tpd, id)}))
	}
	return out, nil
}

// todayTeams 는 볼 수 있는 팀 전부다(요청이 없어도 한도 미터가 보이게). 관리자는 모든 팀, 그 밖은 소속 팀이다
func (h *reportHandlers) todayTeams(r *http.Request, sums map[string]*todaySum, scope *limits.LogScope) ([]row, error) {
	var visible []string
	if scope != nil {
		visible = scope.TeamIDs
		if len(visible) == 0 {
			return []row{}, nil
		}
	}
	aliases, err := h.teamAliases(r.Context(), visible)
	if err != nil {
		return nil, err
	}
	ids := slices.Sorted(maps.Keys(aliases))
	tpd, err := h.tpdLimits(r, limits.ScopeTeam, ids)
	if err != nil {
		return nil, err
	}
	out := make([]row, 0, len(ids))
	for _, id := range ids {
		sum := sums[id]
		if sum == nil {
			sum = &todaySum{}
		}
		out = append(out, sum.row(row{"team_id": id, "team_alias": aliases[id], "tpd_limit": limitOrNil(tpd, id)}))
	}
	return out, nil
}

// todayKeys 는 오늘 쓰인 키다. 로그인 세션 키는 DB 에 없어 별명 없이(key_exists=false) 나온다
func (h *reportHandlers) todayKeys(r *http.Request, sums map[string]*todaySum) ([]row, error) {
	tokens := slices.Sorted(maps.Keys(sums))
	meta, err := h.keyMetadata(r.Context(), tokens)
	if err != nil {
		return nil, err
	}
	tpd, err := h.tpdLimits(r, limits.ScopeKey, tokens)
	if err != nil {
		return nil, err
	}
	out := make([]row, 0, len(tokens))
	for _, token := range tokens {
		m := meta[token]
		out = append(out, sums[token].row(row{"token": token, "key_alias": m["key_alias"], "user_id": m["user_id"], "key_exists": m["key_exists"], "tpd_limit": limitOrNil(tpd, token)}))
	}
	return out, nil
}
