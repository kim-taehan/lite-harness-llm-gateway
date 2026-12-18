package app

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// 사용자·팀·팀원을 지우면 auth 가 그 키들도 지운다. 키의 한도 행(limit_policy)은 외래 키가 없어(설계 8.1) admin 이 함께 지워야 한다.
// 남으면 같은 해시의 키가 다시 생길 일은 없지만, 행이 쌓이고 사용액 화면에 지운 키가 남는다

func keyLimitRows(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM limit_policy WHERE scope = 'key'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestLimitCleanup_KeyLimitsGoWithDeletedUsersTeamsAndMembers(t *testing.T) {
	h, _, pool := testGateway(t)
	api := apiClient{t: t, h: h}
	api.ok("POST", "/team/new", map[string]any{"team_id": "t1"})
	api.ok("POST", "/team/new", map[string]any{"team_id": "t2"})
	for _, user := range []string{"kim", "lee"} {
		api.ok("POST", "/user/new", map[string]any{"user_id": user})
	}
	api.ok("POST", "/team/member_add", map[string]any{"team_id": "t1", "member": map[string]any{"user_id": "lee", "role": "user"}})
	api.ok("POST", "/key/generate", map[string]any{"user_id": "kim", "max_budget": 1})
	api.ok("POST", "/key/generate", map[string]any{"user_id": "lee", "team_id": "t1", "max_budget": 1})
	api.ok("POST", "/key/generate", map[string]any{"team_id": "t2", "max_budget": 1})
	if n := keyLimitRows(t, pool); n != 3 {
		t.Fatalf("키 한도 행 = %d, want 3", n)
	}

	api.ok("POST", "/user/delete", map[string]any{"user_ids": []string{"kim"}})
	if n := keyLimitRows(t, pool); n != 2 {
		t.Errorf("사용자를 지운 뒤 키 한도 행 = %d, want 2", n)
	}
	api.ok("POST", "/team/member_delete", map[string]any{"team_id": "t1", "user_id": "lee"})
	if n := keyLimitRows(t, pool); n != 1 {
		t.Errorf("팀원을 뺀 뒤 키 한도 행 = %d, want 1", n)
	}
	api.ok("POST", "/team/delete", map[string]any{"team_ids": []string{"t2"}})
	if n := keyLimitRows(t, pool); n != 0 {
		t.Errorf("팀을 지운 뒤 키 한도 행 = %d, want 0", n)
	}
}
