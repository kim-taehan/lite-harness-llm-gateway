package auth

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"llm-gateway/internal/core"
)

// Users 는 사용자 관리다. admin 모듈의 관리 API 가 부른다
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

func (u *Users) findBySSOSubject(ctx context.Context, subject string) (User, error) {
	if subject == "" {
		return User{}, ErrUserNotFound
	}
	return u.one(ctx, "SELECT "+userColumns+" FROM app_user WHERE sso_user_id = $1", subject)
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

var (
	// ErrMergeSameUser 는 같은 계정끼리 합치려 할 때다
	ErrMergeSameUser = errors.New("합칠 두 계정이 같다")
	// ErrSourceNotSSO 는 옮길 SSO 주체가 없는 계정을 합치려 할 때다
	ErrSourceNotSSO = errors.New("SSO 로 들어온 계정이 아니다")
	// ErrTargetSSOLinked 는 받을 계정이 이미 다른 SSO 주체에 묶여 있을 때다
	ErrTargetSSOLinked = errors.New("받을 계정이 이미 다른 SSO 주체에 묶여 있다")
)

// MergeSSO 는 source 의 SSO 주체를 target 으로 옮기고 source 를 지운다(Delete 와 같이 키도 지운다). 이후 그 주체의 SSO 로그인은 target 으로 들어온다.
// source 의 사용 기록(request_log)은 source user_id 그대로 남는다. 실패: *NotFoundError, ErrMergeSameUser, ErrSourceNotSSO, ErrTargetSSOLinked
func (u *Users) MergeSSO(ctx context.Context, targetID, sourceID string) error {
	if targetID == sourceID {
		return ErrMergeSameUser
	}
	return u.db.InTx(ctx, func(ctx context.Context) error {
		found, err := u.FindAll(ctx, []string{targetID, sourceID})
		if err != nil {
			return err
		}
		if missing := firstMissing([]string{targetID, sourceID}, found, func(user User) string { return user.UserID }); missing != "" {
			return &NotFoundError{ID: missing}
		}
		target, source := found[0], found[1]
		if target.UserID != targetID {
			target, source = source, target
		}
		switch {
		case source.SSOUserID == nil:
			return ErrSourceNotSSO
		case target.SSOUserID != nil && *target.SSOUserID != *source.SSOUserID:
			return ErrTargetSSOLinked
		}
		// sso_user_id 가 unique 라 source 에서 먼저 뺀다. 그래야 Delete 가 남기는 deleted_user 에도 주체가 남지 않아
		// 지운 사용자 검사(SEC-05)가 그 주체의 로그인을 막지 않는다
		if _, err := u.db.Q(ctx).Exec(ctx, "UPDATE app_user SET sso_user_id = NULL WHERE user_id = $1", sourceID); err != nil {
			return err
		}
		if _, err := u.Delete(ctx, []string{sourceID}); err != nil {
			return err
		}
		_, err = u.db.Q(ctx).Exec(ctx, "UPDATE app_user SET sso_user_id = $2, updated_at = now() WHERE user_id = $1", targetID, *source.SSOUserID)
		return err
	})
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

// SetPassword 는 비밀번호를 정한다(관리자 /user/update, 초대 온보딩, 본인 변경). 빈 문자열이면 비밀번호 로그인을 막는다.
// litellm 처럼 정책을 검사하고(*PasswordPolicyError), 그 사용자의 대시보드 세션과 데스크탑 로그인 키를 모두 끊는다.
// byAdmin 이면 다음 로그인 때 본인이 바꾸게 한다(password_reset_required)
func (u *Users) SetPassword(ctx context.Context, userID, password string, byAdmin bool, at time.Time) error {
	var stored *string
	if password != "" {
		if err := checkPasswordPolicy(password); err != nil {
			return err
		}
		hashed, err := hashPassword(password)
		if err != nil {
			return err
		}
		stored = &hashed
	}
	tag, err := u.db.Q(ctx).Exec(ctx, `
		UPDATE app_user SET password_hash = $2, password_reset_required = $3, ui_sessions_revoked_at = $4, password_changed_at = $4, updated_at = now()
		WHERE user_id = $1`, userID, stored, byAdmin && stored != nil, at.UTC().Truncate(time.Microsecond))
	if err == nil && tag.RowsAffected() == 0 {
		return ErrUserNotFound
	}
	return err
}

// revokeUISessions 는 그 사용자의 지금까지 대시보드 세션을 모두 끊는다(로그아웃). 로그인 키는 DB 에 없어서 시각으로 가른다
func (u *Users) revokeUISessions(ctx context.Context, userID string, at time.Time) error {
	_, err := u.db.Q(ctx).Exec(ctx, "UPDATE app_user SET ui_sessions_revoked_at = $2 WHERE user_id = $1", userID, at)
	return err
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

// ErrBadCredentials 는 아이디나 비밀번호가 틀렸다. 어느 쪽이 틀렸는지 알리지 않는다
var ErrBadCredentials = errors.New("아이디 또는 비밀번호가 틀렸다")

// checkPassword 는 이메일(대소문자 무시) 또는 user_id 와 비밀번호로 사용자를 찾는다
func (u *Users) checkPassword(ctx context.Context, login, password string) (User, error) {
	var hash *string
	var userID string
	err := u.db.Q(ctx).QueryRow(ctx,
		"SELECT user_id, password_hash FROM app_user WHERE lower(user_email) = lower($1) OR user_id = $1 ORDER BY (user_id = $1) DESC LIMIT 1", login).
		Scan(&userID, &hash)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && hash == nil) {
		// 사용자가 없어도 같은 시간이 걸리게 한 번 계산한다(아이디가 있는지 알아내는 것을 막는다)
		if _, err := verifyPasswordLimited(ctx, dummyPasswordHash(), password); err != nil {
			return User{}, err
		}
		return User{}, ErrBadCredentials
	}
	if err != nil {
		return User{}, err
	}
	matched, err := verifyPasswordLimited(ctx, *hash, password)
	if err != nil {
		return User{}, err
	}
	if !matched {
		return User{}, ErrBadCredentials
	}
	if needsRehash(*hash) {
		if err := u.rehashPassword(ctx, userID, *hash, password); err != nil {
			return User{}, err
		}
	}
	return u.Find(ctx, userID)
}

// rehashPassword 는 litellm 에서 옮긴 해시를 지금 방식으로 다시 저장한다. 원문은 로그인 순간에만 알 수 있다.
// 세션을 끊지 않으려고 password_hash 만 바꾸고, 그 사이 비밀번호가 바뀌었으면 덮지 않는다
func (u *Users) rehashPassword(ctx context.Context, userID, oldHash, password string) error {
	hashed, err := hashPassword(password)
	if err != nil {
		return err
	}
	_, err = u.db.Q(ctx).Exec(ctx, "UPDATE app_user SET password_hash = $3 WHERE user_id = $1 AND password_hash = $2", userID, oldHash, hashed)
	return err
}

// dummyPasswordHash 는 시간 맞추기용이다. 어떤 비밀번호와도 맞지 않는다. 처음 쓸 때 한 번만 만든다(기동을 늦추지 않게)
var dummyPasswordHash = sync.OnceValue(func() string {
	h, _ := hashPassword(randomURLSafe(32))
	return h
})

// upsertSSOUser 는 SSO 콜백의 사용자다(K 2.4). 먼저 SSO 주체(sub)가 묶인 계정을 찾고(설계 9장 차이), 없으면 user_id(이메일)로, 그다음 이메일로 찾고,
// 모두 없으면 user_id 를 이메일로 해 internal_user_viewer 로 만든다(litellm 기본).
// 있으면 이메일만 갱신하고 별칭은 비어 있을 때만 채운다. 역할은 바꾸지 않는다
func (u *Users) upsertSSOUser(ctx context.Context, c oidcClaims) (User, error) {
	email := strings.ToLower(c.Email)
	userID := email
	if userID == "" {
		userID = c.PreferredUsername
	}
	// litellm 기본은 별칭이 Keycloak sub(UUID)가 된다(K 2.4). 화면에 UUID 가 보이지 않게 이름 클레임을 쓴다(설계 9장 차이)
	alias := c.Name
	if alias == "" {
		alias = c.PreferredUsername
	}
	var result User
	err := u.db.InTx(ctx, func(ctx context.Context) error {
		existing, err := u.findSSOAccount(ctx, c.Subject, userID, email)
		switch {
		case errors.Is(err, ErrUserNotFound):
			result, err = u.createSSOUser(ctx, c.Subject, userID, email, alias)
		case err == nil:
			result, err = u.linkSSOUser(ctx, existing, c, email, alias)
		}
		return err
	})
	return result, err
}

// findSSOAccount 는 SSO 로그인이 들어갈 기존 계정을 sub → user_id → 이메일 순서로 찾는다. 없으면 ErrUserNotFound
func (u *Users) findSSOAccount(ctx context.Context, subject, userID, email string) (User, error) {
	// 관리자가 SSO 계정을 기존 계정에 합치면(MergeSSO) user_id·이메일이 클레임과 달라도 sub 로 그 계정에 들어온다.
	// 빈 sub 로는 찾지 않는다(빈 값이 묶인 계정에 들어오면 안 된다)
	existing, err := u.findBySSOSubject(ctx, subject)
	if errors.Is(err, ErrUserNotFound) {
		existing, err = u.Find(ctx, userID)
	}
	if errors.Is(err, ErrUserNotFound) && email != "" {
		// litellm 에서 옮긴 사용자는 user_id 가 UUID 라 이메일로 한 번 더 찾는다. 묶어도 되는지는 linkSSOUser 의 검사가 같게 본다
		existing, err = u.FindByEmail(ctx, email)
	}
	return existing, err
}

// createSSOUser 는 처음 들어온 SSO 사용자를 "새 사용자 기본값"(역할·모델·팀)으로 만든다
func (u *Users) createSSOUser(ctx context.Context, subject, userID, email, alias string) (User, error) {
	// 관리자가 지운 사용자는 토큰이 아직 유효해도 다시 만들지 않는다(SEC-05)
	var deleted bool
	if err := u.db.Q(ctx).QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM deleted_user WHERE user_id = $1 OR sso_user_id = $2)",
		userID, subject).Scan(&deleted); err != nil {
		return User{}, err
	}
	if deleted {
		return User{}, errSSOUserDeleted
	}
	role, models, teams, err := u.newUserDefaults(ctx)
	if err != nil {
		return User{}, err
	}
	created, err := u.one(ctx, `
		INSERT INTO app_user (user_id, user_email, user_alias, user_role, models, sso_user_id, metadata)
		VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING `+userColumns,
		userID, nullIfEmpty(email), nullIfEmpty(alias), role, models, subject, map[string]any{"auth_provider": "generic"})
	if err != nil {
		return User{}, err
	}
	// 지워진 팀은 건너뛴다(설정에 남은 팀 하나 때문에 로그인이 막히면 안 된다)
	_, err = u.db.Q(ctx).Exec(ctx, `
		INSERT INTO team_member (team_id, user_id, role)
		SELECT team_id, $1, $2 FROM team WHERE team_id = ANY($3) ON CONFLICT DO NOTHING`, created.UserID, TeamRoleUser, teams)
	return created, err
}

// linkSSOUser 는 기존 계정에 SSO 주체를 잇고 이메일·별칭을 채운다. 역할은 바꾸지 않는다
func (u *Users) linkSSOUser(ctx context.Context, existing User, c oidcClaims, email, alias string) (User, error) {
	// 이메일만 같다고 남의 계정에 들어오면 안 된다. 이미 다른 SSO 주체에 묶인 계정은 거부하고,
	// 아직 SSO 에 묶이지 않은 계정(관리자가 만든 계정)은 IdP 가 이메일을 확인하지 않았으면 묶지 않는다(litellm 은 둘 다 안 본다, 설계 9장)
	switch {
	case existing.Disabled():
		return User{}, errUserDisabled
	case existing.SSOUserID != nil && *existing.SSOUserID != c.Subject:
		return User{}, errSSOSubjectMismatch
	case existing.SSOUserID == nil && c.EmailVerified != nil && !*c.EmailVerified:
		return User{}, errSSOEmailUnverified
	}
	return u.one(ctx, `
		UPDATE app_user SET user_email = coalesce($2, user_email), user_alias = coalesce(user_alias, $3),
		       sso_user_id = coalesce(sso_user_id, $4), updated_at = now()
		WHERE user_id = $1 RETURNING `+userColumns, existing.UserID, nullIfEmpty(email), nullIfEmpty(alias), c.Subject)
}

// DefaultUserParamsSetting 은 대시보드 "Default User Settings" 가 저장하는 core.Settings 이름이다(litellm default_internal_user_params).
// 새 SSO 사용자의 역할·모델을 이것으로 정하므로 소유 모듈인 auth 가 이름을 정하고 admin 이 쓴다
const DefaultUserParamsSetting = "default_internal_user_params"

var (
	errSSOSubjectMismatch = errors.New("이 이메일은 다른 SSO 주체에 묶여 있다")
	errSSOEmailUnverified = errors.New("IdP 가 확인하지 않은 이메일로 기존 계정에 들어올 수 없다")
	errSSOUserDeleted     = errors.New("관리자가 지운 사용자다. 관리자가 다시 만들어야 들어올 수 있다")
	errUserDisabled       = errors.New("정지한 계정이다")
)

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

// newUserDefaults 는 SSO 로 처음 들어온 사용자의 역할·모델·팀이다. 대시보드 "Default User Settings"
// (litellm default_internal_user_params)에 값이 있으면 그것을, 없으면 litellm 기본(internal_user_viewer, 모델·팀 없음)을 쓴다
func (u *Users) newUserDefaults(ctx context.Context) (role core.Role, models, teams []string, err error) {
	stored, err := core.NewSettings(u.db).Get(ctx, DefaultUserParamsSetting)
	if err != nil {
		return "", nil, nil, err
	}
	role = core.RoleInternalUserViewer
	if r, ok := stored["user_role"].(string); ok && r != "" {
		role = core.Role(r)
	}
	models = stringList(stored["models"])
	if models == nil {
		models = []string{} // app_user.models 는 NOT NULL 이다
	}
	return role, models, stringList(stored["teams"]), nil
}

func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
