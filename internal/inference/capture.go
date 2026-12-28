package inference

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"llm-gateway/internal/core"
	"llm-gateway/internal/limits"
)

// 요청·응답 본문 저장(설정에서 켰을 때만). 저장하는 것은 게이트웨이 경계를 지난 모습이다:
// 요청은 가드레일이 가린 뒤 업스트림에 보낸 본문(모델 이름은 클라이언트가 부른 이름), 응답은 클라이언트가 받은 본문이다.
// 문자열은 litellm 과 같이 2048자를 넘으면 앞 35%·뒤 65% 만 남기고 가운데를 표시와 함께 줄인다(DB 를 지키는 장치)

const (
	// maxStoredString 은 litellm MAX_STRING_LENGTH_PROMPT_IN_DB 의 기본값이다
	maxStoredString = 2048
	clipHead        = maxStoredString * 35 / 100
	clipTail        = maxStoredString * 65 / 100
	// truncatedMarker 는 대시보드가 "잘렸다"는 표시를 띄울 때 찾는 글자다(litellm LITELLM_TRUNCATED_PAYLOAD_FIELD)
	truncatedMarker = "litellm_truncated"
)

// clippedText 는 길이와 상관없이 앞 clipHead 자와 뒤 maxStoredString-clipHead 자만 들고 있는 글이다.
// 스트림 응답을 이어 붙일 때 메모리가 응답 길이만큼 늘지 않게 한다
type clippedText struct {
	head  []rune
	tail  []rune
	total int
}

func (c *clippedText) add(s string) {
	for _, r := range s {
		c.total++
		if len(c.head) < clipHead {
			c.head = append(c.head, r)
			continue
		}
		c.tail = append(c.tail, r)
		if keep := maxStoredString - clipHead; len(c.tail) > 2*keep {
			c.tail = append(c.tail[:0], c.tail[len(c.tail)-keep:]...)
		}
	}
}

func (c *clippedText) String() string {
	if c.total <= maxStoredString {
		return string(c.head) + string(c.tail)
	}
	tail := c.tail[len(c.tail)-clipTail:]
	skipped := c.total - clipHead - clipTail
	return fmt.Sprintf("%s... (%s skipped %d chars. Truncated by the gateway before storing in the DB.) ...%s", string(c.head), truncatedMarker, skipped, string(tail))
}

func clipString(s string) string {
	var c clippedText
	c.add(s)
	return c.String()
}

// clipStrings 는 JSON 값의 모든 문자열을 줄인 사본이다(원본 맵·배열은 고치지 않는다)
func clipStrings(v any) any {
	switch t := v.(type) {
	case string:
		return clipString(t)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, item := range t {
			out[k] = clipStrings(item)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = clipStrings(item)
		}
		return out
	}
	return v
}

// isSecretField 는 요청 본문 맨 위에서 지울 칸이다. 일부 SDK 가 본문에 업스트림 키를 실어 보낸다.
// 대화 내용 안(메시지·도구 정의)은 사용자의 글이라 이름만 보고 지우지 않는다
func isSecretField(name string) bool {
	lower := strings.ToLower(name)
	return slices.Contains([]string{"api_key", "authorization", "extra_headers"}, lower) ||
		strings.HasSuffix(lower, "_api_key") || strings.Contains(lower, "secret") || strings.Contains(lower, "password")
}

// bodyCapture 는 요청 하나의 본문을 모은다. 본문 저장이 꺼져 있으면 만들지 않는다(exchange.capture 가 nil)
type bodyCapture struct {
	api      upstreamAPI
	request  json.RawMessage
	messages json.RawMessage
	response json.RawMessage
	stream   *streamAssembly
}

// newBodyCapture 는 업스트림에 보낼 본문을 지금 모습대로 떠 둔다. 이후 중계가 body 를 고쳐도(stream_options) 바뀌지 않는다
func newBodyCapture(api upstreamAPI, body map[string]any, requested string) *bodyCapture {
	request := make(map[string]any, len(body))
	for k, v := range body {
		if !isSecretField(k) {
			request[k] = v
		}
	}
	request["model"] = requested
	c := &bodyCapture{api: api, request: marshalOrEmpty(clipStrings(request))}
	switch {
	case body["messages"] != nil:
		c.messages = marshalOrEmpty(clipStrings(body["messages"]))
	case body["input"] != nil:
		c.messages = marshalOrEmpty(clipStrings(body["input"]))
	}
	return c
}

// setResponse 는 클라이언트에 보낸 스트림이 아닌 응답이다(성공·업스트림 오류 모두)
func (c *bodyCapture) setResponse(data []byte) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var v any
	if err := decoder.Decode(&v); err != nil {
		c.response = marshalOrEmpty(clipString(string(data)))
		return
	}
	if c.api == apiEmbeddings {
		v = withoutVectors(v)
	}
	c.response = marshalOrEmpty(clipStrings(v))
}

// setError 는 게이트웨이가 응답 대신 돌려준 오류다(가드레일이 막은 응답). 막힌 내용은 남기지 않는다.
// 스트림 도중에 막혔으면 그때까지 받은 청크도 버린다
func (c *bodyCapture) setError(e core.ProxyError) {
	c.response = marshalOrEmpty(map[string]any{"error": map[string]any{"message": e.Message, "type": e.Type, "code": fmt.Sprint(e.Status)}})
	c.stream = nil
}

// addChunk 는 스트림 이벤트 하나(data: 뒤의 JSON)다
func (c *bodyCapture) addChunk(payload []byte) {
	if c.stream == nil {
		c.stream = &streamAssembly{choices: map[int]*choiceText{}}
	}
	c.stream.add(payload)
}

// finish 는 저장할 본문이다. model 은 클라이언트가 부른 이름이다
func (c *bodyCapture) finish(model string) *limits.RequestBody {
	response := c.response
	if c.stream != nil {
		response = marshalOrEmpty(c.stream.result(model, c.api))
	}
	return &limits.RequestBody{Messages: c.messages, Response: response, ProxyServerRequest: c.request}
}

// withoutVectors 는 임베딩 응답에서 벡터를 뺀다. 숫자 수천 개가 요청마다 쌓이면 표가 금방 커지고 조사에 쓸모가 없다
func withoutVectors(v any) any {
	obj, ok := v.(map[string]any)
	if !ok {
		return v
	}
	items, _ := obj["data"].([]any)
	for _, item := range items {
		if entry, ok := item.(map[string]any); ok {
			if vector, ok := entry["embedding"].([]any); ok {
				entry["embedding"] = fmt.Sprintf("(%d values not stored)", len(vector))
			}
		}
	}
	return obj
}

func marshalOrEmpty(v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("{}")
	}
	return data
}

// streamAssembly 는 스트림 응답을 스트림이 아닌 응답 모양으로 다시 모은다(litellm 이 저장하는 모양과 같다).
// Chat Completions 는 choice 별로 delta 를 이어 붙이고, Responses 는 마지막 response.completed 의 response 를 쓴다.
// Anthropic Messages 는 글 조각을 이어 붙인 text 하나로 모은다(생각·도구 호출 조각은 남기지 않는다)
type streamAssembly struct {
	head      map[string]any // 첫 청크의 id·created·system_fingerprint
	choices   map[int]*choiceText
	usage     any
	completed any         // Responses 의 최종 response 객체
	partial   clippedText // Responses 가 끝나기 전에 끊겼을 때의 글, Anthropic Messages 의 글
}

type choiceText struct {
	role      string
	text      map[string]*clippedText // content·reasoning_content·reasoning·refusal
	toolCalls map[int]*toolCallText
	finish    any
}

type toolCallText struct {
	id, kind, name string
	arguments      clippedText
}

// textDeltaFields 는 이어 붙이는 delta 칸이다. Ollama 는 생각 과정을 reasoning 에, vLLM 은 reasoning_content 에 싣는다
var textDeltaFields = []string{"content", "reasoning_content", "reasoning", "refusal"}

func (s *streamAssembly) add(payload []byte) {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	var event map[string]any
	if decoder.Decode(&event) != nil {
		return
	}
	if response, ok := event["response"].(map[string]any); ok {
		if kind, _ := event["type"].(string); kind == "response.completed" || kind == "response.incomplete" || kind == "response.failed" {
			s.completed = response
		}
		return
	}
	// Anthropic Messages 는 글 조각이 content_block_delta 의 delta.text 로 온다. usage 는 아래에서 message_delta 의 것을 받는다
	if kind, _ := event["type"].(string); kind == "content_block_delta" {
		delta, _ := event["delta"].(map[string]any)
		text, _ := delta["text"].(string)
		s.partial.add(text)
		return
	}
	if kind, _ := event["type"].(string); kind == "response.output_text.delta" {
		delta, _ := event["delta"].(string)
		s.partial.add(delta)
		return
	}
	if s.head == nil {
		s.head = map[string]any{"id": event["id"], "created": event["created"], "system_fingerprint": event["system_fingerprint"]}
	}
	if usage, ok := event["usage"]; ok && usage != nil {
		s.usage = usage
	}
	choices, _ := event["choices"].([]any)
	for _, raw := range choices {
		s.addChoice(raw)
	}
}

func (s *streamAssembly) addChoice(raw any) {
	choice, _ := raw.(map[string]any)
	index := intOf(choice["index"])
	acc := s.choices[index]
	if acc == nil {
		acc = &choiceText{text: map[string]*clippedText{}, toolCalls: map[int]*toolCallText{}}
		s.choices[index] = acc
	}
	if reason := choice["finish_reason"]; reason != nil {
		acc.finish = reason
	}
	delta, _ := choice["delta"].(map[string]any)
	if role, ok := delta["role"].(string); ok {
		acc.role = role
	}
	for _, field := range textDeltaFields {
		if text, ok := delta[field].(string); ok {
			if acc.text[field] == nil {
				acc.text[field] = &clippedText{}
			}
			acc.text[field].add(text)
		}
	}
	calls, _ := delta["tool_calls"].([]any)
	for _, rawCall := range calls {
		call, _ := rawCall.(map[string]any)
		i := intOf(call["index"])
		tc := acc.toolCalls[i]
		if tc == nil {
			tc = &toolCallText{}
			acc.toolCalls[i] = tc
		}
		if id, ok := call["id"].(string); ok {
			tc.id = id
		}
		if kind, ok := call["type"].(string); ok {
			tc.kind = kind
		}
		function, _ := call["function"].(map[string]any)
		if name, ok := function["name"].(string); ok {
			tc.name += name
		}
		if args, ok := function["arguments"].(string); ok {
			tc.arguments.add(args)
		}
	}
}

func (s *streamAssembly) result(model string, api upstreamAPI) any {
	if api == apiMessages {
		out := map[string]any{"type": "message", "role": "assistant", "model": model,
			"content": []any{map[string]any{"type": "text", "text": s.partial.String()}}}
		if s.usage != nil {
			out["usage"] = s.usage
		}
		return out
	}
	if api == apiResponses {
		if s.completed != nil {
			completed := clipStrings(s.completed).(map[string]any)
			completed["model"] = model
			return completed
		}
		return map[string]any{"object": "response", "model": model, "status": "incomplete", "output_text": s.partial.String()}
	}
	out := map[string]any{"object": "chat.completion", "model": model, "choices": s.choiceList()}
	for k, v := range s.head {
		if v != nil {
			out[k] = v
		}
	}
	if s.usage != nil {
		out["usage"] = s.usage
	}
	return out
}

func (s *streamAssembly) choiceList() []any {
	indexes := make([]int, 0, len(s.choices))
	for i := range s.choices {
		indexes = append(indexes, i)
	}
	slices.Sort(indexes)
	list := make([]any, 0, len(indexes))
	for _, i := range indexes {
		acc := s.choices[i]
		role := acc.role
		if role == "" {
			role = "assistant"
		}
		message := map[string]any{"role": role}
		for field, text := range acc.text {
			message[field] = text.String()
		}
		if calls := acc.toolCallList(); len(calls) > 0 {
			message["tool_calls"] = calls
		}
		list = append(list, map[string]any{"index": i, "message": message, "finish_reason": acc.finish})
	}
	return list
}

func (c *choiceText) toolCallList() []any {
	indexes := make([]int, 0, len(c.toolCalls))
	for i := range c.toolCalls {
		indexes = append(indexes, i)
	}
	slices.Sort(indexes)
	calls := make([]any, 0, len(indexes))
	for _, i := range indexes {
		tc := c.toolCalls[i]
		kind := tc.kind
		if kind == "" {
			kind = "function"
		}
		calls = append(calls, map[string]any{"id": tc.id, "type": kind, "function": map[string]any{"name": tc.name, "arguments": tc.arguments.String()}})
	}
	return calls
}

// intOf 는 UseNumber 로 읽은 JSON 숫자(index)다. 없거나 숫자가 아니면 0 이다
func intOf(v any) int {
	n, ok := v.(json.Number)
	if !ok {
		return 0
	}
	i, err := n.Int64()
	if err != nil {
		return 0
	}
	return int(i)
}
