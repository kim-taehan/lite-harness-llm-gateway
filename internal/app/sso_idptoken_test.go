package app

import (
	"bytes"
	"context"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"llm-gateway/internal/auth"
)

// SSO 로그인 토큰 보관(litellm SSOIdentityAssertion)과 앱이 IdP access token 을 받아 가는 POST /gateway/sso/idp_token

// webSSOLoginKey 는 대시보드 SSO 로그인을 끝내고 로그인 키를 돌려준다
func webSSOLoginKey(t *testing.T, b browser) string {
	t.Helper()
	start := b.do("GET", "/sso/key/generate?return_to="+url.QueryEscape("http://gw.test/ui/login/"), nil, nil)
	state := authorizeState(t, start)
	back := b.do("GET", "/sso/callback?code=abc&state="+url.QueryEscape(state), nil, map[string]string{"Cookie": cookieHeader(start)})
	for _, c := range back.Result().Cookies() {
		if c.Name == "token" {
			return uiClaims(t, c.Value)["key"].(string)
		}
	}
	t.Fatalf("SSO 로그인 실패: %d %s", back.Code, back.Body.String())
	return ""
}

// authorizeScope 는 IdP 로 보내는 리다이렉트의 scope 다
func authorizeScope(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	target, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	return target.Query().Get("scope")
}

func TestSSOIdPToken_AppGetsFreshIdPTokenAndStoredValueIsSealed(t *testing.T) {
	idp := newFakeIdP(t)
	h, _, pool := testGatewayWith(t, nil, func(cfg *Config) {
		cfg.Login = auth.LoginMethods{SSO: true, Password: true}
		cfg.SSO = auth.OIDCConfig{Issuer: idp.URL, ClientID: "gateway", PublicURL: "http://gw.test"}
		cfg.KeepIDPToken = true
	})
	b, api := browser{t: t, h: h}, apiClient{t: t, h: h}
	// 보관할 때는 offline_access 를 청한다. 보통 refresh_token 은 IdP 로그인 세션과 함께 끝나 로그인 키(7일)보다 먼저 죽는다
	if scope := authorizeScope(t, b.do("GET", "/sso/key/generate", nil, nil)); scope != "openid email profile offline_access" {
		t.Errorf("scope = %q", scope)
	}
	session := map[string]string{"Authorization": "Bearer " + webSSOLoginKey(t, b)}
	ctx := context.Background()

	// 로그인 때 받은 refresh_token(rt-1)은 봉해 둔다. DB 에 평문으로 남지 않는다
	var sealed []byte
	if err := pool.QueryRow(ctx, "SELECT assertion_sealed FROM sso_identity_assertion WHERE user_id = 'kim@corp.local'").Scan(&sealed); err != nil {
		t.Fatalf("저장된 행이 없다: %v", err)
	}
	if bytes.Contains(sealed, []byte("rt-1")) || bytes.Contains(sealed, []byte("idt-1")) {
		t.Error("IdP 토큰이 평문으로 저장됐다")
	}

	first := jsonOf(t, b.do("POST", "/gateway/sso/idp_token", nil, session))
	if first["access_token"] != "at-2" || first["token_type"] != "Bearer" || first["expires_in"] != float64(300) {
		t.Fatalf("첫 요청 = %v", first)
	}
	// IdP 가 새로 준 refresh_token(rt-2)으로 바꿔 두었으니 다음 요청도 된다
	if second := jsonOf(t, b.do("POST", "/gateway/sso/idp_token", nil, session)); second["access_token"] != "at-3" {
		t.Fatalf("둘째 요청 = %v", second)
	}

	// 같은 사람의 가상 키로는 받지 못한다
	virtual := api.ok("POST", "/key/generate", map[string]any{"user_id": "kim@corp.local"})["key"].(string)
	if rec := b.do("POST", "/gateway/sso/idp_token", nil, map[string]string{"Authorization": "Bearer " + virtual}); rec.Code != 403 || jsonOf(t, rec)["error"].(map[string]any)["type"] != "sso_login_required" {
		t.Errorf("가상 키: %d %s", rec.Code, rec.Body.String())
	}

	// IdP 가 세션을 끊으면 다시 SSO 로그인하라고 답한다
	idp.mu.Lock()
	idp.refreshToken = ""
	idp.mu.Unlock()
	if rec := b.do("POST", "/gateway/sso/idp_token", nil, session); rec.Code != 401 || jsonOf(t, rec)["error"].(map[string]any)["type"] != "sso_reauth_required" {
		t.Errorf("끊긴 세션: %d %s", rec.Code, rec.Body.String())
	}

	// 앱이 브라우저로 재연결 주소를 열어 다시 SSO 로그인하면, 로그인 키는 그대로 두고 보관한 토큰만 바뀐다
	start := b.do("GET", "/gateway/sso/idp_reauth", nil, nil)
	state := authorizeState(t, start)
	back := b.do("GET", "/sso/callback?code=abc&state="+url.QueryEscape(state), nil, map[string]string{"Cookie": cookieHeader(start)})
	if back.Code != 200 || !strings.Contains(back.Body.String(), "kim@corp.local") {
		t.Fatalf("재연결: %d %s", back.Code, back.Body.String())
	}
	for _, c := range back.Result().Cookies() {
		if c.Name == "token" {
			t.Error("재연결이 대시보드 세션을 새로 열었다")
		}
	}
	if again := jsonOf(t, b.do("POST", "/gateway/sso/idp_token", nil, session)); again["access_token"] == nil {
		t.Fatalf("재연결 뒤 같은 로그인 키로 = %v", again)
	}
	// 브라우저에 묶인 state 쿠키 없이는 재연결 콜백을 받지 않는다
	if rec := b.do("GET", "/sso/callback?code=abc&state="+url.QueryEscape(state), nil, nil); rec.Code != 400 {
		t.Errorf("쿠키 없는 재연결 콜백: %d", rec.Code)
	}

	// 보관한 것이 없으면(켜기 전에 로그인 등) 역시 다시 로그인하라고 답한다
	if _, err := pool.Exec(ctx, "DELETE FROM sso_identity_assertion"); err != nil {
		t.Fatal(err)
	}
	if rec := b.do("POST", "/gateway/sso/idp_token", nil, session); rec.Code != 404 || jsonOf(t, rec)["error"].(map[string]any)["type"] != "sso_reauth_required" {
		t.Errorf("보관 없음: %d %s", rec.Code, rec.Body.String())
	}

	// 사용자를 지우면 보관한 토큰도 지워진다
	webSSOLoginKey(t, b)
	api.ok("POST", "/user/delete", map[string]any{"user_ids": []string{"kim@corp.local"}})
	var left int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM sso_identity_assertion").Scan(&left); err != nil || left != 0 {
		t.Errorf("지운 사용자의 토큰 = %d (%v)", left, err)
	}
}

func TestSSOIdPToken_OffByDefaultAndNothingStored(t *testing.T) {
	idp := newFakeIdP(t)
	h, _, pool := testGatewayWith(t, nil, func(cfg *Config) {
		cfg.Login = auth.LoginMethods{SSO: true, Password: true}
		cfg.SSO = auth.OIDCConfig{Issuer: idp.URL, ClientID: "gateway", PublicURL: "http://gw.test"}
	})
	b := browser{t: t, h: h}
	session := map[string]string{"Authorization": "Bearer " + webSSOLoginKey(t, b)}
	if rec := b.do("POST", "/gateway/sso/idp_token", nil, session); rec.Code != 404 {
		t.Errorf("꺼져 있으면 경로가 없다: %d", rec.Code)
	}
	if rec := b.do("GET", "/gateway/sso/idp_reauth", nil, nil); rec.Code != 404 {
		t.Errorf("꺼져 있으면 재연결 경로도 없다: %d", rec.Code)
	}
	if scope := authorizeScope(t, b.do("GET", "/sso/key/generate", nil, nil)); scope != "openid email profile" {
		t.Errorf("꺼져 있으면 offline_access 를 청하지 않는다: %q", scope)
	}
	var stored int
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM sso_identity_assertion").Scan(&stored); err != nil || stored != 0 {
		t.Errorf("꺼져 있는데 저장했다: %d (%v)", stored, err)
	}
}

func TestSSOIdPToken_RefusedToPasswordLoginKeyOfSSOUser(t *testing.T) {
	idp := newFakeIdP(t)
	h, _, _ := testGatewayWith(t, nil, func(cfg *Config) {
		cfg.Login = auth.LoginMethods{SSO: true, Password: true}
		cfg.SSO = auth.OIDCConfig{Issuer: idp.URL, ClientID: "gateway", PublicURL: "http://gw.test"}
		cfg.KeepIDPToken = true
	})
	b, api := browser{t: t, h: h}, apiClient{t: t, h: h}
	webSSOLoginKey(t, b) // SSO 로그인으로 IdP 토큰이 보관돼 있다

	// 관리자가 SSO 사용자의 비밀번호를 정해 데스크탑으로 들어와도 그 사람의 IdP 토큰은 받지 못한다
	api.ok("POST", "/user/update", map[string]any{"user_id": "kim@corp.local", "password": "Admin-set-2026"})
	changeOwnPassword(t, b, "kim@corp.local", "Admin-set-2026", "Kim-own-pass-1")
	desktop := map[string]string{"Authorization": "Bearer " + cliPasswordLoginKey(t, b, "kim@corp.local", "Kim-own-pass-1")}
	if rec := b.do("POST", "/gateway/sso/idp_token", nil, desktop); rec.Code != 403 || jsonOf(t, rec)["error"].(map[string]any)["type"] != "sso_login_required" {
		t.Errorf("비밀번호 로그인 데스크탑 키: %d %s", rec.Code, rec.Body.String())
	}
}
