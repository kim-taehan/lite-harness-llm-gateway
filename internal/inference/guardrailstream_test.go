package inference

import (
	"encoding/json"
	"strings"
	"testing"
)

// streamOf 는 글을 n 글자씩 잘라 Chat Completions 청크로 만들고, 마지막 청크에 finish_reason 을 붙인다
func streamOf(text string, n int) [][]byte {
	runes := []rune(text)
	var chunks [][]byte
	for i := 0; i < len(runes); i += n {
		piece := string(runes[i:min(i+n, len(runes))])
		data, _ := json.Marshal(map[string]any{"id": "c1", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": piece}}}})
		chunks = append(chunks, data)
	}
	final, _ := json.Marshal(map[string]any{"id": "c1", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}})
	return append(chunks, final)
}

// relayThrough 는 청크를 차례로 검사해 클라이언트가 받는 글을 모은다. 막히면 그때까지의 글과 오류다
func relayThrough(t *testing.T, guard *streamGuard, chunks [][]byte) (string, *BlockedError) {
	t.Helper()
	var got strings.Builder
	for _, c := range chunks {
		out, blocked := guard.filter(c)
		if blocked != nil {
			return got.String(), blocked
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(out, &chunk); err != nil {
			t.Fatalf("청크가 깨졌다: %s", out)
		}
		for _, ch := range chunk.Choices {
			got.WriteString(ch.Delta.Content)
		}
	}
	return got.String(), nil
}

func postCall(t *testing.T, extra map[string]any) *Guardrail {
	extra["mode"] = "post_call"
	return mustParse(t, extra)
}

func TestStreamGuard_MasksAPatternSplitAcrossChunks(t *testing.T) {
	guard := newStreamGuard([]*Guardrail{postCall(t, map[string]any{"patterns": []any{prebuilt("email", "MASK")}})})
	text := "담당자에게 연락하세요: admin@corp.local 입니다. 감사합니다."
	for _, n := range []int{1, 3, 7} {
		guard.choices = map[int]*streamChoice{}
		got, blocked := relayThrough(t, guard, streamOf(text, n))
		if blocked != nil || got != "담당자에게 연락하세요: [EMAIL_REDACTED] 입니다. 감사합니다." {
			t.Errorf("%d 글자씩: %q %v", n, got, blocked)
		}
	}
}

func TestStreamGuard_HoldsBackTheTailUntilTheStreamEnds(t *testing.T) {
	guard := newStreamGuard([]*Guardrail{postCall(t, map[string]any{"patterns": []any{prebuilt("email", "MASK")}})})
	text := strings.Repeat("가", 80)
	chunks := streamOf(text, 80)
	got, _ := relayThrough(t, guard, chunks[:1])
	if len([]rune(got)) != 80-streamHoldback {
		t.Errorf("첫 청크에서 보낸 글자 = %d, %d", len([]rune(got)), 80-streamHoldback)
	}
	rest, _ := relayThrough(t, guard, chunks[1:])
	if got+rest != text {
		t.Errorf("끝에서 나머지를 다 보내지 않았다: %q", got+rest)
	}
}

func TestStreamGuard_BlockStopsBeforeTheMatchReachesTheClient(t *testing.T) {
	guard := newStreamGuard([]*Guardrail{postCall(t, map[string]any{"patterns": []any{prebuilt("kr_rrn", "BLOCK")}})})
	got, blocked := relayThrough(t, guard, streamOf("주민번호는 900101-1234567 입니다", 2))
	if blocked == nil || blocked.Mode != "post_call" || blocked.Violation.Name != "kr_rrn" {
		t.Fatalf("막지 않았다: %q %v", got, blocked)
	}
	if strings.Contains(got, "1234567") {
		t.Errorf("막기 전에 걸린 글이 나갔다: %q", got)
	}
}

func TestStreamGuard_LongStreamStaysCorrectAfterTrimming(t *testing.T) {
	guard := newStreamGuard([]*Guardrail{postCall(t, map[string]any{"patterns": []any{prebuilt("email", "MASK")}})})
	var text, want strings.Builder
	for i := range 200 {
		text.WriteString("문장 하나에 메일 u" + strings.Repeat("x", i%7) + "@corp.local 이 있다. ")
		want.WriteString("문장 하나에 메일 [EMAIL_REDACTED] 이 있다. ")
	}
	got, blocked := relayThrough(t, guard, streamOf(text.String(), 3))
	if blocked != nil || got != want.String() {
		t.Fatalf("긴 스트림의 결과가 다르다(%v)", blocked)
	}
	// 자른 곳에 매치가 걸치면 다음 기회로 미루므로 정확한 상한은 없다. 앞부분이 잘려 나갔는지만 본다
	if n, total := len([]rune(guard.choices[0].buffered)), len([]rune(text.String())); n > total/2 {
		t.Errorf("쌓인 글이 줄지 않았다: %d / %d 글자", n, total)
	}
}

func TestStreamGuard_OnlyPostCallGuardrailsCheckTheStream(t *testing.T) {
	pre := mustParse(t, map[string]any{"patterns": []any{prebuilt("email", "BLOCK")}})
	if newStreamGuard([]*Guardrail{pre}) != nil {
		t.Error("pre_call 가드레일만 있는데 스트림을 검사한다")
	}
}
