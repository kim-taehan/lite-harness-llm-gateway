package app

import "testing"

// 사용자·팀 목록의 키 수와 사용자 목록의 사용액 정렬(이전 단계의 고정값 0 이 남아 있던 곳)

func TestLists_ShowKeyCountsAndSortUsersBySpend(t *testing.T) {
	h, _, pool := testGateway(t)
	api := apiClient{t: t, h: h}
	api.ok("POST", "/team/new", map[string]any{"team_id": "t1"})
	for _, u := range []string{"a", "b", "c"} {
		api.ok("POST", "/user/new", map[string]any{"user_id": u})
	}
	api.ok("POST", "/key/generate", map[string]any{"user_id": "b", "team_id": "t1"})
	api.ok("POST", "/key/generate", map[string]any{"user_id": "b"})

	counts := map[string]any{}
	for _, u := range api.ok("GET", "/user/list", nil)["users"].([]any) {
		row := u.(map[string]any)
		counts[row["user_id"].(string)] = row["key_count"]
	}
	if counts["b"] != 2.0 || counts["a"] != 0.0 {
		t.Errorf("사용자 키 수 = %v", counts)
	}
	if keys := api.ok("GET", "/user/info?user_id=b", nil)["keys"].([]any); len(keys) != 2 || keys[0].(map[string]any)["user_id"] != "b" {
		t.Errorf("/user/info 의 키 = %v", keys)
	}
	teams := api.ok("GET", "/v2/team/list", nil)["teams"].([]any)
	if len(teams) != 1 || teams[0].(map[string]any)["keys_count"] != 1.0 {
		t.Errorf("팀 키 수 = %v", teams)
	}

	if _, err := pool.Exec(t.Context(), `INSERT INTO limit_policy (scope, target_id, spend) VALUES ('user', 'b', 5), ('user', 'c', 1)
		ON CONFLICT (scope, target_id) DO UPDATE SET spend = EXCLUDED.spend`); err != nil {
		t.Fatal(err)
	}
	order := func(dir string) []string {
		var ids []string
		for _, u := range api.ok("GET", "/user/list?sort_by=spend&sort_order="+dir, nil)["users"].([]any) {
			ids = append(ids, u.(map[string]any)["user_id"].(string))
		}
		return ids
	}
	// 기본 관리자 계정(default_user_id)도 사용액 0 으로 목록에 있다
	if got := order("desc"); len(got) < 3 || got[0] != "b" || got[1] != "c" {
		t.Errorf("사용액 큰 순 = %v", got)
	}
	if got := order("asc"); len(got) < 3 || got[len(got)-1] != "b" || got[len(got)-2] != "c" {
		t.Errorf("사용액 작은 순 = %v", got)
	}
}
