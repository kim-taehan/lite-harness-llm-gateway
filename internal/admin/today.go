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

func (h *Handlers) today(w http.ResponseWriter, r *http.Request) {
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
	bucketSize, buckets := time.Hour, 24
	if days > 1 {
		bucketSize, buckets = 24*time.Hour, days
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

	var total todaySum
	slots := make([]todaySum, buckets)
	users, teams, keys, models := map[string]*todaySum{}, map[string]*todaySum{}, map[string]*todaySum{}, map[string]*todaySum{}
	for _, tr := range rows {
		sumInto(teams, tr.TeamID, tr) // 팀 합계는 팀원 모두의 요청이다
		// 그 밖의 합계는 볼 수 있는 사람의 것만: 일반 사용자는 자기 요청만
		if scope != nil && (tr.UserID == nil || *tr.UserID != p.UserID) {
			continue
		}
		total.add(tr)
		if i := int(tr.Hour.Sub(since) / bucketSize); i >= 0 && i < buckets {
			slots[i].add(tr)
		}
		sumInto(users, tr.UserID, tr)
		sumInto(keys, tr.KeyToken, tr)
		model := tr.Model
		sumInto(models, &model, tr)
	}
	series := make([]row, buckets)
	for i := range slots {
		series[i] = row{"start": since.Add(time.Duration(i) * bucketSize), "tokens": slots[i].tokens, "requests": slots[i].requests}
	}

	userRows, err := h.todayUsers(r, users)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	teamRows, err := h.todayTeams(r, teams, scope)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	keyRows, err := h.todayKeys(r, keys)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	modelRows := make([]row, 0, len(models))
	for _, name := range slices.Sorted(maps.Keys(models)) {
		modelRows = append(modelRows, models[name].row(row{"model": name}))
	}
	unit := "hour"
	if days > 1 {
		unit = "day"
	}
	core.WriteJSON(w, http.StatusOK, row{
		"days": days, "since": since, "resets_at": dayStart.Add(24 * time.Hour), "now": now,
		"totals":          total.row(row{"users": len(users)}),
		"previous_tokens": previous,
		"unit":            unit, "series": series,
		"users": userRows, "teams": teamRows, "keys": keyRows, "models": modelRows,
	})
}

// tpdLimits 는 대상별 하루 토큰 한도다. 없으면 맵에 없다
func (h *Handlers) tpdLimits(r *http.Request, scope limits.Scope, ids []string) (map[string]int64, error) {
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
func (h *Handlers) todayUsers(r *http.Request, sums map[string]*todaySum) ([]row, error) {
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
func (h *Handlers) todayTeams(r *http.Request, sums map[string]*todaySum, scope *limits.LogScope) ([]row, error) {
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
func (h *Handlers) todayKeys(r *http.Request, sums map[string]*todaySum) ([]row, error) {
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
