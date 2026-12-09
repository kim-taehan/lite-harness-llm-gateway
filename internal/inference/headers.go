package inference

import (
	"math"
	"net/http"
	"strconv"
	"strings"

	"llm-gateway/internal/core"
)

// setLitellmHeaders 는 litellm get_custom_headers(common_request_processing.py) 가운데 우리가 값을 아는 응답 헤더다.
// litellm 처럼 값이 없는 칸은 싣지 않는다. responseCost 는 응답이 끝나야 알므로 스트림이 아닌 응답에만 있다(nil 이면 싣지 않는다).
// 할인·마진·캐시 비용 항목은 그 기능이 없어 싣지 않는다
func (h *Handlers) setLitellmHeaders(header http.Header, x *exchange, responseCost *float64) {
	d := x.deployment
	header.Set("x-litellm-model-id", d.ID)
	header.Set("x-litellm-model-name", d.Provider+"/"+d.UpstreamModel)
	if base, _, _ := strings.Cut(d.BaseURL, "?"); base != "" {
		header.Set("x-litellm-model-api-base", base) // litellm 도 쿼리는 비밀이 섞일 수 있어 뺀다
	}
	header.Set("x-litellm-version", core.Version)
	header.Set("x-litellm-response-duration-ms", pyFloat(float64(h.now().Sub(x.started).Microseconds())/1000))

	key := x.permit.Key()
	spend := key.Spend
	if responseCost != nil {
		header.Set("x-litellm-response-cost", pyFloat(*responseCost))
		if *responseCost > 0 {
			spend += *responseCost // litellm 은 이번 응답 비용을 더한 값을 준다
		}
	}
	header.Set("x-litellm-key-spend", pyFloat(spend))
	if key.TPMLimit != nil {
		header.Set("x-litellm-key-tpm-limit", strconv.FormatInt(*key.TPMLimit, 10))
	}
	if key.RPMLimit != nil {
		header.Set("x-litellm-key-rpm-limit", strconv.FormatInt(*key.RPMLimit, 10))
	}
	if key.MaxBudget != nil {
		header.Set("x-litellm-key-max-budget", pyFloat(*key.MaxBudget))
	}
}

// pyFloat 는 Python str(float) 모양이다(0.0, 12.5, 5e-06). litellm 헤더 값을 그대로 읽는 클라이언트와 맞춘다
func pyFloat(v float64) string {
	if abs := math.Abs(v); abs != 0 && (abs < 1e-4 || abs >= 1e16) {
		return strconv.FormatFloat(v, 'e', -1, 64)
	}
	s := strconv.FormatFloat(v, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}
