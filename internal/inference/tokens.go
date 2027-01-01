package inference

import (
	"strings"
	"unicode/utf8"
)

// 업스트림이 준 usage 를 읽고, 받지 못했을 때 어림하고, 비용을 셈한다

// upstreamUsage 는 세 모양을 함께 읽는다: Chat Completions·Embeddings(prompt/completion), Responses 와 Anthropic Messages(input/output)
type upstreamUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	// Anthropic 만 쓴다. 이 둘은 input_tokens 에 들어 있지 않다
	CacheReadInputTokens     int           `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int           `json:"cache_creation_input_tokens"`
	PromptDetails            inputDetails  `json:"prompt_tokens_details"`
	InputDetails             inputDetails  `json:"input_tokens_details"`
	CompletionDetails        outputDetails `json:"completion_tokens_details"`
	OutputDetails            outputDetails `json:"output_tokens_details"`
}

// inputDetails 의 토큰은 입력 토큰에 이미 들어 있는 수다(OpenAI 모양)
type inputDetails struct {
	CachedTokens int `json:"cached_tokens"`
	// 캐시에 새로 쓴 수. vLLM 은 Chat 과 Responses 에서 이름이 다르다
	CreatedCacheTokens int `json:"created_cache_tokens"`
	CacheWriteTokens   int `json:"cache_write_tokens"`
}

type outputDetails struct {
	ReasoningTokens int `json:"reasoning_tokens"`
	ThinkingTokens  int `json:"thinking_tokens"` // vLLM 의 Anthropic Messages
}

// tokenCounts 는 요청 하나의 토큰 수다. 캐시는 prompt 에, 추론은 completion 에 들어 있다
type tokenCounts struct {
	prompt, completion       int
	cacheRead, cacheCreation int
	reasoning                int
}

// prompt 는 캐시에서 읽은 것까지 모든 입력 토큰이다. Anthropic 의 input_tokens 는 캐시를 뺀 수라 더한다.
// prompt_tokens 가 있으면 이미 전체다. 그 옆에 Anthropic 이름의 캐시 칸을 같이 주는 업스트림(litellm)도 있어 더하지 않는다
func (u *upstreamUsage) prompt() int {
	if u.PromptTokens > 0 {
		return u.PromptTokens
	}
	return u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
}

func (u *upstreamUsage) counts() tokenCounts {
	return tokenCounts{
		prompt: u.prompt(), completion: u.CompletionTokens + u.OutputTokens,
		cacheRead:     max(u.CacheReadInputTokens, u.PromptDetails.CachedTokens, u.InputDetails.CachedTokens),
		cacheCreation: max(u.CacheCreationInputTokens, u.PromptDetails.CreatedCacheTokens, u.InputDetails.CacheWriteTokens),
		reasoning:     max(u.CompletionDetails.ReasoningTokens, u.OutputDetails.ReasoningTokens, u.OutputDetails.ThinkingTokens),
	}
}

// keepingInput 은 스트림의 나중 usage 다. Anthropic 스트림은 입력 토큰을 message_start 에, 출력 토큰을 message_delta 에 나눠 싣고
// message_delta 에는 입력이 빠질 수 있어, 나중 usage 에 입력이 없으면 앞에서 받은 입력을 잇는다
func keepingInput(earlier, later *upstreamUsage) *upstreamUsage {
	if earlier == nil || later.prompt() != 0 {
		return later
	}
	merged := *earlier
	merged.CompletionTokens, merged.OutputTokens = later.CompletionTokens, later.OutputTokens
	merged.CompletionDetails, merged.OutputDetails = later.CompletionDetails, later.OutputDetails
	return &merged
}

// countTokens 는 기록할 토큰 수다. 스트림이 usage 를 주기 전에 끝났으면(취소·끊김) 빠진 쪽을 어림하고 estimated 다.
// 어림하지 않으면 긴 문맥을 보내고 끊는 요청이 한도와 비용에서 빠진다
func (x *exchange) countTokens() (c tokenCounts, estimated bool) {
	if x.usage != nil {
		c = x.usage.counts()
	}
	if c.prompt == 0 && x.progress.started {
		c.prompt, estimated = estimatePromptTokens(x.request), true
	}
	if c.completion == 0 && x.chunks > 0 {
		c.completion, estimated = x.chunks, true // Ollama·vLLM 은 대개 조각마다 토큰 하나를 보낸다
	}
	return c, estimated
}

const (
	// 토크나이저 없이 쓰는 어림값이다. 모델마다 다르지만 영문은 네 글자, 한글은 한두 글자가 토큰 하나쯤이다
	asciiCharsPerToken = 4
	otherCharsPerToken = 1.5
	// attachmentTokens 는 본문에 실린 그림·소리 하나다. base64 길이로 세면 수십만 토큰이 된다
	attachmentTokens = 1000
)

// estimatePromptTokens 는 요청 본문의 글(메시지·도구 정의 등)로 입력 토큰을 어림한다
func estimatePromptTokens(body map[string]any) int {
	var ascii, other, attachments int
	addText := func(s string) {
		runes := utf8.RuneCountInString(s)
		wide := (len(s) - runes) / 2 // 한글·한자는 UTF-8 로 3바이트다
		ascii, other = ascii+runes-wide, other+wide
	}
	var walk func(v any)
	walk = func(v any) {
		switch t := v.(type) {
		case string:
			if strings.HasPrefix(t, "data:") {
				attachments++
				return
			}
			addText(t)
		case []any:
			for _, item := range t {
				walk(item)
			}
		case map[string]any:
			if isAttachment(t) {
				attachments++
				return
			}
			for key, item := range t {
				addText(key)
				walk(item)
			}
		}
	}
	walk(body)
	return int(float64(ascii)/asciiCharsPerToken+float64(other)/otherCharsPerToken) + attachments*attachmentTokens
}

// isAttachment 는 base64 를 담은 객체다: Anthropic 그림·문서(media_type)와 OpenAI 소리(format)
func isAttachment(obj map[string]any) bool {
	_, hasData := obj["data"].(string)
	return hasData && (obj["media_type"] != nil || obj["format"] != nil)
}

// cost 는 배포에 넣은 단가로 계산한다. 단가가 없으면 0 이다(설계 7장: 가격표를 내려받지 않는다).
// 캐시 읽기 단가가 없으면 litellm 처럼 입력 단가를 쓴다
func cost(d Deployment, c tokenCounts) float64 {
	input, output := price(d.InputCostPerToken), price(d.OutputCostPerToken)
	cacheRead := input
	if d.CacheReadCostPerToken != nil {
		cacheRead = *d.CacheReadCostPerToken
	}
	cached := min(c.cacheRead, c.prompt)
	return input*float64(c.prompt-cached) + cacheRead*float64(cached) + output*float64(c.completion)
}

func price(perToken *float64) float64 {
	if perToken == nil {
		return 0
	}
	return *perToken
}
