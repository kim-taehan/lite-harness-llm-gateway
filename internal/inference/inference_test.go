package inference

import (
	"slices"
	"testing"

	"llm-gateway/internal/auth"
)

// DB·네트워크 없이 도는 단위 시험: 배포 선택, 업스트림 주소, 스트림 usage 청크, 모델 접근

func TestPick_FollowsWeights(t *testing.T) {
	candidates := []Deployment{{ID: "a", Weight: 1}, {ID: "b", Weight: 9}}
	counts := map[string]int{}
	for i := 0; i < 5000; i++ {
		counts[pick(candidates).ID]++
	}
	if counts["b"] < 4000 || counts["a"] < 100 {
		t.Errorf("weight 1:9 로 나눠져야 한다: %v", counts)
	}
	if only := pick([]Deployment{{ID: "x", Weight: 3}}); only.ID != "x" {
		t.Errorf("후보가 하나면 그것: %v", only)
	}
}

func TestEndpoint_AppendsV1OnlyWhenMissing(t *testing.T) {
	for base, want := range map[string]string{
		"http://ollama:11434":     "http://ollama:11434/v1/chat/completions",
		"http://ollama:11434/":    "http://ollama:11434/v1/chat/completions",
		"http://vllm:8000/v1":     "http://vllm:8000/v1/chat/completions",
		"http://vllm:8000/v1/":    "http://vllm:8000/v1/chat/completions",
		"http://gw.local/prefix":  "http://gw.local/prefix/v1/chat/completions",
		"http://gw.local/api/v1/": "http://gw.local/api/v1/chat/completions",
	} {
		if got := (Deployment{BaseURL: base}).endpoint("chat/completions"); got != want {
			t.Errorf("%s → %s (기대 %s)", base, got, want)
		}
	}
}

func TestRequestUsageChunk_OnlyForStreamingChat(t *testing.T) {
	chat := func(body map[string]any, stream bool) (bool, map[string]any) {
		wants := requestUsageChunk(body, apiChat, stream)
		return wants, body
	}
	if wants, body := chat(map[string]any{}, true); wants || body["stream_options"].(map[string]any)["include_usage"] != true {
		t.Errorf("클라이언트가 안 켰으면 우리가 켜고(include_usage), 클라이언트에는 숨긴다: %v %v", wants, body)
	}
	if wants, _ := chat(map[string]any{"stream_options": map[string]any{"include_usage": true}}, true); !wants {
		t.Error("클라이언트가 켰으면 usage 청크를 보여 준다")
	}
	if wants, body := chat(map[string]any{}, false); !wants || body["stream_options"] != nil {
		t.Errorf("스트림이 아니면 건드리지 않는다: %v %v", wants, body)
	}
	body := map[string]any{}
	if wants := requestUsageChunk(body, apiResponses, true); !wants || body["stream_options"] != nil {
		t.Errorf("Responses 는 stream_options 를 넣지 않는다: %v %v", wants, body)
	}
}

func TestModelDenied_KeyThenTeamWithWildcards(t *testing.T) {
	cases := []struct {
		name      string
		principal auth.Principal
		model     string
		denied    string // 빈 문자열이면 허용
	}{
		{"목록 없음은 모두 허용", auth.Principal{}, "m1", ""},
		{"키 목록에 있음", auth.Principal{KeyModels: []string{"m1"}}, "m1", ""},
		{"키 목록에 없음", auth.Principal{KeyModels: []string{"m2"}}, "m1", "key_model_access_denied"},
		{"와일드카드", auth.Principal{KeyModels: []string{"*"}}, "m1", ""},
		{"all-proxy-models", auth.Principal{KeyModels: []string{"all-proxy-models"}}, "m1", ""},
		{"all-team-models 는 팀 목록을 따른다", auth.Principal{KeyModels: []string{"all-team-models"}, TeamID: "t", TeamModels: []string{"m1"}}, "m1", ""},
		{"팀 목록에 없음", auth.Principal{TeamID: "t", TeamModels: []string{"m2"}}, "m1", "team_model_access_denied"},
		{"키는 통과해도 팀이 막는다", auth.Principal{KeyModels: []string{"m1"}, TeamID: "t", TeamModels: []string{"m2"}}, "m1", "team_model_access_denied"},
		{"팀 모델은 팀 키에만 적용", auth.Principal{TeamModels: []string{"m2"}}, "m1", ""},
	}
	for _, c := range cases {
		denial, denied := modelDenied(c.principal, nil, c.model)
		if (c.denied != "") != denied || (denied && denial.Type != c.denied) {
			t.Errorf("%s: 거절=%v(%s), 기대 %q", c.name, denied, denial.Type, c.denied)
		}
	}
}

func TestModelGroupRow_ListsProvidersOnceAndDefaultsToChatMode(t *testing.T) {
	group := []Deployment{{Provider: "ollama"}, {Provider: "ollama"}, {Provider: "hosted_vllm", SupportsReasoning: true}}
	row := ModelGroupRow("g", group)
	providers, _ := row["providers"].([]string)
	if len(providers) != 2 || row["mode"] != "chat" || row["model_group"] != "g" {
		t.Errorf("행 = %v", row)
	}
	group[0].ExtraInfo = map[string]any{"mode": "embedding"}
	if ModelGroupRow("g", group)["mode"] != "embedding" {
		t.Error("model_info.mode 가 있으면 그 값이다")
	}
}

func TestModelGroupRow_SupportedReasoningEffortsFollowLitellm(t *testing.T) {
	levels := func(names ...any) map[string]any { return map[string]any{"reasoning_effort_levels": names} }
	cases := []struct {
		name  string
		group []Deployment
		want  []string // nil 이면 모름(null)
	}{
		{"모르는 이름과 중복은 버리고 litellm 순서로 둔다",
			[]Deployment{{SupportsReasoning: true, ExtraInfo: levels("xhigh", "low", "turbo", "medium", "low")}}, []string{"low", "medium", "xhigh"}},
		{"정한 배포끼리는 교집합이다",
			[]Deployment{{SupportsReasoning: true, ExtraInfo: levels("low", "medium", "high")}, {SupportsReasoning: true, ExtraInfo: levels("medium", "high", "xhigh")}}, []string{"medium", "high"}},
		{"정하지 않은 배포는 좁히지 않는다",
			[]Deployment{{SupportsReasoning: true}, {SupportsReasoning: true, ExtraInfo: levels("low", "high")}}, []string{"low", "high"}},
		{"아무도 정하지 않았으면 모른다", []Deployment{{SupportsReasoning: true}}, nil},
		{"추론을 끈 배포는 아무 강도도 받지 않는다",
			[]Deployment{{SupportsReasoning: false, ExtraInfo: levels("low")}, {SupportsReasoning: true, ExtraInfo: levels("low")}}, []string{}},
	}
	for _, c := range cases {
		got, _ := ModelGroupRow("g", c.group)["supported_reasoning_efforts"].([]string)
		if (got == nil) != (c.want == nil) || !slices.Equal(got, c.want) {
			t.Errorf("%s: %#v, 기대 %#v", c.name, ModelGroupRow("g", c.group)["supported_reasoning_efforts"], c.want)
		}
	}
}
