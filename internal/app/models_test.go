package app

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// 대시보드 모델 화면(M 5장): 모델 표(/v2/model/info), 상세(/v1/model/info), 편집·일시정지(PATCH /model/{id}/update)

func TestModels_DashboardTableEditAndPause(t *testing.T) {
	upstream, _ := fakeOllama(t)
	api := newAPI(t)
	created := api.ok("POST", "/model/new", map[string]any{
		"model_name": "m1",
		"litellm_params": map[string]any{"model": "ollama/x", "api_base": upstream.URL, "api_key": "secret-should-not-stick",
			"guardrails": []string{"g1"}},
		"model_info": map[string]any{"access_groups": []string{"dev"}, "max_input_tokens": 8192},
	})
	id := created["model_info"].(map[string]any)["id"].(string)
	api.ok("POST", "/model/new", map[string]any{"model_name": "m2", "litellm_params": map[string]any{"model": "ollama/y", "api_base": upstream.URL}})

	table := api.ok("GET", "/v2/model/info?include_team_models=true&page=1&size=1&sortBy=model_name&sortOrder=desc", nil)
	rows := table["data"].([]any)
	if table["total_count"] != 2.0 || table["total_pages"] != 2.0 || len(rows) != 1 || rows[0].(map[string]any)["model_name"] != "m2" {
		t.Fatalf("v2 표 = %v", table)
	}
	one := api.ok("GET", "/v1/model/info?litellm_model_id="+id, nil)["data"].([]any)[0].(map[string]any)
	params, info := one["litellm_params"].(map[string]any), one["model_info"].(map[string]any)
	if params["model"] != "ollama/x" || params["api_key"] != nil || len(params["guardrails"].([]any)) != 1 ||
		info["blocked"] != false || info["max_input_tokens"] != 8192.0 || info["access_groups"].([]any)[0] != "dev" {
		t.Errorf("v1 상세 = %v", one)
	}
	if got := api.ok("GET", "/v2/model/info?access_group=dev", nil); got["total_count"] != 1.0 {
		t.Errorf("access_group 거르기 = %v", got["total_count"])
	}

	// 상세 편집: 화면은 받은 model_info 를 통째로 되돌려 보낸다(id·created_at 등은 저장하지 않는다). 비용은 litellm_params 로 온다
	info["access_groups"] = []string{"dev", "qa"}
	edited := api.ok("PATCH", "/model/"+id+"/update", map[string]any{"model_name": "m1-renamed",
		"litellm_params": map[string]any{"input_cost_per_token": 0.000001, "guardrails": nil}, "model_info": info})
	ei, ep := edited["model_info"].(map[string]any), edited["litellm_params"].(map[string]any)
	if edited["model_name"] != "m1-renamed" || ei["input_cost_per_token"] != 0.000001 || len(ei["access_groups"].([]any)) != 2 ||
		ep["guardrails"] != nil || ep["api_base"] != upstream.URL {
		t.Errorf("편집 = %v", edited)
	}

	// 일시정지: 표에 blocked 로 보이고 추론에서 빠진다
	api.ok("PATCH", "/model/"+id+"/update", map[string]any{"blocked": true})
	if paused := api.ok("GET", "/v2/model/info?blocked=true", nil); paused["total_count"] != 1.0 {
		t.Errorf("일시정지 거르기 = %v", paused)
	}
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m1-renamed","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+testMasterKey)
	rec := httptest.NewRecorder()
	api.h.ServeHTTP(rec, req)
	if rec.Code == 200 {
		t.Errorf("일시정지한 모델로 추론이 됐다: %s", rec.Body.String())
	}
	if status, _ := api.do("PATCH", "/model/nope/update", map[string]any{"blocked": true}); status != 404 {
		t.Errorf("없는 모델: %d", status)
	}
}

// 모델 화면은 단가가 null 이면 미설정 경고를 보이고 0 이면 무료로 본다. 둘이 저장·조회를 거쳐도 섞이면 안 된다
func TestModels_UnsetPriceStaysDistinctFromZero(t *testing.T) {
	upstream, _ := fakeOllama(t)
	api := newAPI(t)
	price := func() (any, any) {
		t.Helper()
		info := api.ok("GET", "/v2/model/info", nil)["data"].([]any)[0].(map[string]any)["model_info"].(map[string]any)
		return info["input_cost_per_token"], info["output_cost_per_token"]
	}
	created := api.ok("POST", "/model/new", map[string]any{"model_name": "m1",
		"litellm_params": map[string]any{"model": "ollama/x", "api_base": upstream.URL},
		"model_info":     map[string]any{"input_cost_per_token": nil, "output_cost_per_token": 0}})
	if in, out := price(); in != nil || out != 0.0 {
		t.Errorf("등록 뒤 단가 = %v, %v, null 과 0 이어야 한다", in, out)
	}
	id := created["model_info"].(map[string]any)["id"].(string)
	api.ok("PATCH", "/model/"+id+"/update", map[string]any{"model_info": map[string]any{"input_cost_per_token": 0, "output_cost_per_token": nil}})
	if in, out := price(); in != 0.0 || out != nil {
		t.Errorf("수정 뒤 단가 = %v, %v, 0 과 null 이어야 한다", in, out)
	}
}

// 구식 경로: GET /model/info 는 /v1/model/info 와 같고, POST /model/update 는 litellm_params 만 합친다(null 은 있던 값을 둔다)
func TestModels_LegacyInfoAndUpdate(t *testing.T) {
	upstream, _ := fakeOllama(t)
	api := newAPI(t)
	created := api.ok("POST", "/model/new", map[string]any{"model_name": "m1",
		"litellm_params": map[string]any{"model": "ollama/x", "api_base": upstream.URL, "rpm": 10},
		"model_info":     map[string]any{"max_input_tokens": 8192}})
	id := created["model_info"].(map[string]any)["id"].(string)

	if one := api.ok("GET", "/model/info?litellm_model_id="+id, nil)["data"].([]any); len(one) != 1 {
		t.Errorf("/model/info = %v", one)
	}

	updated := api.ok("POST", "/model/update", map[string]any{"model_name": "m1-renamed",
		"litellm_params": map[string]any{"model": "ollama/z", "api_base": nil},
		"model_info":     map[string]any{"id": id, "max_input_tokens": 1}})
	params, info := updated["litellm_params"].(map[string]any), updated["model_info"].(map[string]any)
	if updated["model_name"] != "m1-renamed" || params["model"] != "ollama/z" || params["api_base"] != upstream.URL || params["rpm"] != 10.0 ||
		info["max_input_tokens"] != 8192.0 {
		t.Errorf("구식 수정 = %v", updated)
	}

	for name, c := range map[string]struct {
		body    map[string]any
		message string
	}{
		"id 없음":   {map[string]any{"litellm_params": map[string]any{}, "model_info": map[string]any{}}, "Authentication Error, model_info.id not provided"},
		"없는 모델":   {map[string]any{"litellm_params": map[string]any{}, "model_info": map[string]any{"id": "nope"}}, "Authentication Error, model not found"},
		"파라미터 없음": {map[string]any{"model_info": map[string]any{"id": id}}, "Authentication Error, litellm_params not provided"},
	} {
		if status, body := api.do("POST", "/model/update", c.body); status != 400 || errField(body, "message") != c.message || errField(body, "type") != "auth_error" {
			t.Errorf("%s: %d %v", name, status, body)
		}
	}
}

func TestModels_PublicModelHubShowsOnlyPublishedGroups(t *testing.T) {
	upstream, _ := fakeOllama(t)
	api := newAPI(t)
	b := browser{t: t, h: api.h}
	for _, m := range []map[string]any{
		{"model_name": "alpha", "litellm_params": map[string]any{"model": "ollama/a", "api_base": upstream.URL}, "model_info": map[string]any{"supports_reasoning": true}},
		{"model_name": "beta", "litellm_params": map[string]any{"model": "hosted_vllm/b", "api_base": upstream.URL}},
		{"model_name": "secret", "litellm_params": map[string]any{"model": "ollama/s", "api_base": upstream.URL}},
	} {
		api.ok("POST", "/model/new", m)
	}
	if empty := jsonOf(t, b.do("GET", "/public/v1/model_hub", nil, nil)); empty["meta"].(map[string]any)["total_count"] != 0.0 {
		t.Errorf("공개 전 = %v", empty)
	}
	api.ok("POST", "/model_group/make_public", map[string]any{"model_groups": []string{"alpha", "beta"}})
	api.ok("POST", "/model_hub/update_useful_links", map[string]any{"useful_links": map[string]any{"사내 위키": "http://wiki.corp.local"}})

	hub := jsonOf(t, b.do("GET", "/public/v1/model_hub?page=1&page_size=50&sort=-model_group", nil, nil))
	rows := hub["data"].([]any)
	if hub["meta"].(map[string]any)["total_count"] != 2.0 || rows[0].(map[string]any)["model_group"] != "beta" {
		t.Errorf("허브 = %v", hub)
	}
	if got := jsonOf(t, b.do("GET", "/public/v1/model_hub?filter[providers][in]=hosted_vllm", nil, nil)); got["meta"].(map[string]any)["total_count"] != 1.0 {
		t.Errorf("제공자 거르기 = %v", got)
	}
	if got := jsonOf(t, b.do("GET", "/public/v1/model_hub/features", nil, nil)); len(got["data"].([]any)) != 1 || got["data"].([]any)[0] != "reasoning" {
		t.Errorf("기능 목록 = %v", got)
	}
	if got := jsonOf(t, b.do("GET", "/public/v1/model_hub/providers", nil, nil)); len(got["data"].([]any)) != 2 {
		t.Errorf("제공자 목록 = %v", got)
	}
	info := jsonOf(t, b.do("GET", "/public/model_hub/info", nil, nil))
	if info["useful_links"].(map[string]any)["사내 위키"] != "http://wiki.corp.local" {
		t.Errorf("허브 정보 = %v", info)
	}
}

func TestModels_HealthChecksCallUpstream(t *testing.T) {
	upstream, _ := fakeOllama(t)
	api := newAPI(t)
	id := api.ok("POST", "/model/new", map[string]any{"model_name": "m1", "litellm_params": map[string]any{"model": "ollama/x", "api_base": upstream.URL}})["model_info"].(map[string]any)["id"].(string)
	down := api.ok("POST", "/model/new", map[string]any{"model_name": "m2", "litellm_params": map[string]any{"model": "ollama/y", "api_base": "http://127.0.0.1:1"}})["model_info"].(map[string]any)["id"].(string)

	if ok := api.ok("GET", "/health?model_id="+id, nil); ok["healthy_count"] != 1.0 || ok["unhealthy_count"] != 0.0 {
		t.Errorf("정상 배포 = %v", ok)
	}
	bad := api.ok("GET", "/health?model_id="+down, nil)
	if bad["unhealthy_count"] != 1.0 || bad["unhealthy_endpoints"].([]any)[0].(map[string]any)["error"] == "" {
		t.Errorf("닿지 않는 배포 = %v", bad)
	}
	if all := api.ok("GET", "/health", nil); all["healthy_count"] != 1.0 || all["unhealthy_count"] != 1.0 {
		t.Errorf("전체 = %v", all)
	}

	conn := func(base string) map[string]any {
		return api.ok("POST", "/health/test_connection", map[string]any{"litellm_params": map[string]any{"model": "ollama/x", "api_base": base}, "mode": "chat"})
	}
	if got := conn(upstream.URL); got["status"] != "success" {
		t.Errorf("연결 시험 성공 = %v", got)
	}
	if got := conn("http://127.0.0.1:1"); got["status"] != "error" || got["result"].(map[string]any)["error"] == "" {
		t.Errorf("연결 시험 실패 = %v", got)
	}
}
