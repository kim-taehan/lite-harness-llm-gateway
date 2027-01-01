package inference

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"

	"llm-gateway/internal/core"
)

// 모델 기능 점검(POST /gateway/models/{id}/check, litellm 에 없음). 관리자가 적어 둔 supports_* 가 틀려도 글 한 줄 시험은 통과한다.
// 특히 이미지를 못 보는 모델은 오류 없이 추측으로 답하기도 한다. 그래서 기능마다 실제로 불러 보고, 반영은 관리자가 결과를 보고 정한다

const (
	// checkMaxTokens 는 점검 요청 하나의 출력 상한이다. 추론 모델은 답하기 전에 생각할 자리가 필요하다
	checkMaxTokens = 1024
	// checkParallel 은 배포 하나에 한꺼번에 보내는 점검 요청 수다. 운영 중인 로컬 모델의 자리를 다 차지하지 않게 한다
	checkParallel = 3
	// checkDetailLimit 은 결과에 싣는 모델의 답·업스트림 오류의 길이다
	checkDetailLimit = 300
)

// checkStatus 는 점검 결과다. 확실히 거절했거나 못 해낸 것만 unsupported 이고, 시간 초과·5xx 처럼 기능과 무관할 수 있는 실패는 unknown 이다
type checkStatus string

const (
	checkSupported   checkStatus = "supported"
	checkUnsupported checkStatus = "unsupported"
	checkUnknown     checkStatus = "unknown"
)

// 화면이 번역하는 이유 코드
const (
	reasonRejected    = "rejected"     // 업스트림이 요청을 거절했다(4xx)
	reasonFailed      = "failed"       // 닿지 않음·시간 초과·5xx
	reasonTruncated   = "truncated"    // 출력 상한에 걸려 답을 못 봤다
	reasonOneChunk    = "one_chunk"    // 답이 한 덩어리로 왔다
	reasonEmpty       = "empty"        // 답이 비었다
	reasonWrongAnswer = "wrong_answer" // 그림의 색을 틀렸다
	reasonNoToolCall  = "no_tool_call" // 도구를 부르지 않고 글로 답했다
	reasonNoReasoning = "no_reasoning" // 추론이 오지 않았다
	reasonIgnored     = "ignored"      // none 을 받고도 추론했다
)

type checkResult struct {
	Status checkStatus `json:"status"`
	Reason string      `json:"reason,omitempty"`
	Detail string      `json:"detail,omitempty"` // 모델의 답이나 업스트림 오류 원문
}

// modelCheck 는 배포 하나의 점검 결과다. ReasoningEfforts 는 받아들인 강도이며, 추론하지 않는 모델이면 비어 있다
type modelCheck struct {
	Streaming        checkResult            `json:"streaming"`
	Vision           checkResult            `json:"vision"`
	FunctionCalling  checkResult            `json:"function_calling"`
	Reasoning        checkResult            `json:"reasoning"`
	ReasoningEfforts []string               `json:"reasoning_efforts"`
	Efforts          map[string]checkResult `json:"efforts"`
}

func (h *Handlers) checkModel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	d, err := h.deployments.Find(r.Context(), id)
	if errors.Is(err, ErrDeploymentNotFound) {
		core.ProxyError{Status: 404, Type: "None", Param: "id", Message: "Model id = " + id + " not found on litellm proxy"}.Write(w)
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	if mode, _ := d.ExtraInfo["mode"].(string); mode != "" && mode != "chat" {
		core.ProxyError{Status: 400, Type: "invalid_request_error", Param: "id", Message: "Only chat models can be checked (mode=" + mode + ")"}.Write(w)
		return
	}
	core.WriteJSON(w, http.StatusOK, h.runModelCheck(r.Context(), d))
}

// runModelCheck 는 먼저 글 하나를 스트림으로 받아 본다. 그것도 안 되면 나머지도 기능 탓인지 알 수 없어 부르지 않는다
func (h *Handlers) runModelCheck(ctx context.Context, d Deployment) modelCheck {
	first, err := h.ask(ctx, d, map[string]any{"stream": true, "messages": userMessage("Count from 1 to 10, separated by spaces.")})
	streaming := judge(first, err, func() (bool, string) { return first.chunks > 1, reasonOneChunk })
	if err != nil {
		skipped := checkResult{Status: checkUnknown, Reason: reasonFailed}
		return modelCheck{Streaming: streaming, Vision: skipped, FunctionCalling: skipped, Reasoning: skipped, ReasoningEfforts: []string{}, Efforts: map[string]checkResult{}}
	}
	check := modelCheck{Streaming: streaming}
	efforts, thought := make([]checkResult, len(reasoningEffortOrder)), make([]bool, len(reasoningEffortOrder))
	jobs := []func(){
		func() { check.Vision = h.checkVision(ctx, d) },
		func() { check.FunctionCalling = h.checkFunctionCalling(ctx, d) },
	}
	for i, effort := range reasoningEffortOrder {
		jobs = append(jobs, func() { efforts[i], thought[i] = h.checkEffort(ctx, d, effort) })
	}
	runLimited(checkParallel, jobs)
	check.summarizeReasoning(first.reasoned, efforts, thought)
	return check
}

func runLimited(limit int, jobs []func()) {
	slots := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for _, job := range jobs {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			job()
		})
	}
	wg.Wait()
}

// summarizeReasoning 은 강도별 결과를 모은다. vLLM 은 추론하지 않는 모델에도 모든 강도를 받아 주므로, 추론이 실제로 온 적이 있어야 추론 모델이다
func (c *modelCheck) summarizeReasoning(reasoned bool, efforts []checkResult, thought []bool) {
	c.Efforts, c.ReasoningEfforts = map[string]checkResult{}, []string{}
	var failed *checkResult
	for i, effort := range reasoningEffortOrder {
		c.Efforts[effort] = efforts[i]
		switch efforts[i].Status {
		case checkSupported:
			c.ReasoningEfforts = append(c.ReasoningEfforts, effort)
		case checkUnknown:
			failed = &efforts[i]
		}
		reasoned = reasoned || thought[i]
	}
	switch {
	case reasoned:
		c.Reasoning = checkResult{Status: checkSupported}
		return
	case failed != nil:
		c.Reasoning = *failed
	default:
		c.Reasoning = checkResult{Status: checkUnsupported, Reason: reasonNoReasoning}
	}
	c.ReasoningEfforts = []string{}
}

// checkVision 은 단색 그림의 색을 보기에서 고르게 한다. 자유롭게 물으면 색 이름이 모델마다 달라 보는 모델도 틀린다
func (h *Handlers) checkVision(ctx context.Context, d Deployment) checkResult {
	a, err := h.ask(ctx, d, map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": "This image is one solid color. Which is it closest to? Reply with exactly one of these words: " + strings.Join(checkColors, ", ") + "."},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": orangeImage()}},
	}}}})
	return judge(a, err, func() (bool, string) { return onlyColor(a.text, "orange"), reasonWrongAnswer })
}

var checkColors = []string{"red", "orange", "green", "blue", "purple"}

// onlyColor 는 답이 보기 가운데 want 하나만 말했다는 뜻이다. 보기를 모두 되뇌는 답은 본 것이 아니다
func onlyColor(answer, want string) bool {
	answer = strings.ToLower(answer)
	return !slices.ContainsFunc(checkColors, func(c string) bool { return strings.Contains(answer, c) != (c == want) })
}

// orangeImage 는 512×512 주황 PNG 의 data URI 다. 아주 작은 그림은 이미지 인코더의 조각 하나도 못 채워 보는 모델도 틀린다
func orangeImage() string {
	img := image.NewRGBA(image.Rect(0, 0, 512, 512))
	draw.Draw(img, img.Bounds(), image.NewUniform(color.RGBA{R: 255, G: 165, A: 255}), image.Point{}, draw.Src)
	var buf bytes.Buffer
	_ = png.Encode(&buf, img) // 메모리에 쓰므로 실패하지 않는다
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}

// checkFunctionCalling 은 tool_choice 를 정하지 않는다. 에이전트가 그렇게 부르고, vLLM 은 이때만 --enable-auto-tool-choice 를 요구한다
func (h *Handlers) checkFunctionCalling(ctx context.Context, d Deployment) checkResult {
	a, err := h.ask(ctx, d, map[string]any{
		"messages": userMessage("What is the weather in Seoul right now? Use the get_weather tool."),
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{
			"name": "get_weather", "description": "Get the current weather of a city",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}, "required": []string{"city"}},
		}}},
	})
	return judge(a, err, func() (bool, string) { return a.toolCalled, reasonNoToolCall })
}

// checkEffort 는 강도 하나를 받는지 본다. 강도끼리 차이가 나는지는 보지 않지만, none 인데 추론하면 끄지 못하는 것이라 받지 않는 것으로 친다
func (h *Handlers) checkEffort(ctx context.Context, d Deployment, effort string) (result checkResult, reasoned bool) {
	a, err := h.ask(ctx, d, map[string]any{"reasoning_effort": effort, "messages": userMessage("What is 17 * 23? Answer with the number only.")})
	if err == nil && effort != "none" {
		return checkResult{Status: checkSupported}, a.reasoned // 받아들였다. 답이 잘렸어도 강도를 받는 것은 맞다
	}
	return judge(a, err, func() (bool, string) { return !a.reasoned, reasonIgnored }), a.reasoned
}

// judge 는 요청 결과를 점검 결과로 바꾼다. 답을 온전히 받았을 때만 passed 로 판단한다
func judge(a answer, err error, passed func() (ok bool, otherwise string)) checkResult {
	var refusal *refusalError
	switch {
	case errors.As(err, &refusal) && refusal.aboutRequest():
		return checkResult{checkUnsupported, reasonRejected, clip(refusal.Error())}
	case err != nil:
		return checkResult{checkUnknown, reasonFailed, clip(err.Error())}
	}
	ok, otherwise := passed()
	switch {
	case ok:
		return checkResult{checkSupported, "", clip(a.text)}
	case a.truncated:
		return checkResult{checkUnknown, reasonTruncated, clip(a.text)}
	case a.text == "" && !a.reasoned:
		return checkResult{checkUnknown, reasonEmpty, ""}
	}
	return checkResult{checkUnsupported, otherwise, clip(a.text)}
}

func clip(s string) string {
	if runes := []rune(strings.TrimSpace(s)); len(runes) > checkDetailLimit {
		return string(runes[:checkDetailLimit]) + "…"
	}
	return strings.TrimSpace(s)
}

func userMessage(text string) []any {
	return []any{map[string]any{"role": "user", "content": text}}
}

// refusalError 는 200 이 아닌 업스트림 응답이다
type refusalError struct {
	status int
	body   string
}

func (e *refusalError) Error() string { return fmt.Sprintf("upstream %d: %s", e.status, e.body) }

// aboutRequest 는 요청 내용 때문에 거절했다는 뜻이다. 인증·한도·서버 오류는 기능과 무관하다
func (e *refusalError) aboutRequest() bool {
	return slices.Contains([]int{http.StatusBadRequest, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity, http.StatusNotImplemented}, e.status)
}

// answer 는 점검 요청 하나에 모델이 한 답이다
type answer struct {
	text       string
	chunks     int // 글·추론이 실린 조각 수(스트림만)
	reasoned   bool
	toolCalled bool
	truncated  bool
}

// answerMessage 는 Chat Completions 의 message 와 delta 다. 추론 칸은 vLLM·Ollama 가 reasoning, 예전 vLLM 이 reasoning_content 다
type answerMessage struct {
	Content          string `json:"content"`
	Reasoning        string `json:"reasoning"`
	ReasoningContent string `json:"reasoning_content"`
	ToolCalls        []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tool_calls"`
}

type answerBody struct {
	Error   json.RawMessage `json:"error"`
	Choices []struct {
		Message      answerMessage `json:"message"`
		Delta        answerMessage `json:"delta"`
		FinishReason string        `json:"finish_reason"`
	} `json:"choices"`
	Usage *upstreamUsage `json:"usage"`
}

func (a *answer) add(body answerBody) {
	if body.Usage != nil && body.Usage.counts().reasoning > 0 {
		a.reasoned = true
	}
	for _, choice := range body.Choices {
		for _, m := range []answerMessage{choice.Message, choice.Delta} {
			reasoning := m.Reasoning + m.ReasoningContent
			if m.Content+reasoning != "" {
				a.chunks++
			}
			a.text += m.Content
			a.reasoned = a.reasoned || reasoning != ""
			a.toolCalled = a.toolCalled || (len(m.ToolCalls) > 0 && m.ToolCalls[0].Function.Name != "")
		}
		a.truncated = a.truncated || choice.FinishReason == "length"
	}
}

// ask 는 배포에 Chat 요청 하나를 보내고 답을 읽는다
func (h *Handlers) ask(ctx context.Context, d Deployment, body map[string]any) (answer, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	body["model"], body["max_tokens"] = d.UpstreamModel, checkMaxTokens
	payload, err := json.Marshal(body)
	if err != nil {
		return answer{}, err
	}
	resp, err := h.send(ctx, d, "chat/completions", payload)
	if err != nil {
		return answer{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 2048)) // 오류 설명용이라 못 읽어도 상태만으로 충분하다
		return answer{}, &refusalError{resp.StatusCode, strings.TrimSpace(string(snippet))}
	}
	if stream, _ := body["stream"].(bool); stream {
		return readAnswerStream(resp.Body)
	}
	var whole answerBody
	if err := json.NewDecoder(resp.Body).Decode(&whole); err != nil {
		return answer{}, fmt.Errorf("답을 읽지 못했다: %w", err)
	}
	var a answer
	a.add(whole)
	return a, nil
}

func readAnswerStream(body io.Reader) (answer, error) {
	var a answer
	lines := bufio.NewScanner(body)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		payload, isData := bytes.CutPrefix(lines.Bytes(), []byte("data:"))
		payload = bytes.TrimSpace(payload)
		if !isData || isDone(payload) {
			continue
		}
		var event answerBody
		if err := json.Unmarshal(payload, &event); err != nil {
			return a, fmt.Errorf("스트림을 읽지 못했다: %w", err)
		}
		if hasValue(event.Error) {
			return a, fmt.Errorf("upstream error: %s", event.Error)
		}
		a.add(event)
	}
	return a, lines.Err()
}
