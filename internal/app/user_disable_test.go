package app

import "testing"

// SEC-05: 정지한 계정은 가상 키·JWT 어느 길로 와도 막히고, 지운 사용자는 아직 유효한 토큰으로 다시 만들어지지 않는다

func TestUserDisable_BlocksVirtualKeyAndJWTUntilReEnabled(t *testing.T) {
	keycloak := newFakeKeycloak(t)
	h, _ := jwtGateway(t, keycloak)
	api := apiClient{t: t, h: h}

	created := api.ok("POST", "/user/new", map[string]any{"user_id": "kim@corp.test", "user_email": "kim@corp.test", "user_role": "internal_user"})
	key, _ := created["key"].(string)
	if key == "" {
		t.Fatalf("함께 만든 키가 없다: %v", created)
	}
	token := keycloak.token(t, nil) // 같은 사용자(kim@corp.test)의 유효한 토큰
	for name, bearer := range map[string]string{"가상 키": key, "JWT": token} {
		if status, body := call(h, "GET", "/v1/models", bearer, nil); status != 200 {
			t.Fatalf("정지 전 %s = %d %v", name, status, body)
		}
	}

	updated := api.ok("POST", "/user/update", map[string]any{"user_id": "kim@corp.test", "disabled": true})
	if data, _ := updated["data"].(map[string]any); data["disabled_at"] == nil {
		t.Errorf("정지 시각이 응답에 없다: %v", updated)
	}
	for name, bearer := range map[string]string{"가상 키": key, "JWT": token} {
		if status, body := call(h, "GET", "/v1/models", bearer, nil); status != 403 {
			t.Errorf("정지한 사용자의 %s = %d %v, 403 이어야 한다", name, status, body)
		}
	}

	api.ok("POST", "/user/update", map[string]any{"user_id": "kim@corp.test", "disabled": false})
	for name, bearer := range map[string]string{"가상 키": key, "JWT": token} {
		if status, body := call(h, "GET", "/v1/models", bearer, nil); status != 200 {
			t.Errorf("정지를 푼 뒤 %s = %d %v", name, status, body)
		}
	}
}

func TestUserDelete_ValidTokenDoesNotRecreateTheUser(t *testing.T) {
	keycloak := newFakeKeycloak(t)
	h, pool := jwtGateway(t, keycloak)
	api := apiClient{t: t, h: h}

	token := keycloak.token(t, nil)
	if status, body := call(h, "GET", "/v1/models", token, nil); status != 200 {
		t.Fatalf("처음 토큰 = %d %v", status, body) // 토큰으로 사용자가 만들어진다
	}
	api.ok("POST", "/user/delete", map[string]any{"user_ids": []string{"kim@corp.test"}})

	if status, body := call(h, "GET", "/v1/models", token, nil); status != 403 {
		t.Errorf("지운 사용자의 토큰 = %d %v, 403 이어야 한다", status, body)
	}
	// 다른 이메일로 와도 같은 SSO 주체면 막는다
	renamed := keycloak.token(t, map[string]any{"email": "kim.new@corp.test"})
	if status, _ := call(h, "GET", "/v1/models", renamed, nil); status != 403 {
		t.Errorf("지운 SSO 주체가 다른 이메일로 계정을 만들었다: %d", status)
	}
	var count int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM app_user WHERE user_id IN ('kim@corp.test', 'kim.new@corp.test')").Scan(&count); err != nil || count != 0 {
		t.Errorf("지운 사용자가 다시 생겼다: %d (%v)", count, err)
	}

	// 관리자가 다시 만들면 들어올 수 있다
	api.ok("POST", "/user/new", map[string]any{"user_id": "kim@corp.test", "user_email": "kim@corp.test", "auto_create_key": false})
	if status, body := call(h, "GET", "/v1/models", token, nil); status != 200 {
		t.Errorf("관리자가 다시 만든 뒤 토큰 = %d %v", status, body)
	}
}
