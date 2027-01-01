package inference

import (
	"encoding/json"
	"io"
	"math"
	"strings"
	"testing"
)

func usageOf(t *testing.T, raw string) *upstreamUsage {
	t.Helper()
	var u upstreamUsage
	if err := json.Unmarshal([]byte(raw), &u); err != nil {
		t.Fatal(err)
	}
	return &u
}

// API 마다 캐시 토큰이 입력 토큰에 들어 있기도, 빠져 있기도 하다. 어느 쪽이든 prompt 는 전체 입력이어야 한다
func TestUpstreamUsage_PromptIsTheWholeInputInEveryAPI(t *testing.T) {
	cases := []struct {
		name, raw string
		want      tokenCounts
	}{
		{"chat 은 prompt_tokens 가 전체", `{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":80},"completion_tokens_details":{"reasoning_tokens":15}}`,
			tokenCounts{prompt: 100, completion: 20, cacheRead: 80, reasoning: 15}},
		{"내역이 null", `{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":null,"completion_tokens_details":null}`, tokenCounts{prompt: 100, completion: 20}},
		{"responses 는 input_tokens 가 전체", `{"input_tokens":100,"output_tokens":20,"input_tokens_details":{"cached_tokens":80},"output_tokens_details":{"reasoning_tokens":5}}`,
			tokenCounts{prompt: 100, completion: 20, cacheRead: 80, reasoning: 5}},
		{"messages 는 캐시가 input_tokens 밖", `{"input_tokens":12,"output_tokens":20,"cache_read_input_tokens":80,"cache_creation_input_tokens":8,"output_tokens_details":{"thinking_tokens":7}}`,
			tokenCounts{prompt: 100, completion: 20, cacheRead: 80, cacheCreation: 8, reasoning: 7}},
		{"모두 캐시에서 읽은 messages", `{"input_tokens":0,"output_tokens":2,"cache_read_input_tokens":80}`, tokenCounts{prompt: 80, completion: 2, cacheRead: 80}},
		{"두 이름을 같이 주는 업스트림은 두 번 세지 않는다", `{"prompt_tokens":100,"completion_tokens":1,"cache_read_input_tokens":80,"prompt_tokens_details":{"cached_tokens":80}}`,
			tokenCounts{prompt: 100, completion: 1, cacheRead: 80}},
	}
	for _, c := range cases {
		if got := usageOf(t, c.raw).counts(); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

// vLLM 은 message_start 에 캐시를 모르는 전체 입력을, message_delta 에 캐시를 나눈 입력을 싣는다. 둘을 더하면 안 된다
func TestKeepingInput_LaterUsageWithOnlyCachedInputReplacesTheEarlier(t *testing.T) {
	start := usageOf(t, `{"input_tokens":80,"output_tokens":0}`)
	if got := keepingInput(start, usageOf(t, `{"input_tokens":0,"cache_read_input_tokens":80,"output_tokens":3}`)).counts(); got.prompt != 80 || got.cacheRead != 80 {
		t.Errorf("모두 캐시에서 읽은 응답 = %+v", got)
	}
	cachedStart := usageOf(t, `{"input_tokens":5,"cache_read_input_tokens":75,"output_tokens":0}`)
	if got := keepingInput(cachedStart, usageOf(t, `{"output_tokens":3}`)).counts(); got.prompt != 80 || got.cacheRead != 75 || got.completion != 3 {
		t.Errorf("출력만 실은 나중 usage = %+v", got)
	}
}

func TestCost_CacheReadPrice(t *testing.T) {
	counts := tokenCounts{prompt: 100, completion: 10, cacheRead: 80}
	input, output, cached, free := 1.0, 2.0, 0.1, 0.0
	priced := Deployment{InputCostPerToken: &input, OutputCostPerToken: &output}
	if got := cost(priced, counts); got != 120 {
		t.Errorf("캐시 단가가 없으면 입력 단가 = %v, want 120", got)
	}
	priced.CacheReadCostPerToken = &cached
	if got := cost(priced, counts); math.Abs(got-48) > 1e-9 {
		t.Errorf("캐시 단가 = %v, want 48", got)
	}
	priced.CacheReadCostPerToken = &free
	if got := cost(priced, counts); got != 40 {
		t.Errorf("무료 캐시 = %v, want 40", got)
	}
	if got := cost(Deployment{}, counts); got != 0 {
		t.Errorf("단가 없음 = %v", got)
	}
}

func TestEstimatePromptTokens(t *testing.T) {
	message := func(content any) map[string]any {
		return map[string]any{"messages": []any{map[string]any{"role": "user", "content": content}}}
	}
	base := estimatePromptTokens(message(""))
	if got := estimatePromptTokens(message(strings.Repeat("word ", 800))) - base; got < 900 || got > 1100 {
		t.Errorf("영문 4000자 = %d 토큰", got)
	}
	if got := estimatePromptTokens(message(strings.Repeat("안녕하세요", 300))) - base; got < 900 || got > 1100 {
		t.Errorf("한글 1500자 = %d 토큰", got)
	}
	base64 := strings.Repeat("QUJD", 100_000)
	for name, content := range map[string]any{
		"OpenAI 그림":    []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + base64}}},
		"Anthropic 그림": []any{map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": base64}}},
		"소리":           []any{map[string]any{"type": "input_audio", "input_audio": map[string]any{"format": "wav", "data": base64}}},
	} {
		if got := estimatePromptTokens(message(content)) - base; got < attachmentTokens || got > attachmentTokens+50 {
			t.Errorf("%s = %d 토큰", name, got)
		}
	}
	withTools := message("")
	withTools["tools"] = []any{map[string]any{"name": "search", "description": strings.Repeat("word ", 80)}}
	if got := estimatePromptTokens(withTools) - base; got < 90 {
		t.Errorf("도구 정의 = %d 토큰", got)
	}
}

// 끊긴 스트림은 입력과 출력을 모두 어림한다. 업스트림이 준 수가 있으면 그것을 쓴다
func TestCountTokens_EstimatesOnlyWhatTheUpstreamDidNotReport(t *testing.T) {
	request := map[string]any{"messages": []any{map[string]any{"role": "user", "content": strings.Repeat("word ", 400)}}}
	count := func(api upstreamAPI, upstream string) (tokenCounts, bool) {
		got := relayed(t, api, request, upstream, io.ErrUnexpectedEOF)
		got.exchange.request = request
		return got.exchange.countTokens()
	}
	if c, estimated := count(apiChat, chatRole+chatHello+chatHello); !estimated || c.prompt < 400 || c.completion != 2 {
		t.Errorf("끊긴 chat = %+v %v (내용 없는 role 조각은 세지 않는다)", c, estimated)
	}
	if c, estimated := count(apiMessages, messagesStart+messagesDelta); !estimated || c.prompt != 12 || c.completion != 1 {
		t.Errorf("끊긴 messages = %+v %v (입력은 message_start 의 값)", c, estimated)
	}
	if c, estimated := count(apiChat, "data: {\"error\":{\"message\":\"no\"}}\n\n"); estimated || c != (tokenCounts{}) {
		t.Errorf("오류만 온 스트림 = %+v %v (처리하지 않은 요청이다)", c, estimated)
	}
	usage := "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":2}}\n\n"
	if c, estimated := count(apiChat, chatHello+chatStop+usage+chatDone); estimated || c.prompt != 7 || c.completion != 2 {
		t.Errorf("usage 를 받은 chat = %+v %v", c, estimated)
	}
}

// 첫 토큰 시각은 내용이 처음 온 때다. vLLM 이 먼저 보내는 빈 role 조각은 첫 토큰이 아니다
func TestFirstToken_IsTheFirstOutputNotTheRoleChunk(t *testing.T) {
	if got := relayed(t, apiChat, nil, chatRole, io.ErrUnexpectedEOF); got.exchange.firstToken != nil {
		t.Error("빈 role 조각을 첫 토큰으로 셌다")
	}
	reasoning := "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"hmm\"}}]}\n\n"
	for name, c := range map[string]struct {
		api      upstreamAPI
		upstream string
	}{"글": {apiChat, chatRole + chatHello}, "추론": {apiChat, reasoning}, "responses": {apiResponses, responsesStart + responsesDelta}, "messages": {apiMessages, messagesStart + messagesDelta}} {
		if got := relayed(t, c.api, nil, c.upstream, io.ErrUnexpectedEOF); got.exchange.firstToken == nil {
			t.Errorf("%s: 첫 토큰 시각이 없다", name)
		}
	}
}
