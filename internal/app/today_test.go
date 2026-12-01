package app

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// GET /gateway/today: 관리 화면의 쿼터 미터 자료. 관리자는 전체, 일반 사용자는 자기 것과 소속 팀의 합계만 본다

func TestToday_AdminSeesEveryoneUserSeesOnlySelfAndTeamTotals(t *testing.T) {
	upstream, _ := fakeOllama(t)
	h, _, _ := testGateway(t)
	api := apiClient{t: t, h: h}
	b := browser{t: t, h: h}

	api.ok("POST", "/model/new", map[string]any{"model_name": "m1", "litellm_params": map[string]any{"model": "ollama/x", "api_base": upstream.URL}})
	api.ok("POST", "/user/new", map[string]any{"user_id": "kim", "user_email": "kim@corp.local", "user_role": "internal_user", "tpd_limit": 1000})
	api.ok("POST", "/user/new", map[string]any{"user_id": "lee", "user_role": "internal_user"})
	api.ok("POST", "/team/new", map[string]any{"team_id": "t1", "team_alias": "팀1", "tpd_limit": 5000})
	api.ok("POST", "/team/new", map[string]any{"team_id": "idle", "team_alias": "쉬는 팀"})
	for _, user := range []string{"kim", "lee"} {
		api.ok("POST", "/team/member_add", map[string]any{"team_id": "t1", "member": map[string]any{"user_id": user, "role": "user"}})
	}
	kimKey := api.ok("POST", "/key/generate", map[string]any{"user_id": "kim", "team_id": "t1", "key_alias": "kim-work"})
	leeKey := api.ok("POST", "/key/generate", map[string]any{"user_id": "lee", "team_id": "t1"})
	chat := func(key string) {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m1","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	chat(kimKey["key"].(string))
	chat(kimKey["key"].(string))
	chat(leeKey["key"].(string))

	master := map[string]string{"Authorization": "Bearer " + testMasterKey}
	var all map[string]any
	eventually(func() bool { // 사용량은 배치로 들어온다
		all = jsonOf(t, b.do("GET", "/gateway/today", nil, master))
		return all["totals"].(map[string]any)["requests"] == 3.0
	})
	users := byField(all["users"], "user_id")
	teams := byField(all["teams"], "team_id")
	keys := byField(all["keys"], "token")
	if users["kim"]["requests"] != 2.0 || users["kim"]["user_email"] != "kim@corp.local" || users["kim"]["tpd_limit"] != 1000.0 || users["lee"]["tpd_limit"] != nil {
		t.Errorf("사람별 = %v", all["users"])
	}
	// 요청이 없는 팀도 한도 미터가 보이게 나온다
	if teams["t1"]["requests"] != 3.0 || teams["t1"]["tpd_limit"] != 5000.0 || teams["idle"] == nil || teams["idle"]["tokens"] != 0.0 {
		t.Errorf("팀별 = %v", all["teams"])
	}
	if keys[kimKey["token"].(string)]["key_alias"] != "kim-work" || len(all["series"].([]any)) != 24 || all["unit"] != "hour" || all["resets_at"] == nil {
		t.Errorf("키별·시간대·리셋 = %v", all)
	}
	// 최근 7일: 날짜 칸 7개, 오늘 요청이 마지막 칸에 들어간다
	week := jsonOf(t, b.do("GET", "/gateway/today?days=7", nil, master))
	series := week["series"].([]any)
	if week["unit"] != "day" || len(series) != 7 || series[6].(map[string]any)["requests"] != 3.0 || week["totals"].(map[string]any)["requests"] != 3.0 {
		t.Errorf("최근 7일 = unit %v, series %v", week["unit"], series)
	}
	if models := byField(all["models"], "model"); models["m1"]["requests"] != 3.0 {
		t.Errorf("모델별 = %v", all["models"])
	}

	// 일반 사용자: 합계·사람·키는 자기 것만, 팀은 소속 팀의 전체 합계
	mine := jsonOf(t, b.do("GET", "/gateway/today", nil, map[string]string{"Authorization": "Bearer " + kimKey["key"].(string)}))
	myUsers, myTeams := byField(mine["users"], "user_id"), byField(mine["teams"], "team_id")
	if mine["totals"].(map[string]any)["requests"] != 2.0 || len(myUsers) != 1 || myUsers["kim"] == nil || len(byField(mine["keys"], "token")) != 1 {
		t.Errorf("내 것만 보여야 한다: %v", mine)
	}
	if len(myTeams) != 1 || myTeams["t1"]["requests"] != 3.0 {
		t.Errorf("소속 팀 합계만 보여야 한다: %v", mine["teams"])
	}
}

// byField 는 객체 배열을 field 값으로 찾게 바꾼다
func byField(list any, field string) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, item := range list.([]any) {
		obj := item.(map[string]any)
		if id, ok := obj[field].(string); ok {
			out[id] = obj
		}
	}
	return out
}
