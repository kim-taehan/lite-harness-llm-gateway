package app

import (
	"io"
	"strings"
	"testing"
	"time"
)

// GET /gateway/spend/monthly: 관리 화면 "활동 → 비용"의 월 청구 보고서. 한국 시간 달로 자르고 팀 → 사람 → 모델로 묶는다

func TestSpendReport_MonthlyBillingByTeamUserModelInKoreanTime(t *testing.T) {
	h, _, pool := testGateway(t)
	api := apiClient{t: t, h: h}
	b := browser{t: t, h: h}
	api.ok("POST", "/user/new", map[string]any{"user_id": "kim", "user_email": "kim@corp.local", "user_role": "internal_user"})
	api.ok("POST", "/user/new", map[string]any{"user_id": "boss", "user_role": "proxy_admin_viewer"})
	api.ok("POST", "/team/new", map[string]any{"team_id": "dev", "team_alias": "개발팀"})
	api.ok("POST", "/team/new", map[string]any{"team_id": "ops", "team_alias": "운영팀"})

	// 12월(한국 시간)은 11-30 15:00Z 부터다. 그 1분 앞은 11월로 간다
	logs := []struct {
		at           string
		team, user   any
		model        string
		cost         float64
		prompt, done int
		status       string
	}{
		{"2026-11-30T14:59:00Z", "dev", "kim", "gpt-4o", 100, 1, 1, "success"}, // 11월
		{"2026-11-30T15:00:00Z", "dev", "kim", "gpt-4o", 3, 10, 5, "success"},
		{"2026-12-10T00:00:00Z", "dev", "kim", "gpt-4o", 2, 10, 5, "error"}, // 실패해도 남은 비용은 청구한다
		{"2026-12-11T00:00:00Z", "dev", "kim", "mini", 1, 4, 2, "success"},
		{"2026-12-12T00:00:00Z", "dev", "lee", "gpt-4o", 0.5, 1, 1, "success"},
		{"2026-12-13T00:00:00Z", "ops", "kim", "gpt-4o", 10, 1, 1, "success"}, // 팀을 옮겨 쓴 요청은 그 팀으로
		{"2026-12-14T00:00:00Z", nil, "kim", "gpt-4o", 0.25, 1, 1, "success"}, // 팀 없음
		{"2026-12-31T14:59:59Z", "dev", "kim", "gpt-4o", 1, 1, 1, "success"},
		{"2026-12-31T15:00:00Z", "dev", "kim", "gpt-4o", 1000, 1, 1, "success"}, // 1월
	}
	for i, l := range logs {
		if _, err := pool.Exec(t.Context(), `INSERT INTO request_log (request_id, created_at, team_id, user_id, model, cost, prompt_tokens, completion_tokens,
			usage_source, status, http_status, latency_ms) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'provider', $9, 200, 1)`,
			"r"+string(rune('a'+i)), l.at, l.team, l.user, l.model, l.cost, l.prompt, l.done, l.status); err != nil {
			t.Fatal(err)
		}
	}

	master := map[string]string{"Authorization": "Bearer " + testMasterKey}
	report := jsonOf(t, b.do("GET", "/gateway/spend/monthly?month=2026-12", nil, master))
	total := report["total"].(map[string]any)
	if report["month"] != "2026-12" || total["spend"] != 17.75 || total["requests"] != 7.0 || report["previous_total_spend"] != 100.0 ||
		report["start"] != "2026-11-30T15:00:00Z" || report["end"] != "2026-12-31T15:00:00Z" {
		t.Errorf("합계·기간 = %v", report)
	}
	teams := report["teams"].([]any)
	dev := teams[1].(map[string]any)
	if len(teams) != 3 || teams[0].(map[string]any)["team_id"] != "ops" || dev["team_alias"] != "개발팀" || dev["spend"] != 7.5 || teams[2].(map[string]any)["team_id"] != nil {
		t.Fatalf("팀은 금액 큰 순, 팀 없음은 null: %v", teams)
	}
	users := dev["users"].([]any)
	kim := users[0].(map[string]any)
	models := kim["models"].([]any)
	if kim["user_email"] != "kim@corp.local" || kim["spend"] != 7.0 || users[1].(map[string]any)["user_id"] != "lee" ||
		models[0].(map[string]any)["model"] != "gpt-4o" || models[0].(map[string]any)["requests"] != 3.0 || models[0].(map[string]any)["prompt_tokens"] != 21.0 {
		t.Errorf("팀 안의 사람·모델 = %v", users)
	}

	// CSV: 엑셀용 BOM, 가장 잘게 나눈 줄만
	rec := b.do("GET", "/gateway/spend/monthly?month=2026-12&format=csv", nil, master)
	body, _ := io.ReadAll(rec.Body)
	lines := strings.Split(strings.TrimSpace(strings.TrimPrefix(string(body), "\xEF\xBB\xBF")), "\r\n")
	if !strings.HasPrefix(string(body), "\xEF\xBB\xBF") || rec.Header().Get("Content-Disposition") != `attachment; filename="spend-2026-12.csv"` ||
		lines[0] != "month,team_id,team_alias,user_id,user_email,model,requests,prompt_tokens,completion_tokens,spend" || len(lines) != 6 ||
		lines[1] != "2026-12,ops,운영팀,kim,kim@corp.local,gpt-4o,1,1,1,10" || lines[5] != "2026-12,,,kim,kim@corp.local,gpt-4o,1,1,1,0.25" {
		t.Errorf("CSV = %q", lines)
	}

	// 권한: 읽기 전용 관리자는 보고, 일반 사용자는 못 본다. 달 형식이 틀리면 400
	viewer := api.ok("POST", "/key/generate", map[string]any{"user_id": "boss"})["key"].(string)
	user := api.ok("POST", "/key/generate", map[string]any{"user_id": "kim"})["key"].(string)
	for key, want := range map[string]int{viewer: 200, user: 403} {
		if rec := b.do("GET", "/gateway/spend/monthly", nil, map[string]string{"Authorization": "Bearer " + key}); rec.Code != want {
			t.Errorf("권한: %d, want %d", rec.Code, want)
		}
	}
	if rec := b.do("GET", "/gateway/spend/monthly?month=2026-13", nil, master); rec.Code != 400 {
		t.Errorf("틀린 달 = %d", rec.Code)
	}
	// 달을 주지 않으면 이번 달(한국 시간)
	if this := jsonOf(t, b.do("GET", "/gateway/spend/monthly", nil, master)); this["month"] != time.Now().In(time.FixedZone("KST", 9*3600)).Format("2006-01") {
		t.Errorf("이번 달 = %v", this["month"])
	}
}

func TestSpendReport_CurrencySettingAcceptsOnlyKnownCodes(t *testing.T) {
	api := newAPI(t)
	if got := api.ok("GET", "/get/ui_settings", nil)["values"].(map[string]any)["currency"]; got != "USD" {
		t.Errorf("기본 통화 = %v", got)
	}
	api.ok("PATCH", "/update/ui_settings", map[string]any{"currency": "KRW"})
	if got := api.ok("GET", "/get/ui_settings", nil)["values"].(map[string]any)["currency"]; got != "KRW" {
		t.Errorf("저장한 통화 = %v", got)
	}
	if status, _ := api.do("PATCH", "/update/ui_settings", map[string]any{"currency": "EUR"}); status != 422 {
		t.Errorf("모르는 통화 = %d, 422 여야 한다", status)
	}
}
