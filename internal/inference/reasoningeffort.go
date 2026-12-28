package inference

import "slices"

// reasoningEffortOrder 는 litellm REASONING_EFFORT 의 이름과 순서다. 이 밖의 이름은 litellm 처럼 버린다
var reasoningEffortOrder = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// supportedReasoningEfforts 는 litellm 이 /model_group/info 에 내는 supported_reasoning_efforts 다
// (router.py 의 resolve·intersect_supported_reasoning_efforts). 강도를 정한 배포끼리의 교집합이고,
// 정하지 않은 배포는 좁히지 않는다. 아무도 정하지 않았으면 nil(응답은 null)이다
func supportedReasoningEfforts(group []Deployment) []string {
	var result []string
	for _, d := range group {
		levels, known := declaredReasoningEfforts(d)
		switch {
		case !known:
		case result == nil:
			result = levels
		default:
			result = slices.DeleteFunc(result, func(e string) bool { return !slices.Contains(levels, e) })
		}
	}
	return result
}

// declaredReasoningEfforts 는 배포 하나가 받는 강도다. 추론을 끈 배포는 아무것도 받지 않는다.
// 강도는 model_info.reasoning_effort_levels(litellm 과 같은 키, extra_info 에 그대로 저장된다)로 정한다. 목록이 아니면 모른다(known=false)
func declaredReasoningEfforts(d Deployment) (levels []string, known bool) {
	if !d.SupportsReasoning {
		return []string{}, true
	}
	raw, isList := d.ExtraInfo["reasoning_effort_levels"].([]any)
	if !isList {
		return nil, false
	}
	levels = []string{}
	for _, e := range reasoningEffortOrder {
		if slices.Contains(raw, any(e)) {
			levels = append(levels, e)
		}
	}
	return levels, true
}
