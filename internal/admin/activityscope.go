package admin

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"llm-gateway/internal/auth"
	"llm-gateway/internal/limits"
)

// 사용량 화면의 조회 범위: 기간 검사와, 역할에 따라 볼 수 있는 사용자·팀·키를 정한다. 집계는 activity.go

// maxActivityDays 는 litellm 의 기간 상한이다(user aggregated 만 예외, N 2.3)
const maxActivityDays = 400

// activityRange 는 start_date·end_date 를 litellm 규칙대로 읽는다. 틀리면 400 (B) 를 쓰고 ok=false
func activityRange(w http.ResponseWriter, r *http.Request, limitDays bool) (time.Time, time.Time, bool) {
	q := r.URL.Query()
	startRaw, endRaw := q.Get("start_date"), q.Get("end_date")
	if startRaw == "" || endRaw == "" {
		detailError(400, "Please provide start_date and end_date").Write(w)
		return time.Time{}, time.Time{}, false
	}
	start, err1 := time.Parse(time.DateOnly, startRaw)
	end, err2 := time.Parse(time.DateOnly, endRaw)
	switch {
	case err1 != nil || err2 != nil || start.Format(time.DateOnly) != startRaw || end.Format(time.DateOnly) != endRaw:
		detailError(400, "start_date and end_date must be valid YYYY-MM-DD dates").Write(w)
	case end.Before(start):
		detailError(400, "end_date must be on or after start_date").Write(w)
	case limitDays && end.Sub(start) > maxActivityDays*24*time.Hour:
		detailError(400, "Date range must be at most 400 days").Write(w)
	default:
		return start, end, true
	}
	return time.Time{}, time.Time{}, false
}

func splitIDs(v string) []string {
	if v == "" {
		return nil
	}
	var ids []string
	for _, id := range strings.Split(v, ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// activityScope 는 엔티티와 역할에 따른 조회 범위다(N 3.2). team 이면 팀 이름표도 함께 돌려준다
func (h *reportHandlers) activityScope(w http.ResponseWriter, r *http.Request, entity string, f *limits.ActivityFilter) (map[string]*string, bool) {
	ctx, q, p := r.Context(), r.URL.Query(), principal(r.Context())
	if key := q.Get("api_key"); key != "" { // litellm 은 해시로 바꾸지 않고 그대로 맞춘다
		f.KeyTokens = []string{key}
	}
	if entity == entityUser {
		return nil, userActivityScope(w, p, queryString(r, "user_id"), f)
	}
	teamIDs := splitIDs(q.Get("team_ids"))
	f.ExcludeTeamIDs = splitIDs(q.Get("exclude_team_ids"))
	if !p.CanViewAll() {
		var ok bool
		if teamIDs, ok = h.memberTeamScope(w, r, f, teamIDs); !ok {
			return nil, false
		}
	}
	f.TeamIDs = teamIDs
	aliases, err := h.teamAliases(ctx, teamIDs)
	if err != nil {
		h.internalError(w, r, err)
		return nil, false
	}
	return aliases, true
}

// userActivityScope 는 사용자 분석의 조회 범위다. 관리자가 아니면 자기 것만 본다
func userActivityScope(w http.ResponseWriter, p auth.Principal, userID *string, f *limits.ActivityFilter) bool {
	switch {
	case p.CanViewAll():
		f.UserID = userID
	case p.UserID == "":
		detailError(403, "Service-account keys cannot query user analytics. Use a user-bound key, or call as a proxy admin.").Write(w)
		return false
	case userID != nil && *userID != p.UserID:
		detailError(403, "Non-admin users can only view their own spend data.").Write(w)
		return false
	default:
		f.UserID = &p.UserID
	}
	return true
}

// memberTeamScope 는 관리자가 아닌 사용자의 팀 범위다. 고르지 않았으면 자기 팀 전부이고, 소속이 아닌 팀이 있으면 404 를 쓴다.
// 팀 전체를 볼 권한이 없는 팀이 하나라도 있으면 자기 키 사용량만 본다(litellm 과 같다)
func (h *reportHandlers) memberTeamScope(w http.ResponseWriter, r *http.Request, f *limits.ActivityFilter, teamIDs []string) ([]string, bool) {
	ctx, p := r.Context(), principal(r.Context())
	memberships, err := h.teams.MembershipsOf(ctx, p.UserID)
	if err != nil {
		h.internalError(w, r, err)
		return nil, false
	}
	byTeam := map[string]auth.Membership{}
	for _, m := range memberships {
		byTeam[m.TeamID] = m
	}
	if teamIDs == nil {
		// 팀이 없으면 빈 목록(아무것도 안 맞음)이어야 한다. nil 은 "거르지 않음"이라 전체가 보인다
		teamIDs = []string{}
		for _, m := range memberships {
			teamIDs = append(teamIDs, m.TeamID)
		}
	}
	fullView := true
	for _, t := range teamIDs {
		m, member := byTeam[t]
		if !member {
			detailError(404, "User does not belong to Team= "+t+". Call `/user/info` to see user's teams").Write(w)
			return nil, false
		}
		fullView = fullView && mayCall(m, "/team/daily/activity")
	}
	if !fullView {
		own, err := h.ownKeyTokens(ctx, p.UserID)
		if err != nil {
			h.internalError(w, r, err)
			return nil, false
		}
		f.KeyTokens = intersectKeys(f.KeyTokens, own)
	}
	return teamIDs, true
}

func intersectKeys(requested, allowed []string) []string {
	if requested == nil {
		return allowed
	}
	return slices.DeleteFunc(requested, func(k string) bool { return !slices.Contains(allowed, k) })
}

func (h *reportHandlers) ownKeyTokens(ctx context.Context, userID string) ([]string, error) {
	return h.keys.Tokens(ctx, auth.KeyQuery{UserID: &userID, Now: h.now()})
}

// teamAliases 는 팀 id → 별명이다. ids 가 nil 이면 모든 팀이다(litellm team_alias_metadata)
func (h *reportHandlers) teamAliases(ctx context.Context, ids []string) (map[string]*string, error) {
	var teams []auth.Team
	var err error
	if ids == nil {
		teams, err = h.teams.ListByAlias(ctx, nil)
	} else {
		teams, err = h.teams.FindAll(ctx, ids)
	}
	aliases := map[string]*string{}
	for _, t := range teams {
		aliases[t.TeamID] = t.TeamAlias
	}
	return aliases, err
}
