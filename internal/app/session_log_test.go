package app

import (
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// 세션별 로그 묶음: 요청이 밝힌 대화 id(litellm 헤더·opencode 헤더·본문)를 남기고, 로그 화면이 같은 대화의 요청을 묶어 보인다

func waitForRequestLogs(t *testing.T, pool *pgxpool.Pool, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		var n int
		if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM request_log`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("사용량 기록이 %d 건이 되지 않았다(%d 건)", want, n)
		}
		<-time.After(20 * time.Millisecond)
	}
}

func TestSessionLogs_SameConversationGroupedAndListedInOrder(t *testing.T) {
	upstream, received := fakeOllama(t)
	h, _, pool := testGateway(t)
	api := apiClient{t: t, h: h}
	api.ok("POST", "/model/new", map[string]any{"model_name": "m1", "litellm_params": map[string]any{"model": "ollama/x", "api_base": upstream.URL}})
	key := api.ok("POST", "/key/generate", map[string]any{})["key"].(string)

	// 데스크탑(opencode)은 헤더로, 다른 클라이언트는 본문으로 같은 대화를 알린다. 세 번째 요청은 대화를 밝히지 않는다
	first := chatWithTags(api, key, tagBody(""), map[string]string{"x-opencode-session-id": "ses_conversation01"}).Header().Get("x-litellm-call-id")
	second := chatWithTags(api, key, tagBody(`"litellm_session_id":"ses_conversation01",`), nil).Header().Get("x-litellm-call-id")
	alone := chatWithTags(api, key, tagBody(""), nil).Header().Get("x-litellm-call-id")
	waitForRequestLogs(t, pool, 3)
	for _, body := range received.all() {
		if _, sent := body["litellm_session_id"]; sent {
			t.Errorf("litellm_session_id 를 업스트림에 보냈다: %v", body)
		}
	}

	b := browser{t: t, h: h}
	master := map[string]string{"Authorization": "Bearer " + testMasterKey}
	session := jsonOf(t, b.do("GET", "/spend/logs/session/ui?session_id=ses_conversation01", nil, master))
	rows := session["data"].([]any)
	if session["total"] != 2.0 || len(rows) != 2 || rows[0].(map[string]any)["request_id"] != second || rows[1].(map[string]any)["request_id"] != first ||
		rows[0].(map[string]any)["session_id"] != "ses_conversation01" {
		t.Fatalf("세션 요청 = %v", session)
	}
	if partial := jsonOf(t, b.do("GET", "/spend/logs/session/ui?session_id=ses_conv", nil, master)); partial["total"] != 0.0 {
		t.Errorf("세션 서랍은 정확히 같은 id 만 본다: %v", partial)
	}

	now := time.Now().UTC()
	window := "start_date=" + strings.ReplaceAll(now.Add(-time.Hour).Format("2006-01-02 15:04:05"), " ", "%20") +
		"&end_date=" + strings.ReplaceAll(now.Add(time.Minute).Format("2006-01-02 15:04:05"), " ", "%20")
	counts := map[any]any{}
	for _, r := range jsonOf(t, b.do("GET", "/spend/logs/ui?"+window, nil, master))["data"].([]any) {
		counts[r.(map[string]any)["request_id"]] = r.(map[string]any)["session_total_count"]
	}
	if counts[first] != 2.0 || counts[second] != 2.0 || counts[alone] != 1.0 {
		t.Errorf("session_total_count = %v", counts)
	}

	// 대시보드 표(group_by_session=true): 세션마다 가장 최근 요청 하나, 개수는 세션 수
	grouped := jsonOf(t, b.do("GET", "/spend/logs/ui?"+window+"&sort_by=startTime&group_by_session=true", nil, master))
	rows = grouped["data"].([]any)
	if grouped["total"] != 2.0 || len(rows) != 2 || rows[0].(map[string]any)["request_id"] != alone ||
		rows[1].(map[string]any)["request_id"] != second || rows[1].(map[string]any)["session_total_count"] != 2.0 {
		t.Errorf("세션 묶음 = %v", grouped)
	}
	// 로그 화면의 session_id 필터는 litellm 처럼 부분 일치다
	if filtered := jsonOf(t, b.do("GET", "/spend/logs/ui?"+window+"&session_id=conversation", nil, master)); filtered["total"] != 2.0 {
		t.Errorf("session_id 필터 = %v", filtered["total"])
	}
}
