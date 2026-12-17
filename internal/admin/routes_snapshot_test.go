package admin

import (
	"os"
	"slices"
	"strings"
	"testing"

	"llm-gateway/internal/core"
)

// 관리 API 라우트(메서드·경로·권한) 목록을 testdata/routes.txt 와 견준다. 핸들러 구조를 바꾸는 동안 라우트가 빠지거나
// 권한이 바뀌면 여기서 잡는다. 엔드포인트를 일부러 더하거나 바꿨으면 UPDATE_ROUTES=1 go test ./internal/admin -run TestRoutes_MatchSnapshot 로 다시 만든다
func TestRoutes_MatchSnapshot(t *testing.T) {
	const path = "testdata/routes.txt"
	var lines []string
	for _, r := range NewHandlers(Deps{}).Routes() {
		lines = append(lines, r.Method+" "+r.Path+" "+accessLabel(r.Access))
	}
	slices.Sort(lines) // ServeMux 는 등록 순서와 상관없이 고르므로 순서는 보지 않는다
	got := strings.Join(lines, "\n") + "\n"
	if os.Getenv("UPDATE_ROUTES") == "1" {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("관리 API 라우트가 %s 와 다르다\n빠진 줄: %v\n늘어난 줄: %v", path, missingLines(string(want), got), missingLines(got, string(want)))
	}
}

// accessLabel 은 권한을 글로 적는다. Access 의 필드는 core 밖에서 볼 수 없어 역할마다 들여보내는지로 적는다
func accessLabel(a core.Access) string {
	if a.IsPublic() {
		return "public"
	}
	if a.Allows("") {
		return "authenticated"
	}
	var roles []string
	for _, role := range []core.Role{core.RoleProxyAdmin, core.RoleProxyAdminViewer, core.RoleInternalUser, core.RoleInternalUserViewer, core.RoleTeam} {
		if a.Allows(role) {
			roles = append(roles, string(role))
		}
	}
	return strings.Join(roles, ",")
}

// missingLines 는 from 에는 있고 in 에는 없는 줄이다
func missingLines(from, in string) []string {
	have := map[string]bool{}
	for _, line := range strings.Split(in, "\n") {
		have[line] = true
	}
	var missing []string
	for _, line := range strings.Split(from, "\n") {
		if line != "" && !have[line] {
			missing = append(missing, line)
		}
	}
	return missing
}
