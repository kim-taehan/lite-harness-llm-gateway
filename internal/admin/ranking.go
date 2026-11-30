package admin

import (
	"cmp"
	"context"
	"slices"

	"llm-gateway/internal/auth"
	"llm-gateway/internal/limits"
)

// rankBy 는 limits 의 값(spend·max_budget)으로 목록을 정렬할 순서다. 사용자·키 표는 auth 가, 그 값은 limits 가 가져서
// auth 의 쿼리가 직접 정렬할 수 없으므로 여기서 순서를 만들어 넘긴다. field 는 "spend" 나 "max_budget" 이다.
// 사용액이 없는 대상은 0(가장 작은 값), 예산을 정하지 않은 대상은 NULL(가장 큰 값, PostgreSQL 과 같다)으로 본다
func (h *Handlers) rankBy(ctx context.Context, scope limits.Scope, field string) (*auth.Ranking, error) {
	policies, err := h.limits.FindAll(ctx, scope)
	if err != nil {
		return nil, err
	}
	value := func(p limits.Policy) (float64, bool) { return p.Spend, p.Spend > 0 }
	if field == "max_budget" {
		value = func(p limits.Policy) (float64, bool) {
			if p.MaxBudget == nil {
				return 0, false
			}
			return *p.MaxBudget, true
		}
	}
	ids := []string{}
	for id, p := range policies {
		if _, ok := value(p); ok {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b string) int {
		va, _ := value(policies[a])
		vb, _ := value(policies[b])
		return cmp.Or(cmp.Compare(va, vb), cmp.Compare(a, b))
	})
	return &auth.Ranking{IDs: ids, MissingLargest: field == "max_budget"}, nil
}
