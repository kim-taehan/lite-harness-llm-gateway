package app

import (
	"net/url"
	"testing"
)

// 회사 IdP 는 이메일을 주지 않아 SSO 로그인이 사번 계정을 따로 만든다. 관리자가 그 계정을 기존 계정에 합치면 다음 로그인부터 기존 계정으로 들어온다

// ssoLoginUserID 는 웹 SSO 로그인을 끝까지 하고 들어온 계정의 user_id 다
func ssoLoginUserID(t *testing.T, b browser) string {
	t.Helper()
	start := b.do("GET", "/sso/key/generate?return_to="+url.QueryEscape("http://gw.test/ui/login/"), nil, nil)
	state := authorizeState(t, start)
	back := b.do("GET", "/sso/callback?code=abc&state="+url.QueryEscape(state), nil, map[string]string{"Cookie": cookieHeader(start)})
	if back.Code != 303 {
		t.Fatalf("SSO 콜백 = %d %s", back.Code, back.Body.String())
	}
	for _, c := range back.Result().Cookies() {
		if c.Name == "token" {
			id, _ := uiClaims(t, c.Value)["user_id"].(string)
			return id
		}
	}
	t.Fatal("token 쿠키가 없다")
	return ""
}

func TestMergeSSO_NextLoginLandsInTargetAccountAndSourceIsGone(t *testing.T) {
	idp := newFakeIdP(t)
	idp.setClaims(map[string]any{"sub": "sub-08368", "preferred_username": "08368", "name": "김"})
	b, api := ssoApp(t, idp)

	if id := ssoLoginUserID(t, b); id != "08368" {
		t.Fatalf("이메일 없는 첫 SSO 로그인은 사번 계정을 만든다: %q", id)
	}
	sourceKey := api.ok("POST", "/key/generate", map[string]any{"user_id": "08368"})["key"].(string)
	api.ok("POST", "/team/new", map[string]any{"team_id": "research"})
	api.ok("POST", "/user/new", map[string]any{"user_id": "u-kim", "user_email": "kim@corp.local", "team_id": "research", "auto_create_key": false})

	merged := api.ok("POST", "/gateway/user/merge_sso", map[string]any{"target_user_id": "u-kim", "source_user_id": "08368"})
	if merged["user_id"] != "u-kim" || merged["deleted_user_id"] != "08368" {
		t.Errorf("합치기 응답 = %v", merged)
	}

	if status, _ := api.do("GET", "/v2/user/info?user_id=08368", nil); status != 404 {
		t.Errorf("합친 사번 계정이 남았다: %d", status)
	}
	if status, _ := call(b.h, "GET", "/v1/models", sourceKey, nil); status != 401 {
		t.Errorf("지운 계정의 키 = %d, 401 이어야 한다", status)
	}
	if id := ssoLoginUserID(t, b); id != "u-kim" {
		t.Fatalf("합친 뒤 SSO 로그인 = %q, u-kim 으로 들어와야 한다", id)
	}
	user := api.ok("GET", "/v2/user/info?user_id=u-kim", nil)
	if user["sso_user_id"] != "sub-08368" {
		t.Errorf("SSO 주체가 옮겨지지 않았다: %v", user["sso_user_id"])
	}
	if teams, _ := user["teams"].([]any); len(teams) != 1 || teams[0] != "research" {
		t.Errorf("기존 계정의 팀이 그대로여야 한다: %v", user["teams"])
	}
}

func TestMergeSSO_RejectsBadPairs(t *testing.T) {
	idp := newFakeIdP(t)
	idp.setClaims(map[string]any{"sub": "sub-08368", "preferred_username": "08368"})
	b, api := ssoApp(t, idp)
	ssoLoginUserID(t, b)
	idp.setClaims(map[string]any{"sub": "sub-09000", "preferred_username": "09000"})
	ssoLoginUserID(t, b)
	api.ok("POST", "/user/new", map[string]any{"user_id": "u-plain", "auto_create_key": false})

	cases := []struct {
		name           string
		target, source string
		status         int
	}{
		{"받는 계정이 다른 SSO 주체에 묶임", "09000", "08368", 409},
		{"SSO 가 아닌 계정을 줌", "08368", "u-plain", 400},
		{"같은 계정", "08368", "08368", 400},
		{"없는 계정", "nobody", "08368", 404},
		{"빈 값", "", "08368", 422},
	}
	for _, c := range cases {
		if status, body := api.do("POST", "/gateway/user/merge_sso", map[string]any{"target_user_id": c.target, "source_user_id": c.source}); status != c.status {
			t.Errorf("%s = %d %v, %d 이어야 한다", c.name, status, body, c.status)
		}
	}
	// 거절한 요청은 아무것도 바꾸지 않는다
	if status, _ := api.do("GET", "/v2/user/info?user_id=08368", nil); status != 200 {
		t.Errorf("거절된 합치기가 계정을 지웠다: %d", status)
	}
}
