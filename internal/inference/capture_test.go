package inference

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

// 본문 저장: 문자열 줄이기(litellm 과 같은 2048자 규칙), 비밀 칸 빼기, 스트림을 한 응답으로 다시 모으기

func TestClip_KeepsShortTextAndCutsTheMiddleOfLongText(t *testing.T) {
	exact := strings.Repeat("가", maxStoredString)
	if got := clipString(exact); got != exact {
		t.Errorf("2048자는 그대로여야 한다: %d자", utf8.RuneCountInString(got))
	}
	long := "시작" + strings.Repeat("가", 5000) + "끝"
	got := clipString(long)
	if !strings.HasPrefix(got, "시작") || !strings.HasSuffix(got, "끝") || !strings.Contains(got, truncatedMarker+" skipped 2956 chars") || !utf8.ValidString(got) {
		t.Errorf("긴 글 = %q…%q", got[:40], got[len(got)-40:])
	}

	// 스트림처럼 조각으로 이어 붙여도 한 번에 줄인 것과 같다
	var pieces clippedText
	for _, r := range long {
		pieces.add(string(r))
	}
	if pieces.String() != got {
		t.Error("조각으로 모은 결과가 한 번에 줄인 결과와 다르다")
	}
}

func TestCapture_RequestDropsSecretsAndKeepsClientShape(t *testing.T) {
	body := map[string]any{"model": "upstream-name", "api_key": "sk-x", "user_api_key": "sk-y", "client_secret": "z",
		"messages": []any{map[string]any{"role": "user", "content": "hi", "api_key": "대화 안의 글은 그대로"}}}
	c := newBodyCapture(apiChat, body, "m1")
	requestUsageChunk(body, apiChat, true) // 뜬 뒤에 중계가 body 를 고쳐도 저장본은 바뀌지 않는다
	var request map[string]any
	_ = json.Unmarshal(c.request, &request)
	for _, k := range []string{"api_key", "user_api_key", "client_secret", "stream_options"} {
		if _, ok := request[k]; ok {
			t.Errorf("%s 가 남았다: %v", k, request)
		}
	}
	if request["model"] != "m1" || !strings.Contains(string(c.messages), "대화 안의 글은 그대로") {
		t.Errorf("요청 = %s / %s", c.request, c.messages)
	}
	if body["api_key"] != "sk-x" {
		t.Error("저장본을 만들며 원래 body 를 고쳤다")
	}
}

func TestCapture_EmbeddingVectorsAreNotStored(t *testing.T) {
	c := newBodyCapture(apiEmbeddings, map[string]any{"model": "e", "input": "글"}, "e1")
	c.setResponse([]byte(`{"data":[{"index":0,"embedding":[0.1,0.2,0.3]}],"usage":{"prompt_tokens":1}}`))
	got := c.finish("e1")
	if !strings.Contains(string(got.Response), "(3 values not stored)") || strings.Contains(string(got.Response), "0.2") || string(got.Messages) != `"글"` {
		t.Errorf("임베딩 = %s / %s", got.Response, got.Messages)
	}
}

func TestCapture_ChatStreamIsReassembled(t *testing.T) {
	c := newBodyCapture(apiChat, map[string]any{"model": "x", "messages": []any{}}, "m1")
	for _, chunk := range []string{
		`{"id":"c1","created":1,"choices":[{"index":0,"delta":{"role":"assistant","reasoning":"생각"}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"content":"안녕"}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"content":"하세요"}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"search","arguments":"{\"q\":"}}]}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"규정\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`{"id":"c1","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":4}}`,
	} {
		c.addChunk([]byte(chunk))
	}
	var got struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Role      string `json:"role"`
				Content   string `json:"content"`
				Reasoning string `json:"reasoning"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct{ Name, Arguments string }
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage map[string]int `json:"usage"`
	}
	raw := c.finish("m1").Response
	if err := json.Unmarshal(raw, &got); err != nil || len(got.Choices) != 1 {
		t.Fatalf("응답 = %s %v", raw, err)
	}
	m := got.Choices[0].Message
	if got.ID != "c1" || got.Model != "m1" || m.Role != "assistant" || m.Content != "안녕하세요" || m.Reasoning != "생각" ||
		len(m.ToolCalls) != 1 || m.ToolCalls[0].ID != "call_1" || m.ToolCalls[0].Function.Name != "search" || m.ToolCalls[0].Function.Arguments != `{"q":"규정"}` ||
		got.Choices[0].FinishReason != "tool_calls" || got.Usage["completion_tokens"] != 4 {
		t.Errorf("다시 모은 응답 = %s", raw)
	}
}

func TestCapture_ResponsesStreamUsesCompletedResponseOrPartialText(t *testing.T) {
	done := newBodyCapture(apiResponses, map[string]any{"model": "x", "input": "hi"}, "m1")
	done.addChunk([]byte(`{"type":"response.output_text.delta","delta":"Hi"}`))
	done.addChunk([]byte(`{"type":"response.completed","response":{"id":"r1","model":"x","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"Hi"}]}]}}`))
	if raw := string(done.finish("m1").Response); !strings.Contains(raw, `"status":"completed"`) || !strings.Contains(raw, `"model":"m1"`) || !strings.Contains(raw, `"text":"Hi"`) {
		t.Errorf("끝난 응답 = %s", raw)
	}

	cut := newBodyCapture(apiResponses, map[string]any{"model": "x", "input": "hi"}, "m1")
	cut.addChunk([]byte(`{"type":"response.created","response":{"id":"r2","status":"in_progress"}}`))
	cut.addChunk([]byte(`{"type":"response.output_text.delta","delta":"Hel"}`))
	cut.addChunk([]byte(`{"type":"response.output_text.delta","delta":"lo"}`))
	if raw := string(cut.finish("m1").Response); !strings.Contains(raw, `"status":"incomplete"`) || !strings.Contains(raw, `"output_text":"Hello"`) {
		t.Errorf("끊긴 응답 = %s", raw)
	}
}
