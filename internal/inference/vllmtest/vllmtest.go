// Package vllmtest 는 vLLM 의 응답 모양을 흉내 내는 가짜 모델 서버다. 시험에서만 쓴다.
//
// 모양은 vLLM 소스(main, 3a5cc38a7b0b, 2026-12-31)의 entrypoints 를 읽고 맞췄다: 오류 문구, usage 칸 이름과 나누는 법, 스트림 이벤트 순서.
// 모델은 없다. 글 네 바이트를 토큰 하나로 세고, 답은 정해진 글이다. 접두 캐시는 실제처럼 블록 단위로 적중한다.
// 진짜 vLLM 과 같다는 보장은 아니므로 버전을 올리거나 새 API 를 붙일 때는 실제 서버로도 확인한다.
package vllmtest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/png"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Model 은 이 서버가 띄웠다고 하는 모델이다. 다른 이름으로 부르면 vLLM 처럼 404 다
const Model = "mock-model"

// 마지막 사용자 메시지에 이 글이 있으면 그 상황을 만든다
const (
	Reasons    = "[reason]"    // 답하기 전에 추론한다
	CallsTool  = "[tool]"      // 글 대신 도구를 부른다
	SaysNone   = "[empty]"     // 아무것도 내지 않고 끝낸다
	FailsMid   = "[fail]"      // 스트림 도중 엔진이 실패했다고 알린다
	Dies       = "[die]"       // 스트림 도중 연결을 끊는다
	Hangs      = "[hang]"      // 첫 조각 뒤 클라이언트가 끊을 때까지 멈춘다
	Overloaded = "[overload]"  // 대기열이 가득 차 503 으로 거절한다
	TooLong    = "[too-long]"  // 엔진 단계의 문맥 초과(get_max_tokens)
	TooLongRaw = "[too-long2]" // 엔진 단계의 문맥 초과(input_processor)
)

// Options 는 vLLM 실행 옵션 가운데 응답 모양을 바꾸는 것이다
type Options struct {
	MaxModelLen         int           // --max-model-len. 0 이면 4096
	PromptTokensDetails bool          // --enable-prompt-tokens-details: 캐시 토큰을 알린다
	RequestIDHeaders    bool          // --enable-request-id-headers: X-Request-Id 를 돌려준다
	KeepAlive           time.Duration // --sse-keep-alive-interval: 조용하면 주석 줄을 보낸다
	FirstTokenDelay     time.Duration // 첫 토큰까지의 시간
	Vision              bool          // 이미지를 보는 모델이다. 그림의 색을 답한다
	AutoToolChoice      bool          // --enable-auto-tool-choice: 도구를 주면 부른다
	ReasoningParser     bool          // --reasoning-parser 와 추론 모델: reasoning_effort 가 none 이 아니면 추론한다
}

// Server 는 가짜 vLLM 이다. http.Handler 로 쓴다
type Server struct {
	opts Options
	mux  *http.ServeMux
	ids  atomic.Int64

	mu    sync.Mutex
	cache map[string]bool // 본 적 있는 접두부(블록 경계까지의 글)
}

func New(opts Options) *Server {
	if opts.MaxModelLen == 0 {
		opts.MaxModelLen = 4096
	}
	s := &Server{opts: opts, mux: http.NewServeMux(), cache: map[string]bool{}}
	s.mux.HandleFunc("GET /v1/models", s.models)
	s.mux.HandleFunc("POST /v1/chat/completions", s.chat)
	s.mux.HandleFunc("POST /v1/responses", s.responses)
	s.mux.HandleFunc("POST /v1/messages", s.messages)
	s.mux.HandleFunc("POST /v1/messages/count_tokens", s.countTokens)
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.opts.RequestIDHeaders {
		id := r.Header.Get("X-Request-Id")
		if id == "" {
			id = fmt.Sprintf("%032x", s.ids.Add(1))
		}
		w.Header().Set("X-Request-Id", id)
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) models(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, object{"object": "list", "data": []object{{"id": Model, "object": "model", "owned_by": "vllm", "max_model_len": s.opts.MaxModelLen}}})
}

type object = map[string]any

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(encode(v))
}

func encode(v any) []byte {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err) // 이 패키지가 만든 값뿐이다
	}
	return data
}

// generation 은 요청 하나에 대해 모델이 낸 것이다
type generation struct {
	id, last          string // last 는 마지막 사용자 메시지다(상황을 고른다)
	prompt            int
	cached, created   int
	reasoning, answer []string // 토큰들
	tool              bool
	reason            string // finish_reason
	stream, usage     bool
}

func (g generation) completion() int {
	n := len(g.reasoning) + len(g.answer)
	if g.tool {
		n += toolTokens
	}
	return n
}

func (g generation) wants(directive string) bool { return strings.Contains(g.last, directive) }

const (
	tokenBytes = 4
	blockSize  = 16 // vLLM 의 접두 캐시는 이만큼의 토큰이 모두 같아야 적중한다
	toolTokens = 12
)

// lookup 은 접두 캐시에서 읽은 토큰 수와 새로 쓴 토큰 수다. 마지막 토큰은 늘 다시 계산하므로 전부가 적중하지는 않는다
func (s *Server) lookup(prompt string) (cached, created int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hit := true
	for end := blockSize * tokenBytes; end < len(prompt); end += blockSize * tokenBytes {
		hit = hit && s.cache[prompt[:end]]
		if hit {
			cached += blockSize
		} else {
			created += blockSize
			s.cache[prompt[:end]] = true
		}
	}
	return cached, created
}

// failure 는 vLLM 의 ErrorInfo 다
type failure struct {
	status        int
	kind, message string
	param         any
}

// message 는 세 API 가 함께 쓰는 메시지 모양이다. 내용은 글이거나 조각 목록이다
type message struct {
	Role       string `json:"role"`
	Content    any    `json:"content"`
	ToolCallID string `json:"tool_call_id"`
}

type request struct {
	Model         string          `json:"model"`
	Messages      []message       `json:"messages"`
	System        any             `json:"system"`
	Input         any             `json:"input"`
	Tools         json.RawMessage `json:"tools"`
	MaxTokens     *int            `json:"max_tokens"`
	Temperature   *float64        `json:"temperature"`
	Effort        string          `json:"reasoning_effort"`
	Stream        bool            `json:"stream"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

// generate 는 요청을 검사하고 답을 만든다
func (s *Server) generate(r *http.Request, prefix string) (generation, *failure) {
	var req request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return generation{}, &failure{400, "Bad Request", "[{'type': 'json_invalid', 'loc': ('body', 0), 'msg': 'JSON decode error'}]", nil}
	}
	if req.Model != Model {
		return generation{}, &failure{404, "NotFoundError", fmt.Sprintf("The model `%s` does not exist. Valid aliases: %s.", req.Model, Model), "model"}
	}
	if req.Temperature != nil && *req.Temperature < 0 {
		return generation{}, &failure{400, "BadRequestError", fmt.Sprintf("temperature must be non-negative, got %v.", *req.Temperature), "temperature"}
	}
	if req.Input != nil {
		req.Messages = []message{{Role: "user", Content: req.Input}}
	}
	prompt, last, bad := render(req)
	if bad != nil {
		return generation{}, bad
	}
	g := generation{id: fmt.Sprintf("%s-%d", prefix, s.ids.Add(1)), last: last, prompt: (len(prompt) + tokenBytes - 1) / tokenBytes,
		stream: req.Stream, usage: req.StreamOptions.IncludeUsage}
	if bad := s.reject(g, req.Input != nil); bad != nil {
		return generation{}, bad
	}
	picture, bad := s.features(req)
	if bad != nil {
		return generation{}, bad
	}
	g.cached, g.created = s.lookup(prompt)
	g.compose(req.MaxTokens)
	if s.opts.ReasoningParser && req.Effort != "none" {
		g.reasoning = []string{"Let", " me", " think", "."}
	}
	switch {
	case picture != "":
		g.answer = []string{picture}
	case len(req.Tools) > 0:
		g.tool, g.answer, g.reason = true, nil, "tool_calls"
	}
	return g, nil
}

// features 는 실행 옵션에 달린 기능(추론 강도·도구·이미지)을 검사하고, 그림이 있으면 그 색 이름을 준다.
// 추론하지 않는 모델에도 강도는 통과한다: vLLM 은 이름만 검사하고 챗 템플릿에 넘긴다
func (s *Server) features(req request) (picture string, bad *failure) {
	if req.Effort != "" && !slices.Contains([]string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}, req.Effort) {
		return "", &failure{400, "BadRequestError", "Input should be 'none', 'minimal', 'low', 'medium', 'high', 'xhigh' or 'max'", "reasoning_effort"}
	}
	if len(req.Tools) > 0 && !s.opts.AutoToolChoice {
		return "", &failure{400, "BadRequestError", `"auto" tool choice requires --enable-auto-tool-choice and --tool-call-parser to be set`, nil}
	}
	url := imageURL(req.Messages)
	switch {
	case url == "":
		return "", nil
	case !s.opts.Vision:
		return "", &failure{400, "BadRequestError", Model + " is not a multimodal model", nil}
	}
	name, err := colorName(url)
	if err != nil {
		return "", &failure{400, "BadRequestError", "Failed to load image: " + err.Error(), nil}
	}
	return name, nil
}

func imageURL(messages []message) string {
	for _, m := range messages {
		parts, _ := m.Content.([]any)
		for _, part := range parts {
			fields, _ := part.(map[string]any)
			if image, ok := fields["image_url"].(map[string]any); ok {
				url, _ := image["url"].(string)
				return url
			}
		}
	}
	return ""
}

// colorName 은 그림을 실제로 풀어 가운데 점의 색을 말한다. 깨진 그림은 오류다
func colorName(dataURI string) (string, error) {
	_, encoded, _ := strings.Cut(dataURI, ";base64,")
	img, err := png.Decode(base64.NewDecoder(base64.StdEncoding, strings.NewReader(encoded)))
	if err != nil {
		return "", err
	}
	center := img.Bounds().Max.Div(2)
	r, g, b, _ := img.At(center.X, center.Y).RGBA()
	switch {
	case r > g && g > b:
		return "Orange", nil
	case g > r && g > b:
		return "Green", nil
	case b > r && b > g:
		return "Blue", nil
	}
	return "Red", nil
}

// reject 는 엔진이 생성 전에 거절하는 경우다
func (s *Server) reject(g generation, isResponses bool) *failure {
	limit := s.opts.MaxModelLen
	switch {
	case g.wants(Overloaded):
		return &failure{503, "ServiceUnavailableError", "The request queue is full.", nil}
	case g.wants(TooLongRaw):
		return &failure{400, "BadRequestError", fmt.Sprintf("The decoder prompt (length %d) is longer than the maximum model length of %d. "+
			"Make sure that `max_model_len` is no smaller than the number of text tokens.", limit+1, limit), nil}
	case g.wants(TooLong):
		return &failure{400, "BadRequestError", fmt.Sprintf("Input length (%d) exceeds model's maximum context length (%d).", limit+1, limit), nil}
	case isResponses && g.prompt >= limit:
		return &failure{400, "invalid_request_error", fmt.Sprintf("The engine prompt length %d exceeds the max_model_len %d. Please reduce prompt.", g.prompt, limit), "input"}
	case g.prompt > limit:
		return &failure{400, "BadRequestError", fmt.Sprintf("This model's maximum context length is %d tokens. However, your prompt contains %d input tokens, "+
			"which exceeds this limit even without any output tokens. Please reduce the length of the input prompt.", limit, g.prompt), "input_tokens"}
	}
	return nil
}

// compose 는 모델의 답을 정한다
func (g *generation) compose(maxTokens *int) {
	g.reason = "stop"
	if g.wants(Reasons) {
		g.reasoning = []string{"Let", " me", " think", "."}
	}
	switch {
	case g.wants(SaysNone):
	case g.wants(CallsTool):
		g.tool, g.reason = true, "tool_calls"
	default:
		g.answer = []string{"Hello", ",", " this", " is", " a", " mock", " vLLM", "."}
	}
	if maxTokens != nil && *maxTokens < len(g.answer) {
		g.answer, g.reason = g.answer[:*maxTokens], "length"
	}
}

// render 는 챗 템플릿 자리다. 역할 순서가 틀리면 많은 모델의 템플릿처럼 거절한다
func render(req request) (prompt, last string, bad *failure) {
	var out strings.Builder
	fmt.Fprintf(&out, "<system>%s%s", text(req.System), req.Tools)
	previous := ""
	for _, m := range req.Messages {
		if m.Role == previous && (m.Role == "user" || m.Role == "assistant") {
			return "", "", &failure{400, "BadRequestError", "Conversation roles must alternate user/assistant/user/assistant/...", nil}
		}
		previous = m.Role
		content := text(m.Content)
		if m.Role == "user" {
			last = content
		}
		fmt.Fprintf(&out, "<%s>%s", m.Role, content)
	}
	return out.String(), last, nil
}

// text 는 글 또는 조각 목록의 글이다
func text(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		var out strings.Builder
		for _, item := range t {
			out.WriteString(text(item))
		}
		return out.String()
	case map[string]any:
		if s, ok := t["text"].(string); ok {
			return s
		}
		return text(t["content"])
	}
	return ""
}
