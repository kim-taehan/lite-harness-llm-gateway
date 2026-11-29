package app

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// 요청·응답 본문 저장: 대시보드 Logging Settings 의 store_prompts_in_spend_logs 로 켜고 끄며, 로그 상세가 저장한 본문을 보인다

// waitForBody 는 비동기 배치가 그 요청의 본문을 쓸 때까지 기다린다. 쓰이지 않아야 하는 경우를 보려고 사용량 기록이 먼저 쓰인 것을 확인한다
func waitForBody(t *testing.T, pool *pgxpool.Pool, requestID string) bool {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		var logged, stored bool
		if err := pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM request_log WHERE request_id = $1), EXISTS (SELECT 1 FROM request_body WHERE request_id = $1)`,
			requestID).Scan(&logged, &stored); err != nil {
			t.Fatal(err)
		}
		if logged {
			return stored
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s 의 사용량 기록이 쓰이지 않았다", requestID)
		}
		<-time.After(20 * time.Millisecond)
	}
}

func logDetail(t *testing.T, api apiClient, key, requestID string) (int, map[string]any) {
	t.Helper()
	b := browser{t: t, h: api.h}
	rec := b.do("GET", "/spend/logs/ui/"+requestID, nil, map[string]string{"Authorization": "Bearer " + key})
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, body
}

func bodyLoggingField(t *testing.T, api apiClient) map[string]any {
	t.Helper()
	status, decoded := api.do("GET", "/config/list?config_type=general_settings", nil)
	list, _ := decoded.([]any)
	if status != http.StatusOK || len(list) != 1 {
		t.Fatalf("config/list = %d %v", status, decoded)
	}
	return list[0].(map[string]any)
}

func TestRequestBody_OffByDefaultThenStoredForNewRequestsOnly(t *testing.T) {
	upstream, _ := fakeOllama(t)
	h, _, pool := testGateway(t)
	api := apiClient{t: t, h: h}
	api.ok("POST", "/model/new", map[string]any{"model_name": "m1", "litellm_params": map[string]any{"model": "ollama/x", "api_base": upstream.URL}})
	key := api.ok("POST", "/key/generate", map[string]any{})["key"].(string)

	// 기본은 꺼짐: 화면은 저장된 값이 없다고 보고(기본값 false 로 그린다) 본문을 남기지 않는다
	if field := bodyLoggingField(t, api); field["field_name"] != "store_prompts_in_spend_logs" || field["field_value"] != nil || field["stored_in_db"] != nil {
		t.Errorf("기본 설정 = %v", field)
	}
	before := chatWithTags(api, key, tagBody(""), nil).Header().Get("x-litellm-call-id")
	if waitForBody(t, pool, before) {
		t.Fatal("꺼져 있는데 본문을 저장했다")
	}
	if _, detail := logDetail(t, api, testMasterKey, before); len(detail["messages"].(map[string]any)) != 0 || len(detail["response"].(map[string]any)) != 0 {
		t.Errorf("저장하지 않은 요청의 상세 = %v", detail)
	}

	// 대시보드 Save Settings 와 같은 본문으로 켠다
	api.ok("POST", "/config/update", map[string]any{"general_settings": map[string]any{"store_prompts_in_spend_logs": true}})
	if field := bodyLoggingField(t, api); field["field_value"] != true || field["stored_in_db"] != true {
		t.Errorf("켠 뒤 설정 = %v", field)
	}
	var audited int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_log WHERE table_name = 'LiteLLM_Config' AND object_id = 'general_settings'
		AND updated_values->'general_settings'->>'store_prompts_in_spend_logs' = 'true'`).Scan(&audited); err != nil || audited != 1 {
		t.Errorf("설정 변경 감사 기록 = %d %v", audited, err)
	}

	// 본문에 실린 업스트림 키는 남기지 않고, 모델은 클라이언트가 부른 이름이다
	rec := chatWithTags(api, key, `{"model":"m1","api_key":"sk-upstream-secret","messages":[{"role":"user","content":"사내 규정 알려 줘"}]}`, nil)
	id := rec.Header().Get("x-litellm-call-id")
	if !waitForBody(t, pool, id) {
		t.Fatal("켠 뒤의 요청 본문이 저장되지 않았다")
	}
	status, detail := logDetail(t, api, testMasterKey, id)
	raw, _ := json.Marshal(detail)
	if status != 200 || strings.Contains(string(raw), "sk-upstream-secret") {
		t.Fatalf("상세 = %d %s", status, raw)
	}
	request := detail["proxy_server_request"].(map[string]any)
	messages := detail["messages"].([]any)
	response := detail["response"].(map[string]any)
	if request["model"] != "m1" || messages[0].(map[string]any)["content"] != "사내 규정 알려 줘" ||
		response["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"] != "hi" || response["model"] != "m1" {
		t.Errorf("저장한 본문 = %s", raw)
	}
	if _, ok := request["stream_options"]; ok {
		t.Errorf("게이트웨이가 넣은 칸이 클라이언트 요청처럼 남았다: %v", request)
	}

	// 스트림 응답은 조각을 이어 붙인 한 응답으로 남는다
	stream := chatWithTags(api, key, `{"model":"m1","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	streamID := stream.Header().Get("x-litellm-call-id")
	waitForBody(t, pool, streamID)
	_, detail = logDetail(t, api, testMasterKey, streamID)
	assembled := detail["response"].(map[string]any)
	choice := assembled["choices"].([]any)[0].(map[string]any)
	if choice["message"].(map[string]any)["content"] != "Hello" || assembled["usage"].(map[string]any)["completion_tokens"] != 2.0 || assembled["model"] != "m1" {
		t.Errorf("스트림 응답 = %v", assembled)
	}

	// 끄면 새 요청은 남기지 않고, 이미 남긴 본문은 그대로 볼 수 있다
	api.ok("POST", "/config/update", map[string]any{"general_settings": map[string]any{"store_prompts_in_spend_logs": false}})
	after := chatWithTags(api, key, tagBody(""), nil).Header().Get("x-litellm-call-id")
	if waitForBody(t, pool, after) {
		t.Error("끈 뒤에도 본문을 저장했다")
	}
	if _, detail := logDetail(t, api, testMasterKey, id); detail["proxy_server_request"].(map[string]any)["model"] != "m1" {
		t.Errorf("끈 뒤 이전 본문 = %v", detail)
	}

	// 보관 기간 삭제로 사용량 기록이 지워지면 본문도 같이 지워진다
	if _, err := pool.Exec(t.Context(), "DELETE FROM request_log WHERE request_id = $1", id); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM request_body WHERE request_id = $1", id).Scan(&left); err != nil || left != 0 {
		t.Errorf("사용량 기록을 지운 뒤 남은 본문 = %d %v", left, err)
	}
}

func TestRequestBody_OnlyOwnerAndAdminsSeeIt(t *testing.T) {
	upstream, _ := fakeOllama(t)
	h, _, pool := testGateway(t)
	api := apiClient{t: t, h: h}
	api.ok("POST", "/model/new", map[string]any{"model_name": "m1", "litellm_params": map[string]any{"model": "ollama/x", "api_base": upstream.URL}})
	for _, user := range []string{"kim", "lee"} {
		api.ok("POST", "/user/new", map[string]any{"user_id": user, "user_role": "internal_user"})
	}
	kim := api.ok("POST", "/key/generate", map[string]any{"user_id": "kim"})["key"].(string)
	lee := api.ok("POST", "/key/generate", map[string]any{"user_id": "lee"})["key"].(string)
	api.ok("POST", "/config/update", map[string]any{"general_settings": map[string]any{"store_prompts_in_spend_logs": true}})

	id := chatWithTags(api, kim, tagBody(""), nil).Header().Get("x-litellm-call-id")
	waitForBody(t, pool, id)
	if status, detail := logDetail(t, api, kim, id); status != 200 || detail["proxy_server_request"].(map[string]any)["model"] != "m1" {
		t.Errorf("본인 = %d %v", status, detail)
	}
	if status, detail := logDetail(t, api, lee, id); status != http.StatusForbidden || detail["proxy_server_request"] != nil {
		t.Errorf("다른 사용자가 본문을 봤다: %d %v", status, detail)
	}
}

func TestRequestBody_SettingIsAdminOnlyAndRejectsWhatWeDoNotSupport(t *testing.T) {
	h, _, pool := testGateway(t)
	api := apiClient{t: t, h: h}
	api.ok("POST", "/user/new", map[string]any{"user_id": "kim", "user_role": "internal_user"})
	kim := api.ok("POST", "/key/generate", map[string]any{"user_id": "kim"})["key"].(string)
	b := browser{t: t, h: h}
	userHeader := map[string]string{"Authorization": "Bearer " + kim}
	// 라우트 단계 거절은 litellm 과 같이 401 이다
	if rec := b.doJSON("POST", "/config/update", `{"general_settings":{"store_prompts_in_spend_logs":true}}`, userHeader); rec.Code != http.StatusUnauthorized {
		t.Errorf("사용자가 설정을 바꿨다: %d %s", rec.Code, rec.Body)
	}
	if rec := b.do("GET", "/config/list?config_type=general_settings", nil, userHeader); rec.Code != http.StatusUnauthorized {
		t.Errorf("사용자가 설정을 읽었다: %d", rec.Code)
	}

	// 보관 기간 같은 다른 칸은 우리에게 없는 기능이다. 함께 보내면 아무것도 바꾸지 않고 거절한다
	master := map[string]string{"Authorization": "Bearer " + testMasterKey}
	rec := b.doJSON("POST", "/config/update", `{"general_settings":{"store_prompts_in_spend_logs":true,"maximum_spend_logs_retention_period":"7d"}}`, master)
	if rec.Code != http.StatusNotImplemented || !strings.Contains(rec.Body.String(), "maximum_spend_logs_retention_period") {
		t.Errorf("지원하지 않는 칸 = %d %s", rec.Code, rec.Body)
	}
	if rec := b.doJSON("POST", "/config/update", `{"general_settings":{"store_prompts_in_spend_logs":"yes"}}`, master); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("참·거짓이 아닌 값 = %d %s", rec.Code, rec.Body)
	}
	if rec := b.doJSON("POST", "/config/update", `{"litellm_settings":{"success_callback":["langfuse"]}}`, master); rec.Code != http.StatusNotImplemented {
		t.Errorf("다른 설정 묶음 = %d %s", rec.Code, rec.Body)
	}
	var stored int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM setting WHERE value ? 'store_prompts_in_spend_logs'`).Scan(&stored); err != nil || stored != 0 {
		t.Errorf("거절한 요청이 설정을 바꿨다: %d %v", stored, err)
	}
	if rec := b.do("GET", "/config/list?config_type=litellm_settings", nil, master); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("다른 config_type = %d", rec.Code)
	}
}
