package app

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// 우리가 사용량을 받으려고 넣는 stream_options 를 모르는 업스트림: 그 칸만 빼고 한 번 더 보낸다

// strictUpstream 은 stream_options 가 있으면 status 로 거절한다
func strictUpstream(t *testing.T, status int) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, sent := body["stream_options"]; sent {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":{"message":"Unrecognized request argument supplied: stream_options"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"Hi"}}]}`+"\n\n"+`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestStreamOptions_DroppedWhenTheUpstreamRejectsOurs(t *testing.T) {
	for _, status := range []int{400, 422} {
		upstream, hits := strictUpstream(t, status)
		h, _, pool := testGateway(t)
		addRoutedDeployment(apiClient{t: t, h: h}, "m", upstream.URL, nil)
		rec := postWithKey(h, "/v1/chat/completions", testMasterKey, `{"model":"m","stream":true,"messages":[{"role":"user","content":"hello there"}]}`)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"Hi"`) || hits.Load() != 2 || rec.Header().Get("x-litellm-attempted-retries") != "0" {
			t.Errorf("%d: 응답 %d, 호출 %d번\n%s", status, rec.Code, hits.Load(), rec.Body)
		}
		// 사용량을 받지 못하므로 어림해 남긴다
		var source, outcome string
		var prompt, completion int
		eventually(func() bool {
			return pool.QueryRow(t.Context(), "SELECT usage_source, status, prompt_tokens, completion_tokens FROM request_log").Scan(&source, &outcome, &prompt, &completion) == nil
		})
		if source != "estimate" || outcome != "success" || prompt == 0 || completion != 1 {
			t.Errorf("%d: 기록 %s %s %d/%d", status, source, outcome, prompt, completion)
		}
	}
}

// 클라이언트가 스스로 넣었으면 클라이언트가 알아야 할 오류다. 다른 이유의 400 도 다시 보내지 않고 본문을 그대로 준다
func TestStreamOptions_OtherRejectionsPassThrough(t *testing.T) {
	strict, strictHits := strictUpstream(t, 400)
	other, otherHits := failingUpstream(t, 400)
	api := newAPI(t)
	addRoutedDeployment(api, "strict", strict.URL, nil)
	addRoutedDeployment(api, "other", other.URL, nil)
	for _, c := range []struct {
		body, want string
		hits       *atomic.Int64
	}{
		{`{"model":"strict","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`, "Unrecognized request argument", strictHits},
		{`{"model":"other","stream":true,"messages":[{"role":"user","content":"hi"}]}`, "upstream says no", otherHits},
	} {
		rec := postWithKey(api.h, "/v1/chat/completions", testMasterKey, c.body)
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), c.want) || c.hits.Load() != 1 {
			t.Errorf("%s: %d, 호출 %d번\n%s", c.body, rec.Code, c.hits.Load(), rec.Body)
		}
	}
}

// 거절한 배포에서만 뺀다. 그 배포가 실패해 폴백한 모델에는 다시 넣어 사용량을 받는다
func TestStreamOptions_FallbackModelStillGetsThem(t *testing.T) {
	var hits atomic.Int64
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		data, _ := io.ReadAll(r.Body)
		if strings.Contains(string(data), "stream_options") {
			http.Error(w, "unknown field stream_options", 400)
			return
		}
		http.Error(w, "down", 503)
	}))
	t.Cleanup(broken.Close)
	good, received := fakeOllama(t)
	api := newAPI(t)
	addRoutedDeployment(api, "m", broken.URL, nil)
	addRoutedDeployment(api, "backup", good.URL, nil)
	routerUpdate(t, api, map[string]any{"num_retries": 0, "fallbacks": []any{map[string]any{"m": []any{"backup"}}}})
	rec := postWithKey(api.h, "/v1/chat/completions", testMasterKey, `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 || hits.Load() != 2 || received.all()[0]["stream_options"] == nil {
		t.Errorf("%d, 첫 배포 호출 %d번, 폴백이 받은 것 %v", rec.Code, hits.Load(), received.all())
	}
}
