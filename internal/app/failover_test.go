package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// 재시도·쿨다운·폴백: 배포가 실패해도 응답을 쓰기 전까지 다른 배포·폴백 모델로 넘긴다. 설정은 대시보드 Router Settings 화면과 같은 API 로 정한다

// failingUpstream 은 늘 status 로 답하는 업스트림이다. 받은 요청 수를 센다
func failingUpstream(t *testing.T, status int) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream says no","type":"upstream_error"}}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// countingUpstream 은 fakeOllama 앞에서 받은 요청 수를 센다. failing 이 참이면 503 으로 답한다
func countingUpstream(t *testing.T, failing *atomic.Bool) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	ok, _ := fakeOllama(t)
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if failing != nil && failing.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, ok.URL+r.URL.Path, r.Body)
		req.Header = r.Header.Clone()
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		buf := make([]byte, 32<<10)
		for {
			n, err := resp.Body.Read(buf)
			_, _ = w.Write(buf[:n])
			if err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func addRoutedDeployment(api apiClient, model, base string, extra map[string]any) {
	params := map[string]any{"model": "ollama/x", "api_base": base}
	for k, v := range extra {
		params[k] = v
	}
	api.ok("POST", "/model/new", map[string]any{"model_name": model, "litellm_params": params})
}

func routerUpdate(t *testing.T, api apiClient, settings map[string]any) {
	t.Helper()
	api.ok("POST", "/config/update", map[string]any{"router_settings": settings})
}

func TestFailover_DeadDeploymentIsSkippedAndCooledDown(t *testing.T) {
	h, _, _ := testGateway(t)
	api := apiClient{t: t, h: h}
	healthy, _ := fakeOllama(t)
	limited, limitedHits := failingUpstream(t, http.StatusTooManyRequests)
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close() // 꺼진 서버: 연결이 거절된다
	addRoutedDeployment(api, "m1", healthy.URL, nil)
	addRoutedDeployment(api, "m1", limited.URL, nil)
	addRoutedDeployment(api, "m1", dead.URL, nil)
	key := api.ok("POST", "/key/generate", map[string]any{})["key"].(string)

	for i := range 12 {
		rec := chatWithTags(api, key, tagBody(""), nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%d번째 요청이 실패했다: %d %s", i+1, rec.Code, rec.Body)
		}
	}
	// 429 와 연결 오류는 한 번 겪으면 쿨다운(기본 5초)이라 그동안 다시 가지 않는다
	if n := limitedHits.Load(); n > 1 {
		t.Errorf("429 배포를 쿨다운 중에 %d번 불렀다", n)
	}
}

func TestFailover_FallbackModelServesWhenAllDeploymentsFail(t *testing.T) {
	h, _, pool := testGateway(t)
	api := apiClient{t: t, h: h}
	broken, brokenHits := failingUpstream(t, http.StatusInternalServerError)
	healthy, received := fakeOllama(t)
	addRoutedDeployment(api, "m1", broken.URL, nil)
	addRoutedDeployment(api, "m2", healthy.URL, nil)
	key := api.ok("POST", "/key/generate", map[string]any{"models": []string{"m1"}})["key"].(string)

	// 폴백이 없으면 재시도(기본 2번) 뒤 업스트림 오류를 그대로 돌려준다
	routerUpdate(t, api, map[string]any{"num_retries": 1})
	rec := chatWithTags(api, key, tagBody(""), nil)
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "upstream says no") || rec.Header().Get("x-litellm-attempted-retries") != "1" || brokenHits.Load() != 2 {
		t.Fatalf("폴백 없이 = %d %s retries=%s hits=%d", rec.Code, rec.Body, rec.Header().Get("x-litellm-attempted-retries"), brokenHits.Load())
	}

	// 키는 m1 만 쓸 수 있어도 관리자가 정한 폴백 m2 로 넘어간다. 응답과 기록의 모델은 실제로 처리한 m2 다
	routerUpdate(t, api, map[string]any{"num_retries": 0, "fallbacks": []any{map[string]any{"m1": []any{"m2"}}}})
	rec = chatWithTags(api, key, tagBody(""), nil)
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if rec.Code != 200 || resp["model"] != "m2" || rec.Header().Get("x-litellm-attempted-fallbacks") != "1" {
		t.Fatalf("폴백 = %d %s fallbacks=%s", rec.Code, rec.Body, rec.Header().Get("x-litellm-attempted-fallbacks"))
	}
	id := rec.Header().Get("x-litellm-call-id")
	waitForBody(t, pool, id)
	var model string
	if err := pool.QueryRow(t.Context(), "SELECT model FROM request_log WHERE request_id = $1", id).Scan(&model); err != nil || model != "m2" {
		t.Errorf("기록한 모델 = %q %v", model, err)
	}

	// 요청이 disable_fallbacks 를 켜면 넘어가지 않고, 그 칸은 업스트림에 보내지 않는다
	if rec := chatWithTags(api, key, tagBody(`"disable_fallbacks":true,`), nil); rec.Code != 500 {
		t.Errorf("disable_fallbacks = %d %s", rec.Code, rec.Body)
	}
	for _, body := range received.all() {
		if _, ok := body["disable_fallbacks"]; ok {
			t.Error("게이트웨이용 칸이 업스트림으로 갔다")
		}
	}
}

func TestFailover_BadRequestIsNotRetriedOrFallenBack(t *testing.T) {
	h, _, _ := testGateway(t)
	api := apiClient{t: t, h: h}
	rejecting, hits := failingUpstream(t, http.StatusBadRequest)
	healthy, received := fakeOllama(t)
	addRoutedDeployment(api, "m1", rejecting.URL, nil)
	addRoutedDeployment(api, "m2", healthy.URL, nil)
	routerUpdate(t, api, map[string]any{"fallbacks": []any{map[string]any{"m1": []any{"m2"}}}})
	key := api.ok("POST", "/key/generate", map[string]any{})["key"].(string)
	if rec := chatWithTags(api, key, tagBody(""), nil); rec.Code != 400 || hits.Load() != 1 || len(received.all()) != 0 {
		t.Errorf("잘못된 요청 = %d hits=%d 폴백 호출=%d", rec.Code, hits.Load(), len(received.all()))
	}
}

func TestFailover_MockTestingFallbacksLikePlayground(t *testing.T) {
	h, _, _ := testGateway(t)
	api := apiClient{t: t, h: h}
	first, firstHits := countingUpstream(t, nil)
	second, received := fakeOllama(t)
	addRoutedDeployment(api, "m1", first.URL, nil)
	addRoutedDeployment(api, "m2", second.URL, nil)
	key := api.ok("POST", "/key/generate", map[string]any{})["key"].(string)

	rec := chatWithTags(api, key, tagBody(`"mock_testing_fallbacks":true,`), nil)
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "This is a mock exception for model=m1") {
		t.Errorf("폴백이 없을 때 시험 실패 = %d %s", rec.Code, rec.Body)
	}
	routerUpdate(t, api, map[string]any{"fallbacks": []any{map[string]any{"*": []any{"m2"}}}})
	rec = chatWithTags(api, key, tagBody(`"mock_testing_fallbacks":true,`), nil)
	if rec.Code != 200 || firstHits.Load() != 0 || len(received.all()) != 1 {
		t.Fatalf("시험 폴백 = %d %s first=%d", rec.Code, rec.Body, firstHits.Load())
	}
	if _, ok := received.all()[0]["mock_testing_fallbacks"]; ok {
		t.Error("시험 칸이 업스트림으로 갔다")
	}
}

func TestFailover_OrderPrefersPrimaryUntilItFails(t *testing.T) {
	h, _, _ := testGateway(t)
	api := apiClient{t: t, h: h}
	var primaryDown atomic.Bool
	primary, primaryHits := countingUpstream(t, &primaryDown)
	backup, backupHits := countingUpstream(t, nil)
	addRoutedDeployment(api, "m1", primary.URL, map[string]any{"order": 1})
	addRoutedDeployment(api, "m1", backup.URL, map[string]any{"order": 2})
	key := api.ok("POST", "/key/generate", map[string]any{})["key"].(string)
	for range 5 {
		chatWithTags(api, key, tagBody(""), nil)
	}
	if primaryHits.Load() != 5 || backupHits.Load() != 0 {
		t.Fatalf("주 서버가 살아 있는데 예비로 갔다: 주 %d 예비 %d", primaryHits.Load(), backupHits.Load())
	}
	primaryDown.Store(true)
	if rec := chatWithTags(api, key, tagBody(""), nil); rec.Code != 200 || backupHits.Load() != 1 {
		t.Errorf("주 서버가 실패하면 예비로 = %d 예비 %d", rec.Code, backupHits.Load())
	}
}

func TestFailover_StreamRetriesBeforeFirstChunk(t *testing.T) {
	h, _, _ := testGateway(t)
	api := apiClient{t: t, h: h}
	var down atomic.Bool
	down.Store(true)
	broken, _ := countingUpstream(t, &down)
	healthy, _ := fakeOllama(t)
	addRoutedDeployment(api, "m1", broken.URL, map[string]any{"order": 1})
	addRoutedDeployment(api, "m1", healthy.URL, map[string]any{"order": 2})
	key := api.ok("POST", "/key/generate", map[string]any{})["key"].(string)
	rec := chatWithTags(api, key, `{"model":"m1","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"content":"Hel"`) || rec.Header().Get("x-litellm-attempted-retries") != "1" {
		t.Errorf("스트림 재시도 = %d %s", rec.Code, rec.Body)
	}
}

// holdingUpstream 은 스트림 요청을 클라이언트가 끊을 때까지 붙들고 있는 업스트림이다. 받은 스트림 수를 세고 받을 때마다 started 로 알린다
func holdingUpstream(t *testing.T, started chan<- struct{}) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var streams atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		streams.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hel\"}}]}\n\n"))
		w.(http.Flusher).Flush()
		started <- struct{}{}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return srv, &streams
}

func TestRouting_LeastBusySendsToTheDeploymentWithFewestOpenRequests(t *testing.T) {
	h, _, _ := testGateway(t)
	api := apiClient{t: t, h: h}
	started := make(chan struct{}, 4)
	first, firstStreams := holdingUpstream(t, started)
	second, secondStreams := holdingUpstream(t, started)
	addRoutedDeployment(api, "m1", first.URL, nil)
	addRoutedDeployment(api, "m1", second.URL, nil)
	routerUpdate(t, api, map[string]any{"routing_strategy": "least-busy"})
	key := api.ok("POST", "/key/generate", map[string]any{})["key"].(string)

	// open 은 응답이 끝나지 않는 스트림 요청을 열고, 끊는 함수를 돌려준다
	open := func() (hangUp func()) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m1","stream":true,"messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctx)
			req.Header.Set("Authorization", "Bearer "+key)
			h.ServeHTTP(httptest.NewRecorder(), req)
		}()
		<-started
		return func() { cancel(); <-done }
	}

	hangUpFirst := open()
	freed := firstStreams // 첫 요청을 받은 배포. 아래에서 그 요청을 끊어 비운다
	if secondStreams.Load() == 1 {
		freed = secondStreams
	}
	hangUpSecond := open()
	defer hangUpSecond()
	if firstStreams.Load() != 1 || secondStreams.Load() != 1 {
		t.Fatalf("바쁜 배포를 피하지 않았다: %d / %d", firstStreams.Load(), secondStreams.Load())
	}
	// 끝난 요청의 진행 중 표시는 지워지므로 다음 요청은 비어 있는 그 배포로 간다
	hangUpFirst()
	hangUpThird := open()
	defer hangUpThird()
	if freed.Load() != 2 {
		t.Errorf("비워진 배포로 가지 않았다: %d / %d", firstStreams.Load(), secondStreams.Load())
	}
}

func TestRouterSettings_DashboardReadsAndSavesLikeLitellm(t *testing.T) {
	h, _, pool := testGateway(t)
	api := apiClient{t: t, h: h}

	// 저장 전: litellm 기본값과 출처 default
	defaults := api.ok("GET", "/get/config/callbacks", nil)["router_settings"].(map[string]any)
	if defaults["num_retries"] != 2.0 || defaults["cooldown_time"] != 5.0 || defaults["allowed_fails"] != 3.0 || len(defaults["fallbacks"].([]any)) != 0 ||
		defaults["routing_strategy"] != "simple-shuffle" {
		t.Errorf("기본값 = %v", defaults)
	}
	settings := api.ok("GET", "/router/settings", nil)
	if settings["source"].(map[string]any)["num_retries"] != "default" || len(settings["fields"].([]any)) != 7 ||
		settings["routing_strategy_descriptions"].(map[string]any)["least-busy"] != "Routes to the deployment with the lowest number of ongoing requests." {
		t.Errorf("router/settings = %v", settings)
	}

	// 화면의 Save 는 받은 router_settings 전부에 routing_strategy·enable_tag_filtering 을 더해 보낸다
	saved := map[string]any{}
	for k, v := range defaults {
		saved[k] = v
	}
	saved["num_retries"], saved["enable_tag_filtering"] = 1, false
	routerUpdate(t, api, saved)
	after := api.ok("GET", "/router/settings", nil)
	if after["current_values"].(map[string]any)["num_retries"] != 1.0 || after["source"].(map[string]any)["num_retries"] != "db" {
		t.Errorf("저장 뒤 = %v", after)
	}
	var before, updated string
	if err := pool.QueryRow(t.Context(), `SELECT coalesce(before_value::text, ''), updated_values::text FROM audit_log
		WHERE table_name = 'LiteLLM_Config' AND object_id = 'router_settings' ORDER BY updated_at DESC LIMIT 1`).Scan(&before, &updated); err != nil ||
		!strings.Contains(updated, `"num_retries": 1`) {
		t.Errorf("감사 기록 = %q %q %v", before, updated, err)
	}

	// 지원하지 않는 전략·틀린 값은 아무것도 바꾸지 않는다. null 은 기본값으로 되돌린다
	if status, body := api.do("POST", "/config/update", map[string]any{"router_settings": map[string]any{"routing_strategy": "latency-based-routing", "num_retries": 5}}); status != 501 {
		t.Errorf("다른 전략 = %d %v", status, body)
	}
	if status, body := api.do("POST", "/config/update", map[string]any{"router_settings": map[string]any{"num_retries": -1}}); status != 400 {
		t.Errorf("틀린 값 = %d %v", status, body)
	}
	if got := api.ok("GET", "/get/config/callbacks", nil)["router_settings"].(map[string]any)["num_retries"]; got != 1.0 {
		t.Errorf("거절한 요청이 값을 바꿨다: %v", got)
	}
	// 두 설정을 함께 보내 한쪽이 틀리면 둘 다 바꾸지 않는다
	if status, _ := api.do("POST", "/config/update", map[string]any{"general_settings": map[string]any{"store_prompts_in_spend_logs": true},
		"router_settings": map[string]any{"num_retries": -1}}); status != 400 {
		t.Errorf("한쪽이 틀린 묶음 = %d", status)
	}
	if field := bodyLoggingField(t, api); field["field_value"] != nil {
		t.Errorf("되돌려야 할 본문 저장 설정이 바뀌었다: %v", field)
	}
	routerUpdate(t, api, map[string]any{"num_retries": nil})
	if got := api.ok("GET", "/get/config/callbacks", nil)["router_settings"].(map[string]any)["num_retries"]; got != 2.0 {
		t.Errorf("null 로 되돌린 값 = %v", got)
	}
}
