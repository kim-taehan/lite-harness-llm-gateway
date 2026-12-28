package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// 추론 경로(설계 4장)를 가짜 업스트림으로 확인한다: 중계, 모델 이름 되돌리기, usage 청크 걸러 내기, 사용량 기록

// upstreamLog 는 가짜 업스트림이 받은 요청 본문이다. 서버 goroutine 이 쓰고 시험이 읽으므로 잠금으로 지킨다
type upstreamLog struct {
	mu     sync.Mutex
	bodies []map[string]any
}

func (l *upstreamLog) add(body map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.bodies = append(l.bodies, body)
}

// all 은 지금까지 받은 본문의 사본이다
func (l *upstreamLog) all() []map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]map[string]any(nil), l.bodies...)
}

// fakeOllama 는 OpenAI 호환 /v1/chat/completions 를 흉내 낸다. 받은 요청 본문을 남긴다
func fakeOllama(t *testing.T) (*httptest.Server, *upstreamLog) {
	received := &upstreamLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		received.add(body)
		if r.Header.Get("Authorization") != "" {
			t.Errorf("클라이언트 Authorization 이 업스트림으로 갔다")
		}
		switch r.URL.Path {
		case "/v1/embeddings":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"object":"list","model":"%s","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"usage":{"prompt_tokens":3,"total_tokens":3}}`, body["model"])
			return
		case "/v1/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\",\"model\":\"%s\",\"status\":\"in_progress\"}}\n\n", body["model"])
			fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Hi\"}\n\n")
			fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"model\":\"%s\",\"status\":\"completed\",\"usage\":{\"input_tokens\":4,\"output_tokens\":1,\"total_tokens\":5}}}\n\n", body["model"])
			return
		}
		if stream, _ := body["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, word := range []string{"Hel", "lo"} {
				fmt.Fprintf(w, "data: {\"id\":\"c1\",\"model\":\"%s\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"%s\"}}]}\n\n", body["model"], word)
			}
			fmt.Fprintf(w, "data: {\"id\":\"c1\",\"model\":\"%s\",\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":2}}\n\n", body["model"])
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"c2","model":"%s","choices":[{"index":0,"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":5,"completion_tokens":1}}`, body["model"])
	}))
	t.Cleanup(srv.Close)
	return srv, received
}

func TestChat_ResponseCarriesRatelimitHeadersOnlyWhenKeyIsLimited(t *testing.T) {
	upstream, _ := fakeOllama(t)
	h, _, _ := testGateway(t)
	api := apiClient{t: t, h: h}
	api.ok("POST", "/model/new", map[string]any{"model_name": "m1", "litellm_params": map[string]any{"model": "ollama/x", "api_base": upstream.URL}})
	limited := api.ok("POST", "/key/generate", map[string]any{"rpm_limit": 5})["key"].(string)
	free := api.ok("POST", "/key/generate", map[string]any{})["key"].(string)

	call := func(key string) http.Header {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m1","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		return rec.Header()
	}
	header := call(limited)
	if header.Get("x-ratelimit-api_key-limit-requests") != "5" || header.Get("x-ratelimit-api_key-remaining-requests") != "4" {
		t.Errorf("한도 있는 키의 헤더 = %v", header)
	}
	for name := range call(free) {
		if strings.HasPrefix(strings.ToLower(name), "x-ratelimit") {
			t.Errorf("한도 없는 키 응답에 %s 가 실렸다", name)
		}
	}
}

func TestChat_RelaysStreamRecordsUsageAndHidesUnrequestedUsageChunk(t *testing.T) {
	upstream, received := fakeOllama(t)
	h, _, pool := testGateway(t)
	api := apiClient{t: t, h: h}

	api.ok("POST", "/model/new", map[string]any{"model_name": "chat-small",
		"litellm_params": map[string]any{"model": "ollama/tiny:1b", "api_base": upstream.URL},
		"model_info":     map[string]any{"input_cost_per_token": 0.001, "output_cost_per_token": 0.002}})
	key := api.ok("POST", "/key/generate", map[string]any{"models": []string{"chat-small"}})["key"].(string)

	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"chat-small","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	body := rec.Body.String()
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "text/event-stream" || rec.Header().Get("x-litellm-call-id") == "" {
		t.Fatalf("%d %v\n%s", rec.Code, rec.Header(), body)
	}
	if strings.Contains(body, "tiny:1b") || !strings.Contains(body, `"model":"chat-small"`) {
		t.Errorf("응답 model 을 요청 이름으로 되돌리지 않았다:\n%s", body)
	}
	if strings.Contains(body, "usage") {
		t.Errorf("클라이언트가 켜지 않은 usage 청크가 나갔다:\n%s", body)
	}
	if !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Errorf("[DONE] 이 없다:\n%s", body)
	}
	sent := received.all()[0]
	if sent["model"] != "tiny:1b" || sent["stream_options"].(map[string]any)["include_usage"] != true {
		t.Errorf("업스트림 요청 = %v (모델 태그, include_usage 주입)", sent)
	}

	// 배치가 쓰일 때까지 기다린다(시험의 배치 주기는 20ms)
	var prompt, completion int
	var costValue float64
	var source, status string
	eventually(func() bool {
		return pool.QueryRow(t.Context(), "SELECT prompt_tokens, completion_tokens, cost::float8, usage_source, status FROM request_log").Scan(&prompt, &completion, &costValue, &source, &status) == nil
	})
	if prompt != 7 || completion != 2 || source != "provider" || status != "success" {
		t.Errorf("request_log = %d %d %s %s", prompt, completion, source, status)
	}
	if want := 7*0.001 + 2*0.002; fmt.Sprintf("%.6f", costValue) != fmt.Sprintf("%.6f", want) {
		t.Errorf("cost = %v, 기대 %v", costValue, want)
	}
	info := api.ok("GET", "/key/info?key="+key, nil)["info"].(map[string]any)
	if fmt.Sprintf("%.6f", info["spend"]) != fmt.Sprintf("%.6f", 7*0.001+2*0.002) {
		t.Errorf("키 spend = %v", info["spend"])
	}
}

func TestChat_NonStreamRewritesModelAndKeepsUsage(t *testing.T) {
	upstream, _ := fakeOllama(t)
	api := newAPI(t)
	api.ok("POST", "/model/new", map[string]any{"model_name": "chat-small", "litellm_params": map[string]any{"model": "ollama/tiny:1b", "api_base": upstream.URL}})

	status, body := api.do("POST", "/v1/chat/completions", map[string]any{"model": "chat-small", "messages": []any{map[string]any{"role": "user", "content": "x"}}})
	obj := body.(map[string]any)
	if status != 200 || obj["model"] != "chat-small" || obj["usage"] == nil {
		t.Errorf("%d %v", status, obj)
	}
}

func TestChat_UnknownModelAndUnreachableUpstream(t *testing.T) {
	api := newAPI(t)
	status, body := api.do("POST", "/v1/chat/completions", map[string]any{"model": "nope", "messages": []any{}})
	if status != 400 || !strings.Contains(errField(body, "message").(string), "Invalid model name passed in model=nope") {
		t.Errorf("없는 모델: %d %v", status, body)
	}

	api.ok("POST", "/model/new", map[string]any{"model_name": "down", "litellm_params": map[string]any{"model": "ollama/x", "api_base": "http://127.0.0.1:1"}})
	status, body = api.do("POST", "/v1/chat/completions", map[string]any{"model": "down", "messages": []any{}})
	if status != 503 {
		t.Errorf("닿지 않는 업스트림: %d %v", status, body)
	}
}

func TestModels_ShowsOnlyAllowedModelsAndGroupInfo(t *testing.T) {
	api := newAPI(t)
	for _, name := range []string{"a", "b"} {
		api.ok("POST", "/model/new", map[string]any{"model_name": name, "litellm_params": map[string]any{"model": "ollama/" + name, "api_base": "http://127.0.0.1:1"},
			"model_info": map[string]any{"max_input_tokens": 8192, "max_output_tokens": 1024}})
	}
	key := api.ok("POST", "/key/generate", map[string]any{"models": []string{"b"}})["key"].(string)

	req := httptest.NewRequest("GET", "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	api.h.ServeHTTP(rec, req)
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"id":"b"`)) || bytes.Contains(rec.Body.Bytes(), []byte(`"id":"a"`)) {
		t.Errorf("/v1/models = %s", rec.Body.String())
	}

	info := api.ok("GET", "/model_group/info", nil)["data"].([]any)
	if len(info) != 2 || info[0].(map[string]any)["max_input_tokens"] != 8192.0 {
		t.Errorf("/model_group/info = %v", info)
	}
}

// 데스크탑은 Thinking 모델이 받는 추론 강도를 /model_group/info 의 supported_reasoning_efforts 로 읽는다.
// 관리자는 litellm 처럼 model_info.reasoning_effort_levels 로 정한다
func TestModelGroupInfo_SupportedReasoningEffortsFromModelInfo(t *testing.T) {
	api := newAPI(t)
	api.ok("POST", "/model/new", map[string]any{"model_name": "think", "litellm_params": map[string]any{"model": "ollama/think", "api_base": "http://127.0.0.1:1"},
		"model_info": map[string]any{"supports_reasoning": true, "reasoning_effort_levels": []string{"xhigh", "low"}}})
	api.ok("POST", "/model/new", map[string]any{"model_name": "plain", "litellm_params": map[string]any{"model": "ollama/plain", "api_base": "http://127.0.0.1:1"}})

	rows := map[string]map[string]any{}
	for _, r := range api.ok("GET", "/model_group/info", nil)["data"].([]any) {
		row := r.(map[string]any)
		rows[row["model_group"].(string)] = row
	}
	if got := fmt.Sprint(rows["think"]["supported_reasoning_efforts"]); got != "[low xhigh]" {
		t.Errorf("think = %s", got)
	}
	// 추론을 끈 모델은 litellm 의 supports_reasoning=false 처럼 빈 목록이다
	if efforts, _ := rows["plain"]["supported_reasoning_efforts"].([]any); efforts == nil || len(efforts) != 0 {
		t.Errorf("plain = %v", rows["plain"]["supported_reasoning_efforts"])
	}
	// 관리 응답에는 정한 값이 그대로 남아 다시 수정할 수 있다
	models := api.ok("GET", "/v2/model/info", nil)["data"].([]any)
	for _, m := range models {
		if mm := m.(map[string]any); mm["model_name"] == "think" {
			if got := fmt.Sprint(mm["model_info"].(map[string]any)["reasoning_effort_levels"]); got != "[xhigh low]" {
				t.Errorf("관리 응답 reasoning_effort_levels = %s", got)
			}
		}
	}
}

// litellm 처럼 목록과 단건이 같은 모델 객체(mode·가장 넓은 토큰 한도)를 주고, 단건만 owned_by 가 프로바이더다
func TestModels_ObjectCarriesModeAndWidestLimitsAndSingleLookup(t *testing.T) {
	api := newAPI(t)
	for _, maxInput := range []int{4096, 32768} {
		api.ok("POST", "/model/new", map[string]any{"model_name": "chat", "litellm_params": map[string]any{"model": "ollama/c", "api_base": "http://127.0.0.1:1"},
			"model_info": map[string]any{"max_input_tokens": maxInput, "mode": "chat"}})
	}
	api.ok("POST", "/model/new", map[string]any{"model_name": "plain", "litellm_params": map[string]any{"model": "ollama/p", "api_base": "http://127.0.0.1:1"}})
	key := api.ok("POST", "/key/generate", map[string]any{"models": []string{"chat"}})["key"].(string)
	get := func(path, bearer string) (int, map[string]any) {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		api.h.ServeHTTP(rec, req)
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: JSON 이 아니다: %s", path, rec.Body.String())
		}
		return rec.Code, body
	}

	_, list := get("/v1/models", testMasterKey)
	byID := map[string]map[string]any{}
	for _, row := range list["data"].([]any) {
		byID[row.(map[string]any)["id"].(string)] = row.(map[string]any)
	}
	if c := byID["chat"]; c["mode"] != "chat" || c["max_input_tokens"] != 32768.0 || c["owned_by"] != "openai" {
		t.Errorf("목록의 chat = %v", c)
	}
	if p := byID["plain"]; p["mode"] != nil || p["max_input_tokens"] != nil || p["max_output_tokens"] != nil {
		t.Errorf("정하지 않은 칸은 빠져야 한다: %v", p)
	}

	status, one := get("/v1/models/chat", key)
	if status != 200 || one["id"] != "chat" || one["object"] != "model" || one["owned_by"] != "ollama" || one["max_input_tokens"] != 32768.0 {
		t.Errorf("/v1/models/chat = %d %v", status, one)
	}
	if status, _ := get("/models/chat", key); status != 200 {
		t.Errorf("/models/chat = %d", status)
	}
	for _, id := range []string{"plain", "missing"} {
		status, body := get("/v1/models/"+id, key)
		if status != 404 || body["detail"] != "The model `"+id+"` does not exist or is not accessible" {
			t.Errorf("/v1/models/%s = %d %v", id, status, body)
		}
	}
}

func TestResponsesAndEmbeddings_RelayAndRecordUsage(t *testing.T) {
	upstream, received := fakeOllama(t)
	h, _, pool := testGateway(t)
	api := apiClient{t: t, h: h}
	api.ok("POST", "/model/new", map[string]any{"model_name": "m", "litellm_params": map[string]any{"model": "ollama/tiny:1b", "api_base": upstream.URL}})

	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"m","input":"hi","stream":true}`))
	req.Header.Set("Authorization", "Bearer "+testMasterKey)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != 200 || strings.Contains(body, "tiny:1b") || !strings.Contains(body, "event: response.completed") || !strings.Contains(body, `"model":"m"`) {
		t.Fatalf("responses 스트림: %d\n%s", rec.Code, body)
	}
	if _, injected := received.all()[0]["stream_options"]; injected {
		t.Errorf("Responses 에는 stream_options 를 넣지 않는다: %v", received.all()[0])
	}

	status, emb := api.do("POST", "/v1/embeddings", map[string]any{"model": "m", "input": "hello"})
	if status != 200 || emb.(map[string]any)["model"] != "m" {
		t.Errorf("embeddings: %d %v", status, emb)
	}

	got := map[string][2]int{}
	eventually(func() bool {
		rows, err := pool.Query(t.Context(), "SELECT request_id, prompt_tokens, completion_tokens FROM request_log")
		if err == nil {
			for rows.Next() {
				var id string
				var p, c int
				_ = rows.Scan(&id, &p, &c)
				got[id] = [2]int{p, c}
			}
			rows.Close()
		}
		return len(got) >= 2
	})
	want := map[[2]int]bool{{4, 1}: true, {3, 0}: true}
	for _, v := range got {
		delete(want, v)
	}
	if len(want) != 0 {
		t.Errorf("사용량(responses 4+1, embeddings 3+0) = %v", got)
	}
}
