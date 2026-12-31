package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"

	"github.com/jackc/pgx/v5"

	"llm-gateway/internal/core"
)

// SSO 로그인 토큰 보관(litellm SSOIdentityAssertion). SSO 로그인 때 IdP 가 준 id_token·refresh_token 을 봉해 두고,
// 앱이 POST /gateway/sso/idp_token 으로 부르면 refresh_token 으로 새 access token 을 받아 본인에게 내준다.
// litellm 은 MCP 서버를 사용자 대신 부를 때 서버 안에서만 쓰지만, 우리는 MCP 가 없고 앱(플러그인)이 사내 API 를 부를 때 쓴다(설계 9장).
// 게이트웨이는 이 토큰으로 다른 서비스를 직접 부르지 않는다

// errNoSSOAssertion 은 이 사용자의 SSO 로그인 토큰이 없을 때다(SSO 로 로그인한 적이 없거나, 켜기 전에 로그인했거나, 마스터 키가 바뀌었다)
var errNoSSOAssertion = errors.New("저장한 SSO 로그인 토큰이 없다")

// ssoAssertion 은 봉하기 전 값이다
type ssoAssertion struct {
	IDToken      string `json:"id_token,omitempty"`
	RefreshToken string `json:"refresh_token"`
}

// String 과 LogValue 는 토큰을 드러내지 않는다
func (ssoAssertion) String() string { return "ssoAssertion(****)" }

func (a ssoAssertion) LogValue() slog.Value { return slog.StringValue(a.String()) }

// ssoAssertions 는 sso_identity_assertion 표다
type ssoAssertions struct {
	db  *core.DB
	box *SecretBox
	// 갱신을 한 줄로 세운다. refresh_token 을 돌려 쓰는 IdP 는 같은 토큰을 두 번 쓰면 재사용 공격으로 보고 세션을 끊는다(litellm 도 사용자별로 하나씩만 보낸다).
	// 앱이 expires_in 동안 토큰을 들고 쓰므로 갱신은 드물다
	// 잠금은 사용자별이다. 하나로 두면 한 사용자의 IdP 호출이 느릴 때 모든 사용자가 줄을 선다. 맵은 사용자 수만큼만 자란다
	refreshMu    sync.Mutex
	refreshLocks map[string]*sync.Mutex
}

// refreshLock 은 그 사용자의 갱신 잠금이다
func (s *ssoAssertions) refreshLock(userID string) *sync.Mutex {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	if s.refreshLocks == nil {
		s.refreshLocks = map[string]*sync.Mutex{}
	}
	lock, ok := s.refreshLocks[userID]
	if !ok {
		lock = &sync.Mutex{}
		s.refreshLocks[userID] = lock
	}
	return lock
}

// save 는 로그인 때 받은 토큰을 덮어 쓴다. refresh_token 이 없으면 나중에 새 access token 을 받을 수 없으니 저장하지 않는다
func (s *ssoAssertions) save(ctx context.Context, userID string, a ssoAssertion) error {
	if a.RefreshToken == "" {
		return nil
	}
	plain, err := json.Marshal(a)
	if err != nil {
		return err
	}
	_, err = s.db.Q(ctx).Exec(ctx, `
		INSERT INTO sso_identity_assertion (user_id, assertion_sealed) VALUES ($1, $2)
		ON CONFLICT (user_id) DO UPDATE SET assertion_sealed = EXCLUDED.assertion_sealed, updated_at = now()`, userID, s.box.Seal(string(plain)))
	if err != nil {
		return fmt.Errorf("SSO 로그인 토큰 저장: %w", err)
	}
	return nil
}

func (s *ssoAssertions) load(ctx context.Context, userID string) (ssoAssertion, error) {
	var sealed []byte
	err := s.db.Q(ctx).QueryRow(ctx, "SELECT assertion_sealed FROM sso_identity_assertion WHERE user_id = $1", userID).Scan(&sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return ssoAssertion{}, errNoSSOAssertion
	}
	if err != nil {
		return ssoAssertion{}, fmt.Errorf("SSO 로그인 토큰 읽기: %w", err)
	}
	plain, err := s.box.Open(sealed)
	if err != nil {
		return ssoAssertion{}, errNoSSOAssertion // 마스터 키가 바뀌었다. 다시 로그인하면 새로 저장된다
	}
	var a ssoAssertion
	if err := json.Unmarshal([]byte(plain), &a); err != nil {
		return ssoAssertion{}, errNoSSOAssertion
	}
	return a, nil
}

// freshAccessToken 은 저장한 refresh_token 으로 새 access token 을 받는다. IdP 가 refresh_token 을 새로 주면 그것으로 바꿔 둔다
func (s *ssoAssertions) freshAccessToken(ctx context.Context, oidc *oidcClient, userID string) (oidcTokens, error) {
	lock := s.refreshLock(userID)
	lock.Lock()
	defer lock.Unlock()
	stored, err := s.load(ctx, userID)
	if err != nil {
		return oidcTokens{}, err
	}
	tokens, err := oidc.refresh(ctx, stored.RefreshToken)
	if err != nil {
		return oidcTokens{}, err
	}
	if tokens.RefreshToken != "" && tokens.RefreshToken != stored.RefreshToken {
		next := ssoAssertion{IDToken: stored.IDToken, RefreshToken: tokens.RefreshToken}
		if tokens.IDToken != "" {
			next.IDToken = tokens.IDToken
		}
		// 요청이 끊겨도 새 refresh_token 은 남겨야 한다. 옛 것은 IdP 가 이미 버렸을 수 있다
		if err := s.save(context.WithoutCancel(ctx), userID, next); err != nil {
			return oidcTokens{}, err
		}
	}
	return tokens, nil
}

// keepSSOAssertion 은 SSO 콜백에서 받은 토큰을 저장한다. 실패해도 로그인은 막지 않는다(앱의 IdP 토큰 요청만 다시 로그인하라고 답한다)
func (l *Login) keepSSOAssertion(ctx context.Context, userID string, tokens oidcTokens) {
	if l.assertions == nil {
		return
	}
	if tokens.RefreshToken == "" {
		l.logger.Warn("IdP 가 refresh_token 을 주지 않아 SSO 로그인 토큰을 저장하지 않았다", "user_id", userID)
		return
	}
	if err := l.assertions.save(ctx, userID, ssoAssertion{IDToken: tokens.IDToken, RefreshToken: tokens.RefreshToken}); err != nil {
		l.logger.Error("SSO 로그인 토큰 저장 실패", "user_id", userID, "err", err)
	}
}

// idpReauthState 는 IdP 토큰 재연결의 state 접두어다. 콜백이 로그인 키를 내주지 않고 보관한 토큰만 바꾸는 흐름으로 가른다
const idpReauthState = "gateway-idp-reauth:"

// idpReauth 는 GET /gateway/sso/idp_reauth 다(litellm 에 없음). idp_token 이 sso_reauth_required 를 주면 앱이 이 주소를 브라우저로 연다.
// SSO 로그인을 다시 하되 로그인 키는 새로 내주지 않는다: 앱은 쥐고 있던 로그인 키를 그대로 쓰고 idp_token 만 다시 부른다.
// 키 없이 여는 공개 주소다. 바뀌는 것은 브라우저에서 로그인한 그 사람의 토큰뿐이라 남의 것을 건드릴 수 없다
func (l *Login) idpReauth(w http.ResponseWriter, r *http.Request) {
	l.redirectWithPKCECookies(w, r, idpReauthState+randomURLSafe(16))
}

// idpReauthCallback 은 재연결의 끝이다. 로그인과 달리 저장에 실패하면 실패라고 보여 준다(이 흐름은 저장이 목적이다)
func (l *Login) idpReauthCallback(w http.ResponseWriter, r *http.Request) {
	user, tokens, ok := l.ssoUserFromPKCECookies(w, r)
	if !ok {
		return
	}
	if tokens.RefreshToken == "" {
		l.logger.Warn("IdP 가 refresh_token 을 주지 않아 SSO 로그인 토큰을 저장하지 못했다", "user_id", user.UserID)
		detail(w, http.StatusBadGateway, "The SSO provider did not return a refresh token")
		return
	}
	if err := l.assertions.save(r.Context(), user.UserID, ssoAssertion{IDToken: tokens.IDToken, RefreshToken: tokens.RefreshToken}); err != nil {
		l.logger.Error("SSO 로그인 토큰 저장 실패", "user_id", user.UserID, "err", err)
		detail(w, http.StatusInternalServerError, "Failed to store the SSO sign-in")
		return
	}
	l.record(r, "sso_idp_reauth", user.UserID, nil)
	writePage(w, http.StatusOK, "reauthed", page{Title: "SSO 다시 연결", Account: user.UserID})
}

// idpToken 은 POST /gateway/sso/idp_token 이다(litellm 에 없음). 로그인 키의 본인에게 IdP access token 을 새로 받아 준다.
// 가상 키·마스터 키로는 받지 못한다: 가상 키는 스크립트에 오래 박혀 쓰여, 새면 사내 API 까지 열린다
func (l *Login) idpToken(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFrom(r.Context())
	// 비밀번호 로그인 키에는 주지 않는다. 관리자가 SSO 사용자의 비밀번호를 정해 그 사람의 IdP 토큰을 받는 길을 막는다.
	// type 을 따로 둔다: 가드도 계정 정지·팀 제외·IP 같은 까닭으로 403 을 주는데, 앱은 이 경우에만 "SSO 로 다시 로그인" 을 안내한다(desktop #2943)
	if p.LoginMethod != uiMethodSSO {
		core.ProxyError{Status: http.StatusForbidden, Type: "sso_login_required", Param: "None",
			Message: "The IdP token is only available to an SSO login session. Sign in with SSO from the app."}.Write(w)
		return
	}
	tokens, err := l.assertions.freshAccessToken(r.Context(), l.oidc, p.UserID)
	var rejected *tokenExchangeError
	switch {
	case errors.Is(err, errNoSSOAssertion):
		core.ProxyError{Status: http.StatusNotFound, Type: "sso_reauth_required", Param: "None",
			Message: "No SSO sign-in is stored for this user. Open /gateway/sso/idp_reauth in a browser to sign in with SSO again."}.Write(w)
		return
	case errors.As(err, &rejected):
		l.logger.Info("IdP 가 SSO 로그인 토큰 갱신을 거절했다", "user_id", p.UserID, "err", err)
		core.ProxyError{Status: http.StatusUnauthorized, Type: "sso_reauth_required", Param: "None",
			Message: "The SSO session has expired. Open /gateway/sso/idp_reauth in a browser to sign in with SSO again."}.Write(w)
		return
	case err != nil:
		l.logger.Error("IdP 토큰 갱신 실패", "user_id", p.UserID, "err", err)
		core.ProxyError{Status: http.StatusBadGateway, Type: "sso_unavailable", Param: "None",
			Message: "Could not reach the SSO provider. Try again later."}.Write(w)
		return
	}
	l.record(r, "sso_idp_token", p.UserID, nil)
	core.WriteJSON(w, http.StatusOK, map[string]any{"access_token": tokens.AccessToken, "token_type": "Bearer", "expires_in": tokens.ExpiresIn})
}
