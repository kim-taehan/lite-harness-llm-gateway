// 사용자 비밀번호를 정하고 비밀번호 로그인을 확인한다. 사용자 CRUD 는 users.go

package auth

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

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
