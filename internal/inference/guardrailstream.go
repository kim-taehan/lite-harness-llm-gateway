package inference

import (
	"bytes"
	"encoding/json"
)

// 스트림 응답 검사는 litellm 의 litellm_content_filter async_post_call_streaming_iterator_hook 과 같은 방식이다.
// 패턴이 청크 경계에 걸쳐 와도 잡도록 choice 마다 받은 글을 쌓아 매번 다시 검사하고, 끝 streamHoldback 글자는 가린 뒤에 보내려고 붙잡아 둔다.
// 쌓인 글이 길어지면 이미 보낸 앞부분을 잘라 검사 비용이 응답 길이에 따라 커지지 않게 한다
const (
	streamHoldback    = 50  // litellm CONTENT_FILTER_STREAMING_HOLDBACK_CHARS
	streamScanContext = 512 // litellm CONTENT_FILTER_STREAMING_SCAN_CONTEXT_CHARS
)

// streamGuard 는 스트림 하나의 post_call 가드레일 검사 상태다
type streamGuard struct {
	guardrails []*Guardrail
	choices    map[int]*streamChoice
}

// streamChoice 는 choice 하나의 검사 상태다. 길이는 모두 글자(rune) 수다. 바이트로 자르면 한글이 깨진다
type streamChoice struct {
	buffered string // 다시 검사할 원문(잘라 낸 앞부분은 빠진다)
	yielded  int    // buffered 를 가린 글 가운데 이미 보낸 글자 수
	nextTrim int    // 자르지 못했을 때 다시 해 볼 buffered 길이
}

// newStreamGuard 는 post_call 가드레일이 하나도 없으면 nil 이다(스트림을 그대로 흘린다)
func newStreamGuard(guardrails []*Guardrail) *streamGuard {
	var post []*Guardrail
	for _, g := range guardrails {
		if g.runsPost() {
			post = append(post, g)
		}
	}
	if len(post) == 0 {
		return nil
	}
	return &streamGuard{guardrails: post, choices: map[int]*streamChoice{}}
}

// filter 는 Chat Completions 청크 하나(data: 뒤의 JSON)의 delta.content 를 가린 글로 바꾼다. 막아야 하면 BlockedError 다
func (s *streamGuard) filter(payload []byte) ([]byte, *BlockedError) {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	var chunk map[string]any
	if decoder.Decode(&chunk) != nil {
		return payload, nil
	}
	choices, _ := chunk["choices"].([]any)
	changed := false
	for _, raw := range choices {
		choice, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		did, blocked := s.filterChoice(choice)
		if blocked != nil {
			return nil, blocked
		}
		changed = changed || did
	}
	if !changed {
		return payload, nil
	}
	out, _ := json.Marshal(chunk) // 방금 읽은 JSON 을 다시 쓰는 것이라 실패하지 않는다. 실패해도 가리기 전 원문은 돌려주지 않는다
	return out, nil
}

func (s *streamGuard) filterChoice(choice map[string]any) (bool, *BlockedError) {
	delta, _ := choice["delta"].(map[string]any)
	content, hasContent := delta["content"].(string)
	reason, _ := choice["finish_reason"].(string)
	final := reason != ""
	if content == "" && !final {
		return false, nil
	}
	index := intOf(choice["index"])
	st := s.choices[index]
	if st == nil {
		st = &streamChoice{}
		s.choices[index] = st
	}
	st.buffered += content
	if st.buffered == "" {
		return false, nil
	}
	// 마지막 청크는 끝에 공백을 붙여 검사한다. 글 끝에 걸린 단어 경계(\b)도 잡게(litellm 과 같다)
	scan := st.buffered
	if final {
		scan += " "
	}
	masked, err := s.inspect(scan)
	if err != nil {
		return false, err
	}
	maskedRunes := []rune(masked)
	if final && len(maskedRunes) > 0 && maskedRunes[len(maskedRunes)-1] == ' ' {
		maskedRunes = maskedRunes[:len(maskedRunes)-1]
	}
	safe := len(maskedRunes)
	if !final {
		safe = max(st.yielded, safe-streamHoldback)
	}
	piece := string(sliceRunes(maskedRunes, st.yielded, safe))
	st.yielded = max(st.yielded, safe)
	if piece == "" && !hasContent {
		return false, nil
	}
	if delta == nil {
		delta = map[string]any{}
		choice["delta"] = delta
	}
	delta["content"] = piece
	if !final {
		s.trim(st, string(maskedRunes))
	}
	return true, nil
}

// trim 은 쌓인 글이 검사 범위의 두 배를 넘으면 끝 streamScanContext 글자만 남긴다.
// 잘라도 가린 결과가 같고(매치가 자른 곳에 걸치지 않고) 잘라 낼 부분을 이미 다 보냈을 때만 자른다. 아니면 검사 범위만큼 더 쌓인 뒤 다시 해 본다
func (s *streamGuard) trim(st *streamChoice, masked string) {
	runes := []rune(st.buffered)
	if len(runes) <= max(2*streamScanContext, st.nextTrim) {
		return
	}
	st.nextTrim = len(runes) + streamScanContext
	head, tail := string(runes[:len(runes)-streamScanContext]), string(runes[len(runes)-streamScanContext:])
	maskedHead, err := s.inspect(head)
	if err != nil {
		return
	}
	maskedTail, err := s.inspect(tail)
	if err != nil {
		return
	}
	headLen := len([]rune(maskedHead))
	if maskedHead+maskedTail != masked || headLen > st.yielded {
		return
	}
	st.buffered, st.yielded, st.nextTrim = tail, st.yielded-headLen, 0
}

// inspect 는 가드레일을 차례로 적용한다. 앞 가드레일이 가린 글을 다음 가드레일이 본다(스트림이 아닌 응답과 같다)
func (s *streamGuard) inspect(text string) (string, *BlockedError) {
	for _, g := range s.guardrails {
		var violation *Violation
		if text, violation = g.Inspect(text); violation != nil {
			return "", &BlockedError{Guardrail: g.Name, Mode: "post_call", Violation: *violation}
		}
	}
	return text, nil
}

// sliceRunes 는 범위를 벗어나면 줄여서 자른다(가린 글이 이미 보낸 길이보다 짧아질 수 있다)
func sliceRunes(r []rune, from, to int) []rune {
	to = min(to, len(r))
	from = min(from, to)
	return r[from:to]
}
