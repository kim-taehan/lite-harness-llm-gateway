package auth

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"llm-gateway/internal/core"
)

// Users 는 사용자 관리다. admin 모듈의 관리 API 가 부른다. SSO 계정 잇기는 ssousers.go, 비밀번호는 userpasswords.go
type Users struct {
	db    *core.DB
	cache *KeyCache
}

func NewUsers(db *core.DB, cache *KeyCache) *Users { return &Users{db: db, cache: cache} }

const userColumns = "user_id, user_email, user_alias, user_role, models, metadata, sso_user_id, ui_sessions_revoked_at, password_changed_at, password_reset_required, disabled_at, created_at, updated_at"

func scanUser(row pgx.Row) (User, error) {
	var u User
	err := row.Scan(&u.UserID, &u.UserEmail, &u.UserAlias, &u.UserRole, &u.Models, &u.Metadata, &u.SSOUserID, &u.UISessionsRevokedAt,
		&u.PasswordChangedAt, &u.PasswordResetRequired, &u.DisabledAt, &u.CreatedAt, &u.UpdatedAt)
	return u, err
}

// Create 는 사용자를 만들고, TeamID 가 있으면 그 팀에 role=user 로 넣는다(litellm 과 같다). 소속 팀 id 를 함께 돌려준다.
// 실패: ErrUserIDTaken, *EmailTakenError, ErrTeamNotFound
func (u *Users) Create(ctx context.Context, input NewUser) (User, []string, error) {
	userID := core.NewUUID()
	if input.UserID != nil && *input.UserID != "" {
		userID = *input.UserID
	}
	var created User
	var teamIDs []string
	err := u.db.InTx(ctx, func(ctx context.Context) error {
		if _, err := u.Find(ctx, userID); err == nil {
			return ErrUserIDTaken
		} else if !errors.Is(err, ErrUserNotFound) {
			return err
		}
		if input.UserEmail != nil {
			if owner, err := u.FindByEmail(ctx, *input.UserEmail); err == nil {
				return &EmailTakenError{Existing: deref(owner.UserEmail)}
			} else if !errors.Is(err, ErrUserNotFound) {
				return err
			}
		}
		var err error
		created, err = u.insert(ctx, userID, input)
		if err != nil || input.TeamID == nil {
			return err
		}
		var exists bool
		if err := u.db.Q(ctx).QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM team WHERE team_id = $1)", *input.TeamID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrTeamNotFound
		}
		teamIDs = []string{*input.TeamID}
		_, err = u.db.Q(ctx).Exec(ctx, "INSERT INTO team_member (team_id, user_id, role) VALUES ($1, $2, 'user')", *input.TeamID, userID)
		return err
	})
	return created, teamIDs, err
}

// Find 는 사용자 하나다. 없으면 ErrUserNotFound
func (u *Users) Find(ctx context.Context, userID string) (User, error) {
	return u.one(ctx, "SELECT "+userColumns+" FROM app_user WHERE user_id = $1", userID)
}

// FindByEmail 은 이메일로 찾는다(대소문자 무시, litellm 과 같다). 없으면 ErrUserNotFound
func (u *Users) FindByEmail(ctx context.Context, email string) (User, error) {
	return u.one(ctx, "SELECT "+userColumns+" FROM app_user WHERE lower(user_email) = lower($1)", email)
}

func (u *Users) FindAll(ctx context.Context, userIDs []string) ([]User, error) {
	return u.list(ctx, "SELECT "+userColumns+" FROM app_user WHERE user_id = ANY($1)", userIDs)
}

// TeamIDs 는 사용자별 소속 팀 id 다(litellm 사용자 행의 teams 배열)
func (u *Users) TeamIDs(ctx context.Context, userIDs []string) (map[string][]string, error) {
	rows, err := u.db.Q(ctx).Query(ctx,
		"SELECT user_id, team_id FROM team_member WHERE user_id = ANY($1) ORDER BY created_at, team_id", userIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string][]string{}
	for rows.Next() {
		var userID, teamID string
		if err := rows.Scan(&userID, &teamID); err != nil {
			return nil, err
		}
		result[userID] = append(result[userID], teamID)
	}
	return result, rows.Err()
}

// Update 는 보낸 필드만 바꾼다. 실패: ErrUserNotFound, *EmailTakenError
func (u *Users) Update(ctx context.Context, userID string, patch UserPatch) (User, error) {
	var updated User
	err := u.db.InTx(ctx, func(ctx context.Context) error {
		if _, err := u.Find(ctx, userID); err != nil {
			return err
		}
		if patch.UserEmail.Value != nil {
			owner, err := u.FindByEmail(ctx, *patch.UserEmail.Value)
			if err == nil && owner.UserID != userID {
				return &EmailTakenError{Existing: deref(owner.UserEmail)}
			}
			if err != nil && !errors.Is(err, ErrUserNotFound) {
				return err
			}
		}
		set := core.NewUpdateSet(userID)
		if patch.UserEmail.Set {
			set.Set("user_email", patch.UserEmail.Value)
		}
		if patch.UserAlias.Set {
			set.Set("user_alias", patch.UserAlias.Value)
		}
		if patch.UserRole.Set {
			set.Set("user_role", patch.UserRole.Value)
		}
		if patch.Models.Set {
			set.Set("models", patch.Models.Or([]string{}))
		}
		if patch.Metadata.Set {
			set.Set("metadata", patch.Metadata.Value)
		}
		if patch.DisabledAt.Set {
			set.Set("disabled_at", patch.DisabledAt.Value)
		}
		var err error
		updated, err = u.one(ctx, "UPDATE app_user SET "+set.Assignments()+" WHERE user_id = $1 RETURNING "+userColumns, set.Args...)
		return err
	})
	if err == nil && (patch.UserRole.Set || patch.DisabledAt.Set) {
		// 키의 역할·정지는 소유자 사용자 행에서 온다. 바뀌면 그 사용자 키 캐시를 지운다
		u.db.AfterCommit(ctx, func() { u.cache.forgetUser(userID) })
	}
	return updated, err
}

// Delete 는 사용자와 그 키를 지우고(팀원 행은 외래 키로 함께) 지운 수를 돌려준다. 하나라도 없으면 아무것도 지우지 않고 *NotFoundError 다
func (u *Users) Delete(ctx context.Context, userIDs []string) (int64, error) {
	var deleted int64
	err := u.db.InTx(ctx, func(ctx context.Context) error {
		found, err := u.FindAll(ctx, userIDs)
		if err != nil {
			return err
		}
		if missing := firstMissing(userIDs, found, func(user User) string { return user.UserID }); missing != "" {
			return &NotFoundError{ID: missing}
		}
		// 아직 유효한 SSO 토큰이 계정을 다시 만들지 못하게 지운 사용자를 남긴다(SEC-05)
		if _, err := u.db.Q(ctx).Exec(ctx, `
			INSERT INTO deleted_user (user_id, sso_user_id) SELECT user_id, sso_user_id FROM app_user WHERE user_id = ANY($1)
			ON CONFLICT (user_id) DO UPDATE SET sso_user_id = excluded.sso_user_id, deleted_at = now()`, userIDs); err != nil {
			return err
		}
		// litellm 은 사용자의 키를 사본 없이 지운다(H 4.3)
		if _, err := u.db.Q(ctx).Exec(ctx, "DELETE FROM api_key WHERE user_id = ANY($1)", userIDs); err != nil {
			return err
		}
		tag, err := u.db.Q(ctx).Exec(ctx, "DELETE FROM app_user WHERE user_id = ANY($1)", userIDs)
		deleted = tag.RowsAffected()
		return err
	})
	if err == nil {
		u.db.AfterCommit(ctx, func() { u.cache.forgetUser(userIDs...) })
	}
	return deleted, err
}

// Page 는 /user/list 의 한 쪽이다
func (u *Users) Page(ctx context.Context, q UserQuery) (core.Page[User], error) {
	var lq core.ListQuery
	if q.Role != nil {
		lq.Where("user_role = ?", *q.Role)
	}
	switch len(q.UserIDs) {
	case 0:
	case 1:
		// litellm: user_ids 가 하나면 부분 일치(대소문자 무시), 여러 개면 정확히 일치
		lq.Where("user_id ILIKE ?", core.LikeContains(q.UserIDs[0]))
	default:
		lq.Where("user_id = ANY(?)", q.UserIDs)
	}
	if len(q.SSOUserIDs) > 0 {
		lq.Where("sso_user_id = ANY(?)", q.SSOUserIDs)
	}
	if q.UserEmailContains != nil {
		lq.Where("user_email ILIKE ?", core.LikeContains(*q.UserEmailContains))
	}
	if q.Search != nil {
		lq.Where("(user_id ILIKE ? OR user_email ILIKE ?)", core.LikeContains(*q.Search), core.LikeContains(*q.Search))
	}
	if q.TeamID != nil {
		lq.Where("user_id IN (SELECT user_id FROM team_member WHERE team_id = ?)", *q.TeamID)
	}
	var total int64
	if err := u.db.Q(ctx).QueryRow(ctx, "SELECT count(*) FROM app_user "+lq.Clause(), lq.Args...).Scan(&total); err != nil {
		return core.Page[User]{}, err
	}
	order := orderBy(q.SortBy, []string{"user_id", "user_email", "created_at", "user_alias", "user_role"}, q.SortOrder, "user_id")
	if q.Rank != nil {
		order = q.Rank.orderBy(&lq, "user_id", "user_id", q.SortOrder)
	}
	sql := "SELECT " + userColumns + " FROM app_user " + lq.Clause() + order + lq.Page(q.Page, q.PageSize)
	items, err := u.list(ctx, sql, lq.Args...)
	return core.Page[User]{Items: items, Total: total}, err
}

// resolveMember 는 팀원 참조를 사용자로 푼다. litellm 처럼 없는 사용자는 internal_user 로 만든다
// (user_id 로 오면 그 id 로, 이메일로만 오면 새 uuid 로). 실패: *EmailOwnerMismatchError
func (u *Users) resolveMember(ctx context.Context, ref MemberRef) (User, error) {
	internalUser := core.RoleInternalUser
	if ref.UserID == nil {
		user, err := u.FindByEmail(ctx, deref(ref.UserEmail))
		if errors.Is(err, ErrUserNotFound) {
			return u.insert(ctx, core.NewUUID(), NewUser{UserEmail: ref.UserEmail, UserRole: &internalUser})
		}
		return user, err
	}
	if ref.UserEmail != nil {
		owner, err := u.FindByEmail(ctx, *ref.UserEmail)
		if err == nil && owner.UserID != *ref.UserID {
			return User{}, &EmailOwnerMismatchError{Email: *ref.UserEmail, UserID: *ref.UserID}
		}
		if err != nil && !errors.Is(err, ErrUserNotFound) {
			return User{}, err
		}
	}
	user, err := u.Find(ctx, *ref.UserID)
	if errors.Is(err, ErrUserNotFound) {
		return u.insert(ctx, *ref.UserID, NewUser{UserEmail: ref.UserEmail, UserRole: &internalUser})
	}
	return user, err
}

// insert 는 사용자 행을 넣는다. 아이디는 부르는 쪽이 정한 값(생성 포함)이라 in.UserID 대신 쓴다
// 관리자가 같은 id 로 다시 만드는 것이므로 지운 사용자 기록을 지운다(SSO 가 다시 들어올 수 있다)
func (u *Users) insert(ctx context.Context, userID string, in NewUser) (User, error) {
	models := orEmpty(in.Models)
	if _, err := u.db.Q(ctx).Exec(ctx, "DELETE FROM deleted_user WHERE user_id = $1", userID); err != nil {
		return User{}, err
	}
	return u.one(ctx, `
		INSERT INTO app_user (user_id, user_email, user_alias, user_role, models, metadata)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING `+userColumns, userID, in.UserEmail, in.UserAlias, in.UserRole, models, in.Metadata)
}

func (u *Users) one(ctx context.Context, sql string, args ...any) (User, error) {
	user, err := scanUser(u.db.Q(ctx).QueryRow(ctx, sql, args...))
	return user, core.NotFoundAs(err, ErrUserNotFound)
}

func (u *Users) list(ctx context.Context, sql string, args ...any) ([]User, error) {
	return core.QueryRows(ctx, u.db, scanUser, sql, args...)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ensureProxyAdmin 은 대시보드 관리자 로그인(admin + 마스터 키)의 사용자 행을 proxy_admin 으로 맞춘다. 없으면 만든다(litellm 과 같다)
func (u *Users) ensureProxyAdmin(ctx context.Context, userID string) (User, error) {
	user, err := u.one(ctx, `
		INSERT INTO app_user (user_id, user_role) VALUES ($1, $2)
		ON CONFLICT (user_id) DO UPDATE SET user_role = excluded.user_role, updated_at = now()
		RETURNING `+userColumns, userID, core.RoleProxyAdmin)
	if err == nil {
		u.db.AfterCommit(ctx, func() { u.cache.forgetUser(userID) }) // 역할이 바뀌었을 수 있다
	}
	return user, err
}

// userDisabledError 는 정지한 계정의 요청을 막는 오류다(SEC-05)
func userDisabledError(userID string) core.ProxyError {
	return core.ProxyError{Status: 403, Type: "auth_error", Param: "None",
		Message: "User '" + userID + "' is disabled. Ask an admin to re-enable the account."}
}

// userDeletedError 는 지운 사용자의 SSO 토큰으로 계정을 다시 만들려는 요청의 오류다(SEC-05)
func userDeletedError() core.ProxyError {
	return core.ProxyError{Status: 403, Type: "auth_error", Param: "None",
		Message: "This account was deleted by an admin. Ask an admin to re-create it."}
}

func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
