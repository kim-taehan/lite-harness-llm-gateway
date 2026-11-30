package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"llm-gateway/internal/auth"
	"llm-gateway/internal/core"
	"llm-gateway/internal/core/dbtest"
	"llm-gateway/internal/limits"
)

func TestMain(m *testing.M) { os.Exit(dbtest.Main(m)) }

const testMasterKey = "sk-test"

func testEnv(name string) string {
	switch name {
	case "GATEWAY_MASTER_KEY":
		return testMasterKey
	case "GATEWAY_DATABASE_URL":
		return "postgres://unused" // 시험은 dbtest 의 DB 를 직접 넘긴다
	}
	return ""
}

func testHandler(t *testing.T) (http.Handler, *core.Lifecycle) {
	t.Helper()
	h, lifecycle, _ := testGateway(t)
	return h, lifecycle
}

// testGateway 는 시험용 DB 위에 조립한 게이트웨이다. 시험이 DB 를 직접 들여다보려면 pool 을 쓴다
func testGateway(t *testing.T) (http.Handler, *core.Lifecycle, *pgxpool.Pool) {
	t.Helper()
	return testGatewayWith(t, nil, nil)
}

// testGatewayWith 는 설정을 시험이 정하는 testGateway 다. getenv 로 설정을 읽고(nil 이면 testEnv), adjust 로 고친다(nil 이면 그대로).
// 로그인도 그 설정대로 만든다(testEnv 에는 SSO 가 없어 비밀번호 로그인이다)
func testGatewayWith(t *testing.T, getenv func(string) string, adjust func(*Config)) (http.Handler, *core.Lifecycle, *pgxpool.Pool) {
	t.Helper()
	if getenv == nil {
		getenv = testEnv
	}
	cfg, err := LoadConfig(getenv)
	if err != nil {
		t.Fatal(err)
	}
	if adjust != nil {
		adjust(&cfg)
	}
	db, pool := dbtest.Open(t)
	lifecycle := &core.Lifecycle{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	id := newIdentity(db)
	login, err := newLogin(t.Context(), cfg, id, logger)
	if err != nil {
		t.Fatal(err)
	}
	return buildHandler(cfg, parts{lifecycle: lifecycle, db: db, id: id, login: login, usage: startUsage(t, db, logger), logger: logger}), lifecycle, pool
}

// eventually 는 cond 가 참이 될 때까지 20ms 마다 다시 본다(사용량은 응답 뒤 배치로 비동기 기록된다. 시험의 배치 주기는 20ms).
// 3초가 지나도 거짓이면 그냥 돌아온다. 실패 문구는 뒤의 확인이 실제 값으로 낸다
func eventually(cond func() bool) {
	deadline := time.Now().Add(3 * time.Second)
	for !cond() && time.Now().Before(deadline) {
		<-time.After(20 * time.Millisecond)
	}
}

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestLiveness_AnswersLikeLitellmOnBothPaths(t *testing.T) {
	h, _ := testHandler(t)
	for _, path := range []string{"/health/liveliness", "/health/liveness"} {
		rec := get(h, path)
		if rec.Code != http.StatusOK || rec.Body.String() != "\"I'm alive!\"\n" {
			t.Errorf("%s: %d %q", path, rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s: Content-Type = %q", path, ct)
		}
	}
}

func TestLiveness_503WhileShuttingDown(t *testing.T) {
	h, lifecycle := testHandler(t)
	lifecycle.BeginShutdown()

	rec := get(h, "/health/liveness")
	if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != "{\"status\":\"shutting_down\"}\n" {
		t.Errorf("%d %q", rec.Code, rec.Body.String())
	}
}

func TestUndeclaredPath_FastAPIStyle404(t *testing.T) {
	h, _ := testHandler(t)
	rec := get(h, "/nowhere")
	if rec.Code != http.StatusNotFound || rec.Body.String() != "{\"detail\":\"Not Found\"}\n" {
		t.Errorf("%d %q", rec.Code, rec.Body.String())
	}
}

func TestStartupRefusedWithoutMasterKeyOrDatabase(t *testing.T) {
	if _, err := LoadConfig(func(string) string { return "" }); err == nil {
		t.Fatal("마스터 키 없이 설정이 만들어졌다")
	}
	noDB := func(name string) string {
		if name == "GATEWAY_DATABASE_URL" {
			return ""
		}
		return testEnv(name)
	}
	if _, err := LoadConfig(noDB); err != ErrNoDatabaseURL {
		t.Fatalf("DB 주소 없이: %v", err)
	}
}

func TestEveryRouteDeclaresAccess(t *testing.T) {
	db, _ := dbtest.Open(t)
	cfg, _ := LoadConfig(testEnv)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	id := newIdentity(db)
	usage := startUsage(t, db, logger)
	for _, r := range assemble(cfg, parts{lifecycle: &core.Lifecycle{}, db: db, id: id, login: testLogin(t, cfg, id), usage: usage, logger: logger}, usage).routes {
		if r.Handler == nil || r.Method == "" || r.Path == "" {
			t.Errorf("빈 라우트: %+v", r)
		}
		if !r.Access.IsPublic() && !anyRoleAllowed(r.Access) {
			t.Errorf("%s: 누구도 부를 수 없는 라우트다(권한 선언 누락)", r.Pattern())
		}
	}
}

func anyRoleAllowed(a core.Access) bool {
	for _, role := range []core.Role{core.RoleProxyAdmin, core.RoleProxyAdminViewer, core.RoleInternalUser, core.RoleInternalUserViewer, core.RoleTeam} {
		if a.Allows(role) {
			return true
		}
	}
	return false
}

// startUsage 는 시험마다 사용량 기록기를 띄우고 시험이 끝나면 남은 배치를 쓰고 닫는다
func startUsage(t *testing.T, db *core.DB, logger *slog.Logger) *limits.UsageRecorder {
	t.Helper()
	usage := limits.NewUsageRecorder(db, logger, limits.UsageOptions{BatchSize: 100, FlushInterval: 20 * time.Millisecond, QueueCapacity: 100})
	go usage.Run(context.WithoutCancel(t.Context()))
	t.Cleanup(usage.Close)
	return usage
}

// testLogin 은 비밀번호 로그인만 있는 로그인이다(시험에는 Keycloak 이 없다)
func testLogin(t *testing.T, cfg Config, id identity) *auth.Login {
	t.Helper()
	cfg.Login = auth.LoginMethods{Password: true}
	login, err := newLogin(t.Context(), cfg, id, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return login
}
