package admin

import (
	"context"
	"maps"
	"slices"

	"llm-gateway/internal/auth"
	"llm-gateway/internal/limits"
)

// 지울 때 함께 치울 한도 행. 한도 행은 다른 모듈의 대상을 가리키지만 외래 키가 없어(설계 8.1) admin 이 함께 지운다.
// 무엇이 딸려 있었는지는 auth 쪽 행을 지우기 전에만 알 수 있으므로, 같은 트랜잭션 안에서 지우기 전에 모은다.
// 지우는 핸들러는 이 파일의 함수로 모으고 dropLimits 로 지운다. 규칙을 여기 한곳에 두어 핸들러마다 빠뜨리지 않게 한다

// limitCleanup 은 범위별로 지울 한도 대상 id 다
type limitCleanup map[limits.Scope][]string

// dropLimits 는 모은 한도 행을 지운다. 범위 순서를 늘 같게 해 두 요청이 행을 반대 순서로 잠그지 않게 한다
func (h *Handlers) dropLimits(ctx context.Context, cleanup limitCleanup) error {
	for _, scope := range slices.Sorted(maps.Keys(cleanup)) {
		if err := h.limits.Delete(ctx, scope, cleanup[scope]); err != nil {
			return err
		}
	}
	return nil
}

// userLimits 는 사용자를 지울 때의 한도다: 사용자, 그 사람의 팀원 한도, 그 사람의 키(auth 가 함께 지운다)
func (h *Handlers) userLimits(ctx context.Context, userIDs []string) (limitCleanup, error) {
	cleanup := limitCleanup{limits.ScopeUser: userIDs}
	for _, userID := range userIDs {
		memberships, err := h.teams.MembershipsOf(ctx, userID)
		if err != nil {
			return nil, err
		}
		for _, m := range memberships {
			cleanup[limits.ScopeTeamMember] = append(cleanup[limits.ScopeTeamMember], limits.MemberTarget(m.TeamID, userID))
		}
		if err := h.addKeyLimits(ctx, cleanup, auth.KeyQuery{UserID: &userID}); err != nil {
			return nil, err
		}
	}
	return cleanup, nil
}

// teamLimits 는 팀을 지울 때의 한도다: 팀, 팀원 한도, 팀의 프로젝트(팀과 함께 지워진다), 팀 키(auth 가 사본으로 옮긴다)
func (h *Handlers) teamLimits(ctx context.Context, teamIDs []string) (limitCleanup, error) {
	cleanup := limitCleanup{limits.ScopeTeam: teamIDs}
	members, err := h.teams.Members(ctx, teamIDs)
	if err != nil {
		return nil, err
	}
	for teamID, roster := range members {
		for _, m := range roster {
			cleanup[limits.ScopeTeamMember] = append(cleanup[limits.ScopeTeamMember], limits.MemberTarget(teamID, m.UserID))
		}
	}
	if cleanup[limits.ScopeProject], err = h.projects.IDsOfTeams(ctx, teamIDs); err != nil {
		return nil, err
	}
	for _, teamID := range teamIDs {
		if err := h.addKeyLimits(ctx, cleanup, auth.KeyQuery{TeamID: &teamID}); err != nil {
			return nil, err
		}
	}
	return cleanup, nil
}

// memberLimits 는 팀원을 뺄 때의 한도다: 팀원 한도(다시 들어오는 팀원이 옛 한도·사용액을 물려받지 않게)와 그 팀에서의 그 사람 키.
// user_id 나 이메일로 가리킨 사람이 팀원이 아니면 빈 값이다
func (h *Handlers) memberLimits(ctx context.Context, teamID string, userID, email *string) (limitCleanup, error) {
	members, err := h.teams.Members(ctx, []string{teamID})
	if err != nil {
		return nil, err
	}
	id, found := rosterUser(members[teamID], derefOr(userID, ""), derefOr(email, ""))
	if !found {
		return limitCleanup{}, nil
	}
	cleanup := limitCleanup{limits.ScopeTeamMember: {limits.MemberTarget(teamID, id)}}
	err = h.addKeyLimits(ctx, cleanup, auth.KeyQuery{TeamID: &teamID, UserID: &id})
	return cleanup, err
}

func (h *Handlers) addKeyLimits(ctx context.Context, cleanup limitCleanup, q auth.KeyQuery) error {
	tokens, err := h.keys.Tokens(ctx, q)
	cleanup[limits.ScopeKey] = append(cleanup[limits.ScopeKey], tokens...)
	return err
}
