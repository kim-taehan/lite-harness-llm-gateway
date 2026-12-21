package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"llm-gateway/internal/auth"
	"llm-gateway/internal/core"
	"llm-gateway/internal/limits"
)

func (h *Handlers) addMember(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TeamID *string         `json:"team_id"`
		Member json.RawMessage `json:"member"`
	}
	raw, ok := requestBody(w, r, &req)
	if !ok {
		return
	}
	var errs validationError
	if req.TeamID == nil {
		errs = append(errs, missing(raw, "team_id"))
	}
	refs, single := memberRefs(req.Member, raw, &errs)
	if len(errs) > 0 {
		errs.write(w)
		return
	}
	selfJoin, err := h.isSelfJoin(r.Context(), *req.TeamID, refs)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	onTeamMissing := func() { teamMissing(w, *req.TeamID) }
	if !selfJoin && (!h.authorizeTeamMemberWrite(w, r, "/team/member_add", *req.TeamID, onTeamMissing) || !h.mayAddMembers(w, r, refs)) {
		return
	}
	team, added, err := h.teams.AddMembers(r.Context(), *req.TeamID, refs, single)
	var already *auth.AlreadyMemberError
	var mismatch *auth.EmailOwnerMismatchError
	switch {
	case err == nil:
		h.writeAddedMembers(w, r, team, added)
	case errors.Is(err, auth.ErrTeamNotFound):
		teamMissing(w, *req.TeamID)
	case errors.As(err, &already):
		// 중복 멤버만 litellm 에서 (A) 모양이고 type·param 이 다르다
		core.ProxyError{Status: 400, Message: alreadyMessage(already), Type: "team_member_already_in_team", Param: "member"}.Write(w)
	case errors.As(err, &mismatch):
		detailError(400, mismatchMessage(mismatch)).Write(w)
	default:
		h.internalError(w, r, err)
	}
}

// memberRefs 는 member 필드(객체 하나 또는 배열)를 읽는다
func memberRefs(data json.RawMessage, raw map[string]any, errs *validationError) ([]auth.MemberRef, bool) {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*errs = append(*errs, missing(raw, "member"))
		return nil, true
	}
	if strings.HasPrefix(trimmed, "[") {
		var list []memberJSON
		if err := json.Unmarshal(data, &list); err != nil {
			*errs = append(*errs, FieldError{Type: "list_type", Loc: []any{"body", "member"}, Msg: "Input should be a valid list", Input: raw["member"]})
			return nil, false
		}
		refs := make([]auth.MemberRef, len(list))
		for i, m := range list {
			refs[i] = m.ref([]any{"body", "member", i}, errs)
		}
		if len(refs) == 0 {
			*errs = append(*errs, FieldError{Type: "too_short", Loc: []any{"body", "member"}, Msg: "List should have at least 1 item after validation, not 0", Input: raw["member"]})
		}
		return refs, false
	}
	var one memberJSON
	if err := json.Unmarshal(data, &one); err != nil {
		*errs = append(*errs, FieldError{Type: "model_type", Loc: []any{"body", "member"}, Msg: "Input should be a valid dictionary or instance of Member", Input: raw["member"]})
		return nil, true
	}
	return []auth.MemberRef{one.ref([]any{"body", "member"}, errs)}, true
}

func (h *Handlers) writeAddedMembers(w http.ResponseWriter, r *http.Request, team auth.Team, added []auth.User) {
	ctx := r.Context()
	teamRows, members, err := h.teamRows(ctx, []auth.Team{team})
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	userRows, err := h.userRows(ctx, added)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	addedIDs := map[string]bool{}
	for _, u := range added {
		addedIDs[u.UserID] = true
	}
	var addedMembers []auth.TeamMember
	for _, m := range members[team.TeamID] {
		if addedIDs[m.UserID] {
			addedMembers = append(addedMembers, m)
		}
	}
	memberships, err := h.membershipRows(ctx, addedMembers)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	response := teamRows[0]
	response["updated_users"] = userRows
	response["updated_team_memberships"] = memberships
	core.WriteJSON(w, http.StatusOK, response)
}

func (h *Handlers) deleteMember(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TeamID    *string `json:"team_id"`
		UserID    *string `json:"user_id"`
		UserEmail *string `json:"user_email"`
	}
	raw, ok := requestBody(w, r, &req)
	if !ok {
		return
	}
	if errs := memberTargetErrors(raw, req.TeamID, req.UserID, req.UserEmail); len(errs) > 0 {
		errs.write(w)
		return
	}
	onTeamMissing := func() { teamNotInDB(w, *req.TeamID) }
	if !h.authorizeTeamMemberWrite(w, r, "/team/member_delete", *req.TeamID, onTeamMissing) {
		return
	}
	var team auth.Team
	err := h.db.InTx(r.Context(), func(ctx context.Context) error {
		cleanup, err := h.memberLimits(ctx, *req.TeamID, req.UserID, req.UserEmail)
		if err != nil {
			return err
		}
		if team, err = h.teams.RemoveMember(ctx, *req.TeamID, req.UserID, req.UserEmail, principal(ctx).UserID); err != nil {
			return err
		}
		return h.dropLimits(ctx, cleanup)
	})
	switch {
	case err == nil:
		h.writeTeam(w, r, team)
	case errors.Is(err, auth.ErrTeamNotFound):
		teamNotInDB(w, *req.TeamID)
	case errors.Is(err, auth.ErrNotMember):
		detailError(400, "User not found in team").Write(w)
	default:
		h.internalError(w, r, err)
	}
}

// updateMember 는 litellm 처럼 저장 결과가 아니라 요청 값을 되돌려 준다. 팀원 한도는 limits 에 저장한다
// memberUpdateRequest 는 /team/member_update 본문이다
type memberUpdateRequest struct {
	TeamID             *string        `json:"team_id"`
	UserID             *string        `json:"user_id"`
	UserEmail          *string        `json:"user_email"`
	Role               *string        `json:"role"`
	AllowedModels      []string       `json:"allowed_models"`
	TempBudgetIncrease *float64       `json:"temp_budget_increase"`
	TempBudgetExpiry   *string        `json:"temp_budget_expiry"`
	ModelMaxBudget     map[string]any `json:"model_max_budget"`
	memberLimitFields
}

// parse 는 바꿀 역할(보내지 않았으면 nil)과 형식 오류를 낸다
func (req memberUpdateRequest) parse(raw map[string]any) (*auth.TeamRole, validationError) {
	errs := memberTargetErrors(raw, req.TeamID, req.UserID, req.UserEmail)
	if req.Role == nil {
		return nil, errs
	}
	role := auth.TeamRole(*req.Role)
	if !role.Valid() {
		return nil, append(errs, FieldError{Type: "literal_error", Loc: []any{"body", "role"}, Msg: "Input should be 'admin' or 'user'", Input: *req.Role})
	}
	return &role, errs
}

func (h *Handlers) updateMember(w http.ResponseWriter, r *http.Request) {
	var req memberUpdateRequest
	raw, ok := requestBody(w, r, &req)
	if !ok {
		return
	}
	role, errs := req.parse(raw)
	if len(errs) > 0 {
		errs.write(w)
		return
	}
	onTeamMissing := func() { teamNotInDB(w, *req.TeamID) }
	// 거부 문구의 route 가 member_delete 로 찍히는 것은 litellm 원본 버그다(H 3.7). 대시보드가 보이는 문구라 그대로 둔다
	if !h.authorizeTeamMemberWrite(w, r, "/team/member_delete", *req.TeamID, onTeamMissing) {
		return
	}
	var userID string
	err := h.db.InTx(r.Context(), func(ctx context.Context) error {
		var err error
		if userID, err = h.teams.UpdateMember(ctx, *req.TeamID, req.UserID, req.UserEmail, role); err != nil || !req.anySet() {
			return err
		}
		_, err = h.limits.Apply(ctx, limits.ScopeTeamMember, limits.MemberTarget(*req.TeamID, userID), req.patch())
		return err
	})
	var invalid *limits.InvalidError
	switch {
	case err == nil:
		core.WriteJSON(w, http.StatusOK, req.response(userID))
	case errors.As(err, &invalid):
		detailError(400, invalid.Message).Write(w)
	case errors.Is(err, auth.ErrTeamNotFound):
		teamNotInDB(w, *req.TeamID)
	case errors.Is(err, auth.ErrNotMember):
		detailError(400, fmt.Sprintf("User id doesn't exist in team table. Data=user_id=%s, user_email=%s",
			derefOr(req.UserID, "None"), derefOr(req.UserEmail, "None"))).Write(w)
	default:
		h.internalError(w, r, err)
	}
}

func (req memberUpdateRequest) response(userID string) row {
	return row{
		"user_id": userID, "user_email": req.UserEmail, "team_id": *req.TeamID,
		"max_budget_in_team": req.MaxBudgetInTeam.Value, "tpm_limit": req.TPMLimit.Value, "rpm_limit": req.RPMLimit.Value,
		"budget_duration": req.BudgetDuration.Value, "allowed_models": req.AllowedModels,
		"temp_budget_increase": req.TempBudgetIncrease, "temp_budget_expiry": req.TempBudgetExpiry,
		"model_max_budget": req.ModelMaxBudget,
	}
}

// memberLimitFields 는 팀원 한도 필드다(/team/member_update, 팀원 일괄 수정). 보내지 않으면 그대로 두고 null 이면 지운다
type memberLimitFields struct {
	MaxBudgetInTeam core.Change[float64] `json:"max_budget_in_team"`
	TPMLimit        core.Change[int64]   `json:"tpm_limit"`
	RPMLimit        core.Change[int64]   `json:"rpm_limit"`
	BudgetDuration  core.Change[string]  `json:"budget_duration"`
}

func (f memberLimitFields) anySet() bool {
	return f.MaxBudgetInTeam.Set || f.TPMLimit.Set || f.RPMLimit.Set || f.BudgetDuration.Set
}

func (f memberLimitFields) patch() limits.Patch {
	return limits.Patch{MaxBudget: f.MaxBudgetInTeam, TPMLimit: f.TPMLimit, RPMLimit: f.RPMLimit, BudgetDuration: f.BudgetDuration}
}

func memberTargetErrors(raw map[string]any, teamID, userID, userEmail *string) validationError {
	var errs validationError
	if teamID == nil {
		errs = append(errs, missing(raw, "team_id"))
	}
	if userID == nil && userEmail == nil {
		errs = append(errs, FieldError{Type: "value_error", Loc: []any{"body"}, Msg: "Value error, Either user_id or user_email must be provided", Input: raw})
	}
	return errs
}

func alreadyMessage(e *auth.AlreadyMemberError) string {
	existing := make([]string, len(e.Existing))
	for i, m := range e.Existing {
		existing[i] = fmt.Sprintf("Member(user_id=%s, user_email=%s, role=%s)", m.UserID, derefOr(m.UserEmail, "None"), m.Role)
	}
	list := "[" + strings.Join(existing, ", ") + "]"
	if !e.Single {
		return "All users are already in team. Existing members=" + list
	}
	return fmt.Sprintf("User already in team. Member: user_id=%s, user_email=%s. Existing members=%s",
		derefOr(e.Member.UserID, "None"), derefOr(e.Member.UserEmail, "None"), list)
}
