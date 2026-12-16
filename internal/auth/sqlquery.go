package auth

import (
	"llm-gateway/internal/core"
)

// Ranking 은 다른 모듈의 표에 있는 값(사용액·예산)으로 정렬할 때 admin 이 만들어 넘기는 순서다
type Ranking struct {
	IDs []string // 값이 작은 것부터
	// MissingLargest 면 목록에 없는 행을 가장 큰 값으로 본다(정하지 않은 max_budget. PostgreSQL 이 NULL 을 다루는 방식과 같다).
	// 거짓이면 가장 작은 값으로 본다(사용액이 없으면 0)
	MissingLargest bool
}

// orderBy 는 그 순서대로 정렬하는 ORDER BY 절이다. 순서 배열은 lq 의 인자로 넘긴다
func (r *Ranking) orderBy(lq *core.ListQuery, column, tieBreaker string, order SortOrder) string {
	missingFirst := !r.MissingLargest
	dir := "ASC"
	if order == SortDesc {
		dir, missingFirst = "DESC", !missingFirst
	}
	nulls := " NULLS LAST"
	if missingFirst {
		nulls = " NULLS FIRST"
	}
	return " ORDER BY array_position(" + lq.Arg(r.IDs) + "::text[], " + column + ") " + dir + nulls + ", " + tieBreaker
}

// orderBy 는 허용한 열만 정렬에 쓴다. 비거나 모르는 열이면 created_at 최신순이다(litellm 기본)
func orderBy(column string, allowed []string, order SortOrder, tieBreaker string) string {
	for _, a := range allowed {
		if a == column {
			dir := "ASC"
			if order == SortDesc {
				dir = "DESC"
			}
			return " ORDER BY " + column + " " + dir + ", " + tieBreaker
		}
	}
	return " ORDER BY created_at DESC, " + tieBreaker
}
