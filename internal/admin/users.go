package admin

import (
	"context"
	"errors"
	"net/http"
	"time"

	"llm-gateway/internal/auth"
	"llm-gateway/internal/core"
	"llm-gateway/internal/limits"
)

// litellm 사용자 관리 API(H_team_user_contract.md 4장, I 3.1)

// litellm /user/new·/user/update 에 들어갈 수 있는 역할(UR:21-30). 다른 값은 422
var assignableRoles = []core.Role{core.RoleProxyAdmin, core.RoleProxyAdminViewer, core.RoleInternalUser, core.RoleInternalUserViewer}

func roleError(field string, value core.Role) *FieldError {
	for _, r := range assignableRoles {
		if r == value {
			return nil
		}
	}
	return &FieldError{Type: "enum", Loc: []any{"body", field},
		Msg: "Input should be 'proxy_admin', 'proxy_admin_viewer', 'internal_user' or 'internal_user_viewer'", Input: string(value)}
}

// newUserRequest 는 /user/new 본문이다
type newUserRequest struct {
	UserID    *string        `json:"user_id"`
	UserEmail *string        `json:"user_email"`
	UserAlias *string        `json:"user_alias"`
	UserRole  *core.Role     `json:"user_role"`
	Models    []string       `json:"models"`
	Metadata  map[string]any `json:"metadata"`
	TeamID    *string        `json:"team_id"`
	Password  *string        `json:"password"`
	limitFields
	// 사용자와 함께 만드는 키(litellm auto_create_key, 기본 true). 키 예산은 사용자 예산과 따로 key_max_budget·key_budget_duration 이다
	AutoCreateKey     *bool                `json:"auto_create_key"`
	KeyAlias          *string              `json:"key_alias"`
	Duration          *string              `json:"duration"`
	KeyMaxBudget      core.Change[float64] `json:"key_max_budget"`
	KeyBudgetDuration core.Change[string]  `json:"key_budget_duration"`
}

// keyPatch 는 함께 만드는 키의 한도다. litellm generate_key_helper_fn 처럼 속도·동시성·모델별 한도는 사용자와 같고 예산만 키 전용 칸이다
func (req newUserRequest) keyPatch() limits.Patch {
	return limits.Patch{MaxBudget: req.KeyMaxBudget, BudgetDuration: req.KeyBudgetDuration, TPMLimit: req.TPMLimit, TPDLimit: req.TPDLimit,
		RPMLimit: req.RPMLimit, MaxParallelRequests: req.MaxParallelRequests, ModelBudgets: req.ModelMaxBudget}
}

func (req newUserRequest) validate(raw map[string]any) validationError {
	var errs validationError
	if req.UserRole != nil {
		if e := roleError("user_role", *req.UserRole); e != nil {
			errs = append(errs, *e)
		}
	}
	if req.Password != nil {
		// litellm 은 비밀번호를 /user/new 로 받지 않는다(UR:36-44)
		errs = append(errs, FieldError{Type: "value_error", Loc: []any{"body"}, Msg: "Value error, Setting password via /user/new is not allowed. Use /invitation/new instead.", Input: raw})
	}
	return errs
}

func (h *Handlers) createUser(w http.ResponseWriter, r *http.Request) {
	var req newUserRequest
	raw, ok := requestBody(w, r, &req)
	if !ok {
		return
	}
	if errs := req.validate(raw); len(errs) > 0 {
		errs.write(w)
		return
	}
	if req.Metadata == nil {
		req.Metadata = map[string]any{}
	}
	input := auth.NewUser{UserID: req.UserID, UserEmail: req.UserEmail, UserAlias: req.UserAlias, UserRole: req.UserRole,
		Models: req.Models, Metadata: req.Metadata, TeamID: req.TeamID}
	var expires *time.Time
	if req.Duration != nil && *req.Duration != "" {
		at, err := expiresAfter(*req.Duration, h.now().UTC())
		if err != nil {
			plainProxyError(500, err.Error()).Write(w) // /key/generate 와 같은 응답
			return
		}
		expires = &at
	}

	var user auth.User
	var teamIDs []string
	var policy limits.Policy
	var plain string
	var key *auth.Key
	err := h.db.InTx(r.Context(), func(ctx context.Context) error {
		var err error
		if user, teamIDs, err = h.users.Create(ctx, input); err != nil {
			return err
		}
		if policy, err = h.limits.Apply(ctx, limits.ScopeUser, user.UserID, req.patch()); err != nil {
			return err
		}
		if req.AutoCreateKey != nil && !*req.AutoCreateKey {
			return nil // 대시보드는 false 를 보낸다
		}
		created, k, err := h.createKeyWithLimits(ctx, auth.NewKey{KeyAlias: nonEmpty(req.KeyAlias), UserID: &user.UserID, TeamID: req.TeamID,
			Models: req.Models, Metadata: req.Metadata, KeyType: "default", Expires: expires, CreatedBy: principal(ctx).UserID}, req.keyPatch())
		plain, key = created, &k
		return err
	})
	if err != nil {
		h.createUserFailed(w, r, err, req)
		return
	}
	// NewUserResponse 는 키 발급 응답 모양을 겸한다. auto_create_key 가 false 면 litellm 처럼 key 가 빈 문자열이다
	response := userRow(user, teamIDs, policy)
	response["key"], response["key_name"], response["expires"] = "", nil, nil
	if key != nil {
		response["key"], response["key_name"], response["expires"] = plain, key.KeyName, key.Expires
	}
	response["team_id"] = req.TeamID
	core.WriteJSON(w, http.StatusOK, response)
}

func (h *Handlers) createUserFailed(w http.ResponseWriter, r *http.Request, err error, req newUserRequest) {
	var invalid *limits.InvalidError
	var taken *auth.EmailTakenError
	switch {
	case errors.As(err, &invalid):
		proxyError(400, invalid.Message).Write(w)
	case errors.Is(err, auth.ErrUserIDTaken):
		proxyError(409, "User with id "+derefOr(req.UserID, "")+" already exists").Write(w)
	case errors.As(err, &taken):
		proxyError(409, "User with email "+taken.Existing+" already exists").Write(w)
	case errors.Is(err, auth.ErrTeamNotFound):
		proxyError(400, "Team doesn't exist in db. Team="+derefOr(req.TeamID, "")+". Create team via `/team/new` call.").Write(w)
	case errors.Is(err, auth.ErrKeyAliasTaken):
		aliasTakenError(derefOr(req.KeyAlias, "")).Write(w) // 함께 만드는 키의 별칭(/key/generate 와 같은 응답)
	default:
		h.internalError(w, r, err)
	}
}

// userUpdate 는 /user/update 본문이다. /user/bulk_update 의 사용자 한 명도 같은 모양이다(I 3.4)
type userUpdate struct {
	UserID    *string                     `json:"user_id"`
	UserEmail core.Change[string]         `json:"user_email"`
	UserAlias core.Change[string]         `json:"user_alias"`
	UserRole  core.Change[core.Role]      `json:"user_role"`
	Models    core.Change[[]string]       `json:"models"`
	Metadata  core.Change[map[string]any] `json:"metadata"`
	Password  *string                     `json:"password"`
	// Disabled 가 true 면 계정을 정지하고 false·null 이면 풀어 준다(SEC-05, litellm 에 없는 칸)
	Disabled core.Change[bool] `json:"disabled"`
	limitFields
}

func (u userUpdate) validate(raw any) validationError {
	var errs validationError
	if u.UserID == nil && u.UserEmail.Value == nil {
		errs = append(errs, FieldError{Type: "value_error", Loc: []any{"body"}, Msg: "Value error, Either user_id or user_email must be provided", Input: raw})
	}
	if u.UserRole.Value != nil {
		if e := roleError("user_role", *u.UserRole.Value); e != nil {
			errs = append(errs, *e)
		}
	}
	return errs
}

// applyUserUpdate 는 사용자 한 명을 고친다(신원·비밀번호·한도를 한 트랜잭션으로)
func (h *Handlers) applyUserUpdate(ctx context.Context, req userUpdate) (auth.User, limits.Policy, error) {
	var user auth.User
	var policy limits.Policy
	err := h.db.InTx(ctx, func(ctx context.Context) error {
		userID, err := h.updateTarget(ctx, req.UserID, req.UserEmail.Value)
		if err != nil {
			return err
		}
		patch := auth.UserPatch{UserEmail: req.UserEmail, UserAlias: req.UserAlias, UserRole: req.UserRole, Models: req.Models, Metadata: req.Metadata}
		if req.UserID == nil {
			patch.UserEmail = core.Change[string]{} // 이메일로 찾았으면 그 이메일은 바꾸는 값이 아니다
		}
		if req.Disabled.Set {
			patch.DisabledAt = core.Change[time.Time]{Set: true}
			if req.Disabled.Or(false) {
				patch.DisabledAt = core.To(h.now().UTC())
			}
		}
		if user, err = h.users.Update(ctx, userID, patch); err != nil {
			return err
		}
		// litellm: 관리자가 /user/update 로 비밀번호를 정할 수 있다(해시로 저장, 응답에는 싣지 않는다)
		if req.Password != nil {
			if err := h.users.SetPassword(ctx, userID, *req.Password, true, h.now()); err != nil {
				return err
			}
		}
		policy, err = h.limits.Apply(ctx, limits.ScopeUser, userID, req.patch())
		return err
	})
	return user, policy, err
}

func (h *Handlers) updateUser(w http.ResponseWriter, r *http.Request) {
	var req userUpdate
	raw, ok := requestBody(w, r, &req)
	if !ok {
		return
	}
	if errs := req.validate(raw); len(errs) > 0 {
		errs.write(w)
		return
	}
	// /user/update 는 litellm 에서 auth_error·"None" 으로 감싼다(IU:1729-1746)
	// /user/update 의 message 는 {'error': …} repr 로 감싼다
	userUpdateError := func(status int, message string) core.ProxyError { return authStyle(status, pyDict("error", message)) }
	user, policy, err := h.applyUserUpdate(r.Context(), req)
	var invalid *limits.InvalidError
	var taken *auth.EmailTakenError
	var weak *auth.PasswordPolicyError
	switch {
	case errors.As(err, &weak):
		core.ProxyError{Status: 400, Message: weak.Message, Type: "validation_error", Param: "password"}.Write(w)
	case err == nil:
		teamIDs, err := h.users.TeamIDs(r.Context(), []string{user.UserID})
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		core.WriteJSON(w, http.StatusOK, row{"user_id": user.UserID, "data": userRow(user, teamIDs[user.UserID], policy)})
	case errors.As(err, &invalid):
		userUpdateError(400, invalid.Message).Write(w)
	case errors.Is(err, auth.ErrUserNotFound):
		// litellm 은 proxy_admin 이 없는 user_id 로 부르면 사용자를 만든다. 버그로 보고 따르지 않는다(설계 9장)
		userUpdateError(404, "User not found, passed user_id="+derefOr(req.UserID, derefOr(req.UserEmail.Value, ""))).Write(w)
	case errors.As(err, &taken):
		userUpdateError(409, "User with email "+taken.Existing+" already exists").Write(w)
	default:
		h.internalError(w, r, err)
	}
}

// updateTarget 은 수정할 사용자의 id 다. user_id 가 없으면 이메일로 찾는다
func (h *Handlers) updateTarget(ctx context.Context, userID, email *string) (string, error) {
	if userID != nil {
		return *userID, nil
	}
	user, err := h.users.FindByEmail(ctx, *email)
	return user.UserID, err
}

func (h *Handlers) deleteUsers(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UserIDs []string `json:"user_ids"`
	}
	raw, ok := requestBody(w, r, &req)
	if !ok {
		return
	}
	if req.UserIDs == nil {
		validationError{missing(raw, "user_ids")}.write(w)
		return
	}
	ids := unique(req.UserIDs)
	var deleted int64
	err := h.db.InTx(r.Context(), func(ctx context.Context) error {
		memberTargets, err := h.memberTargetsOfUsers(ctx, ids)
		if err != nil {
			return err
		}
		if deleted, err = h.users.Delete(ctx, ids); err != nil {
			return err
		}
		if err := h.limits.Delete(ctx, limits.ScopeTeamMember, memberTargets); err != nil {
			return err
		}
		return h.limits.Delete(ctx, limits.ScopeUser, ids)
	})
	var notFound *auth.NotFoundError
	switch {
	case err == nil:
		// litellm 은 지운 사용자 수를 JSON 정수 하나로 돌려준다
		core.WriteJSON(w, http.StatusOK, deleted)
	case errors.As(err, &notFound):
		detailError(404, "User not found, passed user_id="+notFound.ID).Write(w)
	default:
		h.internalError(w, r, err)
	}
}

// mergeSSOUser 는 SSO 로 따로 생긴 계정(source)을 기존 계정(target)에 합친다(litellm 에 없다).
// 회사 IdP 가 이메일을 주지 않아 SSO 로그인이 기존 계정을 찾지 못할 때 관리자가 잇는다. source 는 /user/delete 처럼 지운다
func (h *Handlers) mergeSSOUser(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TargetUserID string `json:"target_user_id"`
		SourceUserID string `json:"source_user_id"`
	}
	raw, ok := requestBody(w, r, &req)
	if !ok {
		return
	}
	var errs validationError
	if req.TargetUserID == "" {
		errs = append(errs, missing(raw, "target_user_id"))
	}
	if req.SourceUserID == "" {
		errs = append(errs, missing(raw, "source_user_id"))
	}
	if len(errs) > 0 {
		errs.write(w)
		return
	}
	err := h.db.InTx(r.Context(), func(ctx context.Context) error {
		memberTargets, err := h.memberTargetsOfUsers(ctx, []string{req.SourceUserID})
		if err != nil {
			return err
		}
		if err := h.users.MergeSSO(ctx, req.TargetUserID, req.SourceUserID); err != nil {
			return err
		}
		if err := h.limits.Delete(ctx, limits.ScopeTeamMember, memberTargets); err != nil {
			return err
		}
		return h.limits.Delete(ctx, limits.ScopeUser, []string{req.SourceUserID})
	})
	var notFound *auth.NotFoundError
	switch {
	case err == nil:
		core.WriteJSON(w, http.StatusOK, row{"user_id": req.TargetUserID, "deleted_user_id": req.SourceUserID})
	case errors.As(err, &notFound):
		detailError(404, "User not found, passed user_id="+notFound.ID).Write(w)
	case errors.Is(err, auth.ErrMergeSameUser):
		detailError(400, "target_user_id and source_user_id must be different users.").Write(w)
	case errors.Is(err, auth.ErrSourceNotSSO):
		detailError(400, "User "+req.SourceUserID+" has no SSO identity to move.").Write(w)
	case errors.Is(err, auth.ErrTargetSSOLinked):
		detailError(409, "User "+req.TargetUserID+" is already linked to a different SSO identity.").Write(w)
	default:
		h.internalError(w, r, err)
	}
}

// memberTargetsOfUsers 는 사용자들이 속한 모든 팀의 팀원 한도 대상 id 다
func (h *Handlers) memberTargetsOfUsers(ctx context.Context, userIDs []string) ([]string, error) {
	var targets []string
	for _, userID := range userIDs {
		memberships, err := h.teams.MembershipsOf(ctx, userID)
		if err != nil {
			return nil, err
		}
		for _, m := range memberships {
			targets = append(targets, limits.MemberTarget(m.TeamID, userID))
		}
	}
	return targets, nil
}

// userInfo 는 v1 /user/info 다. 대시보드는 쓰지 않지만(v2 를 쓴다) API 호환을 위해 둔다
func (h *Handlers) userInfo(w http.ResponseWriter, r *http.Request) {
	ctx, p := r.Context(), principal(r.Context())
	userID := r.URL.Query().Get("user_id")
	if userID == "" && p.CanViewAll() {
		// 관리자가 user_id 없이 부르면 litellm 은 모든 팀과 호출자 본인 행을 준다
		h.adminUserInfo(w, r)
		return
	}
	if userID == "" {
		userID = p.UserID // 비관리자는 본인이다
	}
	if userID == "" {
		userIDRequired().Write(w)
		return
	}
	if !p.CanViewAll() && userID != p.UserID {
		core.ProxyError{Status: 403, Type: "internal_server_error",
			Message: "key not allowed to access this user's info. user_id=" + userID + ", key's user_id=" + p.UserID}.Write(w)
		return
	}
	user, err := h.users.Find(ctx, userID)
	if errors.Is(err, auth.ErrUserNotFound) {
		core.ProxyError{Status: 404, Message: "User " + userID + " not found", Type: "internal_server_error"}.Write(w)
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	userRows, err := h.userRows(ctx, []auth.User{user})
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	teamIDs, _ := userRows[0]["teams"].([]string)
	teams, err := h.teams.FindAll(ctx, teamIDs)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	teamRows, _, err := h.teamRows(ctx, teams)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	keyRows, err := h.userKeys(ctx, userID)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	core.WriteJSON(w, http.StatusOK, row{"user_id": userID, "user_info": userRows[0], "keys": keyRows, "teams": teamRows})
}

// maxUserInfoKeys 는 /user/info 에 싣는 키 수의 상한이다(litellm 은 전부 싣는다. 한 사람의 키가 이보다 많을 일은 드물다)
const maxUserInfoKeys = 1000

// userKeys 는 그 사용자의 키 행이다(키 목록 화면과 같은 모양)
func (h *Handlers) userKeys(ctx context.Context, userID string) ([]row, error) {
	page, err := h.keys.Page(ctx, auth.KeyQuery{UserID: &userID, Page: 1, PageSize: maxUserInfoKeys})
	if err != nil {
		return nil, err
	}
	return h.keyRows(ctx, page.Items)
}

func (h *Handlers) adminUserInfo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	caller := principal(ctx)
	var userInfo any
	if user, err := h.users.Find(ctx, caller.UserID); err == nil {
		userRows, err := h.userRows(ctx, []auth.User{user})
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		userInfo = userRows[0]
	} else if !errors.Is(err, auth.ErrUserNotFound) {
		h.internalError(w, r, err)
		return
	}
	teams, err := h.teams.ListByAlias(ctx, nil)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	teamRows, _, err := h.teamRows(ctx, teams)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	keyRows, err := h.userKeys(ctx, caller.UserID)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	core.WriteJSON(w, http.StatusOK, row{"user_id": caller.UserID, "user_info": userInfo, "keys": keyRows, "teams": teamRows})
}

// userInfoV2 는 사용자 상세 화면의 본체다. 평면 객체이고 teams 는 id 배열이다
func (h *Handlers) userInfoV2(w http.ResponseWriter, r *http.Request) {
	p := principal(r.Context())
	userID := r.URL.Query().Get("user_id")
	if userID == "" {
		userID = p.UserID
	}
	if userID == "" {
		userIDRequired().Write(w)
		return
	}
	// litellm 은 사용자 없음과 권한 없음을 구분하지 않고 둘 다 404 다. 본인, 관리자 계열, 같은 팀의 admin 만 본다
	notFound := core.ProxyError{Status: 404, Message: "User not found: " + userID, Type: "internal_server_error"}
	if !p.CanViewAll() && userID != p.UserID {
		shared, err := h.sharesAdminTeam(r.Context(), p.UserID, userID)
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		if !shared {
			notFound.Write(w)
			return
		}
	}
	user, err := h.users.Find(r.Context(), userID)
	if errors.Is(err, auth.ErrUserNotFound) {
		notFound.Write(w)
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	userRows, err := h.userRows(r.Context(), []auth.User{user})
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	full := userRows[0]
	response := row{"model_max_budget_usage": nil}
	for _, k := range []string{"user_id", "user_email", "user_alias", "user_role", "spend", "max_budget", "tpm_limit", "rpm_limit",
		"models", "budget_duration", "budget_reset_at", "metadata", "created_at", "updated_at", "sso_user_id", "teams",
		"object_permission", "model_max_budget"} {
		response[k] = full[k]
	}
	core.WriteJSON(w, http.StatusOK, response)
}

// userIDRequired 는 사용자 없는 키가 user_id 없이 부를 때의 litellm 오류다
func userIDRequired() core.ProxyError {
	return core.ProxyError{Status: 400, Type: "internal_server_error",
		Message: "user_id is required. Either pass it as a query parameter or authenticate with a user-bound key."}
}

func (h *Handlers) listUsers(w http.ResponseWriter, r *http.Request) {
	if !principal(r.Context()).CanViewAll() {
		detailError(403, "Only proxy admins and organization admins can list users.").Write(w)
		return
	}
	var errs validationError
	page := queryInt(r, "page", 1, 1, 0, &errs)
	pageSize := queryInt(r, "page_size", 25, 1, 100, &errs)
	if len(errs) > 0 {
		errs.write(w)
		return
	}
	sortBy := r.URL.Query().Get("sort_by")
	var rank *auth.Ranking
	switch sortBy {
	case "", "user_id", "user_email", "created_at", "user_alias", "user_role":
	case "spend":
		// 사용액은 limits 의 표에 있어 사용자 쿼리가 직접 정렬할 수 없다. 사용액 순서를 만들어 넘긴다
		var err error
		if rank, err = h.rankBy(r.Context(), limits.ScopeUser, "spend"); err != nil {
			h.internalError(w, r, err)
			return
		}
		sortBy = ""
	default:
		detailError(400, "Invalid sort column. Must be one of: user_id, user_email, created_at, spend, user_alias, user_role").Write(w)
		return
	}
	order := auth.SortAsc
	switch r.URL.Query().Get("sort_order") {
	case "", "asc":
	case "desc":
		order = auth.SortDesc
	default:
		detailError(400, "Invalid sort order. Must be 'asc' or 'desc'").Write(w)
		return
	}
	result, err := h.users.Page(r.Context(), auth.UserQuery{
		Role: queryString(r, "role"), UserIDs: queryList(r, "user_ids"), SSOUserIDs: queryList(r, "sso_user_ids"),
		UserEmailContains: queryString(r, "user_email"), Search: queryString(r, "search"), TeamID: queryString(r, "team"),
		SortBy: sortBy, SortOrder: order, Rank: rank, Page: page, PageSize: pageSize,
	})
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	userRows, err := h.userRows(r.Context(), result.Items)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	ids := make([]string, len(result.Items))
	for i, u := range result.Items {
		ids[i] = u.UserID
	}
	keyCounts, err := h.keys.CountByUser(r.Context(), ids)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	for i, u := range userRows {
		u["key_count"] = keyCounts[ids[i]]
	}
	core.WriteJSON(w, http.StatusOK, row{
		"users": userRows, "total": result.Total, "page": page, "page_size": pageSize, "total_pages": totalPages(result.Total, pageSize),
	})
}
