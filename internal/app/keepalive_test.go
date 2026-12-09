package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// SSE keepalive(설계 4.4): 간격을 정하면 업스트림이 첫 응답을 주기 전까지 ": ping" 주석으로 연결을 살린다. 기본은 끈다(litellm 과 같다)

// slowUpstream 은 delay 동안 아무것도 보내지 않은 뒤 next 로 넘긴다(첫 토큰을 오래 생각하는 로컬 모델)
func slowUpstream(t *testing.T, delay time.Duration, next http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(delay):
		}
		next.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// proxyTo 는 받은 요청을 target 으로 그대로 넘긴다
func proxyTo(target *httptest.Server) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, target.URL+r.URL.Path, r.Body)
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
	})
}

func chatStream(api apiClient, stream bool) *httptest.ResponseRecorder {
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":false}`
	if stream {
		body = strings.Replace(body, `"stream":false`, `"stream":true`, 1)
	}
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testMasterKey)
	rec := httptest.NewRecorder()
	api.h.ServeHTTP(rec, req)
	return rec
}

func TestKeepalive_PingsWhileUpstreamIsSilentOnlyWhenEnabled(t *testing.T) {
	h, _, _ := testGateway(t)
	api := apiClient{t: t, h: h}
	ok, _ := fakeOllama(t)
	addRoutedDeployment(api, "m", slowUpstream(t, 300*time.Millisecond, proxyTo(ok)).URL, nil)

	// 기본은 꺼짐: 업스트림이 늦어도 아무것도 먼저 보내지 않는다
	if rec := chatStream(api, true); rec.Code != 200 || strings.Contains(rec.Body.String(), ": ping") {
		t.Fatalf("기본값에서 ping 을 보냈다: %d %q", rec.Code, rec.Body)
	}

	routerUpdate(t, api, map[string]any{"sse_keepalive_ping_interval_seconds": 0.05})
	rec := chatStream(api, true)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.HasPrefix(body, ": ping\n\n") || !strings.Contains(body, `"content":"Hel"`) || !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Fatalf("keepalive 스트림 = %d %q", rec.Code, body)
	}
	if rec.Header().Get("Content-Type") != "text/event-stream" || rec.Header().Get("x-litellm-call-id") == "" {
		t.Errorf("먼저 연 응답의 헤더 = %v", rec.Header())
	}

	// 스트림이 아닌 요청은 JSON 응답 그대로다
	if rec := chatStream(api, false); rec.Code != 200 || strings.Contains(rec.Body.String(), "ping") || !strings.HasPrefix(rec.Body.String(), "{") {
		t.Errorf("스트림이 아닌 요청 = %d %q", rec.Code, rec.Body)
	}

	settings := api.ok("GET", "/get/config/callbacks", nil)["router_settings"].(map[string]any)
	if settings["sse_keepalive_ping_interval_seconds"] != 0.05 {
		t.Errorf("router_settings = %v", settings)
	}
	if status, _ := api.do("POST", "/config/update", map[string]any{"router_settings": map[string]any{"sse_keepalive_ping_interval_seconds": -1}}); status != 400 {
		t.Errorf("음수 간격 = %d", status)
	}
}

// 응답을 연 뒤에 난 실패는 HTTP 상태로 알릴 수 없어 litellm 처럼 data 프레임 하나와 [DONE] 으로 보낸다
func TestKeepalive_LateFailureBecomesSSEErrorFrame(t *testing.T) {
	h, _, _ := testGateway(t)
	api := apiClient{t: t, h: h}
	broken, _ := failingUpstream(t, http.StatusInternalServerError)
	addRoutedDeployment(api, "m", slowUpstream(t, 300*time.Millisecond, proxyTo(broken)).URL, nil)
	routerUpdate(t, api, map[string]any{"num_retries": 0, "sse_keepalive_ping_interval_seconds": 0.05})

	rec := chatStream(api, true)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.HasPrefix(body, ": ping\n\n") ||
		!strings.HasSuffix(body, "data: {\"error\":{\"message\":\"upstream says no\",\"type\":\"upstream_error\"}}\n\ndata: [DONE]\n\n") {
		t.Fatalf("늦은 실패 = %d %q", rec.Code, body)
	}
}

// 스트림 도중 청크 사이가 비어도 이벤트 사이에 ping 을 끼운다. 이때 간격은 litellm 처럼 1초 아래로 내려가지 않는다
func TestKeepalive_PingsBetweenChunksAtEventBoundary(t *testing.T) {
	h, _, _ := testGateway(t)
	api := apiClient{t: t, h: h}
	pausing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"model\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hel\"}}]}\n\n"))
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			return
		case <-time.After(1300 * time.Millisecond):
		}
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"model\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"lo\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	t.Cleanup(pausing.Close)
	addRoutedDeployment(api, "m", pausing.URL, nil)
	routerUpdate(t, api, map[string]any{"sse_keepalive_ping_interval_seconds": 0.05})

	rec := chatStream(api, true)
	body := rec.Body.String()
	first, rest, found := strings.Cut(body, ": ping\n\n")
	if rec.Code != 200 || !found || !strings.Contains(first, `"content":"Hel"`) || !strings.HasSuffix(first, "}\n\n") || !strings.Contains(rest, `"content":"lo"`) {
		t.Fatalf("청크 사이 ping = %d %q", rec.Code, body)
	}
	if n := strings.Count(body, ": ping"); n > 2 {
		t.Errorf("1.3초 동안 ping 을 %d번 보냈다(1초 아래로 내려가면 안 된다)", n)
	}
}

// 배포의 keepalive_seconds 가 모두 같으면 전역 값보다 앞선다. 0 은 그 모델에서 끈다
func TestKeepalive_DeploymentValueOverridesGlobal(t *testing.T) {
	h, _, _ := testGateway(t)
	api := apiClient{t: t, h: h}
	ok, _ := fakeOllama(t)
	addRoutedDeployment(api, "m", slowUpstream(t, 300*time.Millisecond, proxyTo(ok)).URL, map[string]any{"keepalive_seconds": 0})
	routerUpdate(t, api, map[string]any{"sse_keepalive_ping_interval_seconds": 0.05})

	if rec := chatStream(api, true); rec.Code != 200 || strings.Contains(rec.Body.String(), ": ping") {
		t.Fatalf("배포가 끈 keepalive 가 켜졌다: %d %q", rec.Code, rec.Body)
	}
}
