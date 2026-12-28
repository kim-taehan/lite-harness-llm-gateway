// SSO 로그인으로 들어온 계정을 기존 사용자와 잇는다. 사용자 CRUD 는 users.go

package auth

import (
	"context"
	"errors"
	"strings"

	"llm-gateway/internal/core"
)

func (u *Users) findBySSOSubject(ctx context.Context, subject string) (User, error) {
	if subject == "" {
		return User{}, ErrUserNotFound
	}
	return u.one(ctx, "SELECT "+userColumns+" FROM app_user WHERE sso_user_id = $1", subject)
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
