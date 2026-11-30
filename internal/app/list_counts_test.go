package app

import "testing"

// /user/new 는 litellm 처럼 auto_create_key 가 빠지면(기본 true) 그 사용자의 키를 함께 만든다.
// 키는 사용자의 모델·팀·속도 한도를 그대로 받고 예산만 key_max_budget 이다. false 면(대시보드) 만들지 않는다
func TestUserNew_AutoCreatesKeyLikeLitellm(t *testing.T) {
	h, _, pool := testGateway(t)
	api := apiClient{t: t, h: h}
	api.ok("POST", "/team/new", map[string]any{"team_id": "t1"})
	created := api.ok("POST", "/user/new", map[string]any{"user_id": "kim", "team_id": "t1", "models": []string{"m1"}, "rpm_limit": 7,
		"max_budget": 100, "key_max_budget": 5, "key_alias": "kim-key", "duration": "30d"})
	plain, _ := created["key"].(string)
	if len(plain) < 10 || plain[:3] != "sk-" || created["key_name"] != "sk-..."+plain[len(plain)-4:] || created["expires"] == nil {
		t.Fatalf("함께 만든 키 = %v", created)
	}
	keys := api.ok("GET", "/key/list?return_full_object=true&user_id=kim", nil)["keys"].([]any)
	if len(keys) != 1 {
		t.Fatalf("키 목록 = %v", keys)
	}
	key := keys[0].(map[string]any)
	if key["key_alias"] != "kim-key" || key["team_id"] != "t1" || key["rpm_limit"] != 7.0 || key["max_budget"] != 5.0 ||
		len(key["models"].([]any)) != 1 {
		t.Errorf("키 내용 = %v", key)
	}
	if rec := (browser{t: t, h: h}).do("GET", "/key/info?key="+plain, nil, map[string]string{"Authorization": "Bearer " + plain}); rec.Code != 200 {
		t.Errorf("함께 만든 키로 인증되지 않는다: %d %s", rec.Code, rec.Body)
	}

	if none := api.ok("POST", "/user/new", map[string]any{"user_id": "lee", "auto_create_key": false}); none["key"] != "" || none["key_name"] != nil {
		t.Errorf("auto_create_key=false = %v", none)
	}
	// 키를 못 만들면(별칭이 이미 있음) 사용자도 만들지 않는다
	if status, _ := api.do("POST", "/user/new", map[string]any{"user_id": "park", "key_alias": "kim-key"}); status != 400 {
		t.Errorf("별칭 충돌 = %d", status)
	}
	var parks int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM app_user WHERE user_id = 'park'").Scan(&parks); err != nil || parks != 0 {
		t.Errorf("키를 못 만들었는데 사용자가 남았다: %d %v", parks, err)
	}
}

// 키 목록의 spend·max_budget 정렬: 사용액이 없으면 0, 예산이 없으면 가장 큰 값(PostgreSQL 의 NULL 과 같다)
func TestKeyList_SortsBySpendAndMaxBudget(t *testing.T) {
	h, _, pool := testGateway(t)
	api := apiClient{t: t, h: h}
	token := map[string]string{}
	for alias, budget := range map[string]any{"k1": 10, "k2": nil, "k3": 5} {
		body := map[string]any{"key_alias": alias}
		if budget != nil {
			body["max_budget"] = budget
		}
		token[alias] = api.ok("POST", "/key/generate", body)["token"].(string)
	}
	if _, err := pool.Exec(t.Context(), `INSERT INTO limit_policy (scope, target_id, spend) VALUES ('key', $1, 3), ('key', $2, 7)
		ON CONFLICT (scope, target_id) DO UPDATE SET spend = EXCLUDED.spend`, token["k1"], token["k2"]); err != nil {
		t.Fatal(err)
	}
	order := func(query string) string {
		var aliases string
		for _, k := range api.ok("GET", "/key/list?return_full_object=true&"+query, nil)["keys"].([]any) {
			if alias, _ := k.(map[string]any)["key_alias"].(string); alias != "" {
				aliases += alias + " "
			}
		}
		return aliases
	}
	for query, want := range map[string]string{
		"sort_by=spend&sort_order=desc":      "k2 k1 k3 ",
		"sort_by=spend&sort_order=asc":       "k3 k1 k2 ",
		"sort_by=max_budget&sort_order=asc":  "k3 k1 k2 ",
		"sort_by=max_budget&sort_order=desc": "k2 k1 k3 ",
	} {
		if got := order(query); got != want {
			t.Errorf("%s = %q, 기대 %q", query, got, want)
		}
	}
}

// 사용자·팀 목록의 키 수와 사용자 목록의 사용액 정렬(이전 단계의 고정값 0 이 남아 있던 곳)

func TestLists_ShowKeyCountsAndSortUsersBySpend(t *testing.T) {
	h, _, pool := testGateway(t)
	api := apiClient{t: t, h: h}
	api.ok("POST", "/team/new", map[string]any{"team_id": "t1"})
	for _, u := range []string{"a", "b", "c"} {
		api.ok("POST", "/user/new", map[string]any{"user_id": u, "auto_create_key": false}) // 대시보드처럼 키 없이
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
