package admin

import (
	"bytes"
	"cmp"
	"encoding/csv"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"

	"llm-gateway/internal/core"
	"llm-gateway/internal/limits"
)

// GET /gateway/spend/monthly — 관리 화면 "활동 → 비용"의 월 지출 보고서(litellm 에 없는 우리 API,
// docs/superpowers/specs/2026-12-14-spend-report-design.md). 부서(팀)별 월 청구에 쓴다.
// litellm 의 /global/spend/report 는 UTC 하루 단위라 월 마감과 맞지 않아 따로 둔다.
// 달은 한국 시간으로 자른다. 실행 파일 이미지에 시간대 DB 가 없을 수 있어 고정 오프셋을 쓴다

var billingZone = time.FixedZone("KST", 9*60*60)

type spendSum struct {
	spend                    float64
	requests, prompt, output int64
}

func (s *spendSum) add(r limits.SpendRow) {
	s.spend += r.Spend
	s.requests += r.Requests
	s.prompt += r.PromptTokens
	s.output += r.CompletionTokens
}

func (s *spendSum) fields(out row) row {
	out["spend"], out["requests"], out["prompt_tokens"], out["completion_tokens"] = s.spend, s.requests, s.prompt, s.output
	return out
}

// spendNode 는 팀 → 사람 → 모델 나무의 한 마디다. id 가 빈 문자열이면 기록에 값이 없는 묶음(팀 없음 등)이다
type spendNode struct {
	spendSum
	children map[string]*spendNode
}

func (n *spendNode) child(id string) *spendNode {
	if n.children == nil {
		n.children = map[string]*spendNode{}
	}
	if n.children[id] == nil {
		n.children[id] = &spendNode{}
	}
	return n.children[id]
}

// sorted 는 자식 id 를 금액이 큰 순, 같으면 id 순으로 준다
func (n *spendNode) sorted() []string {
	return slices.SortedFunc(maps.Keys(n.children), func(a, b string) int {
		return cmp.Or(cmp.Compare(n.children[b].spend, n.children[a].spend), cmp.Compare(a, b))
	})
}

func buildSpendTree(rows []limits.SpendRow) *spendNode {
	root := &spendNode{}
	for _, r := range rows {
		team := root.child(deref(r.TeamID))
		user := team.child(deref(r.UserID))
		model := user.child(r.Model)
		for _, n := range []*spendNode{root, team, user, model} {
			n.add(r)
		}
	}
	return root
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func orNull(id string) any {
	if id == "" {
		return nil
	}
	return id
}

// billingMonth 는 month(YYYY-MM, 비면 이번 달)의 한국 시간 시작과 끝이다
func billingMonth(month string, now time.Time) (time.Time, time.Time, bool) {
	if month == "" {
		month = now.In(billingZone).Format("2006-01")
	}
	start, err := time.ParseInLocation("2006-01", month, billingZone)
	if err != nil {
		return time.Time{}, time.Time{}, false
	}
	return start, start.AddDate(0, 1, 0), true
}

func (h *reportHandlers) monthlySpend(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !principal(ctx).CanViewAll() {
		detailError(http.StatusForbidden, "Only proxy admins can view the spend report.").Write(w)
		return
	}
	start, end, ok := billingMonth(r.URL.Query().Get("month"), h.now())
	if !ok {
		detailError(http.StatusBadRequest, "month must be YYYY-MM").Write(w)
		return
	}
	rows, err := h.usage.SpendBetween(ctx, start, end)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	tree := buildSpendTree(rows)
	labels := h.spendLabels(r, tree)
	if labels.err != nil {
		h.internalError(w, r, labels.err)
		return
	}
	month := start.Format("2006-01")
	if r.URL.Query().Get("format") == "csv" {
		writeSpendCSV(w, month, tree, labels)
		return
	}
	previous, err := h.usage.TotalSpendBetween(ctx, start.AddDate(0, -1, 0), start)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	core.WriteJSON(w, http.StatusOK, row{
		"month": month, "start": start.UTC(), "end": end.UTC(),
		"total":                tree.fields(row{}),
		"previous_total_spend": previous,
		"teams":                spendTeamRows(tree, labels),
	})
}

// spendLabels 는 팀 이름과 사람 이메일이다. 지워진 팀·사람은 맵에 없어 id 만 나간다
type spendLabelSet struct {
	teams  map[string]*string
	emails map[string]*string
	err    error
}

func (h *reportHandlers) spendLabels(r *http.Request, tree *spendNode) spendLabelSet {
	var teamIDs, userIDs []string
	for teamID, team := range tree.children {
		if teamID != "" {
			teamIDs = append(teamIDs, teamID)
		}
		for userID := range team.children {
			if userID != "" && !slices.Contains(userIDs, userID) {
				userIDs = append(userIDs, userID)
			}
		}
	}
	labels := spendLabelSet{teams: map[string]*string{}, emails: map[string]*string{}}
	if len(teamIDs) > 0 {
		if labels.teams, labels.err = h.teamAliases(r.Context(), teamIDs); labels.err != nil {
			return labels
		}
	}
	users, err := h.users.FindAll(r.Context(), userIDs)
	for _, u := range users {
		labels.emails[u.UserID] = u.UserEmail
	}
	labels.err = err
	return labels
}

func spendTeamRows(tree *spendNode, labels spendLabelSet) []row {
	teams := []row{}
	for _, teamID := range tree.sorted() {
		team := tree.children[teamID]
		users := []row{}
		for _, userID := range team.sorted() {
			user := team.children[userID]
			models := []row{}
			for _, model := range user.sorted() {
				models = append(models, user.children[model].fields(row{"model": model}))
			}
			users = append(users, user.fields(row{"user_id": orNull(userID), "user_email": labels.emails[userID], "models": models}))
		}
		teams = append(teams, team.fields(row{"team_id": orNull(teamID), "team_alias": labels.teams[teamID], "users": users}))
	}
	return teams
}

var spendColumns = []string{"month", "team_id", "team_alias", "user_id", "user_email", "model", "requests", "prompt_tokens", "completion_tokens", "spend"}

// writeSpendCSV 는 가장 잘게 나눈 줄(팀·사람·모델)만 쓴다. 엑셀이 한글을 읽도록 UTF-8 BOM 을 붙인다
func writeSpendCSV(w http.ResponseWriter, month string, tree *spendNode, labels spendLabelSet) {
	var buf bytes.Buffer
	buf.WriteString("\xEF\xBB\xBF")
	cw := csv.NewWriter(&buf)
	cw.UseCRLF = true
	_ = cw.Write(spendColumns) // bytes.Buffer 쓰기는 실패하지 않는다
	for _, teamID := range tree.sorted() {
		team := tree.children[teamID]
		for _, userID := range team.sorted() {
			user := team.children[userID]
			for _, model := range user.sorted() {
				s := user.children[model]
				_ = cw.Write([]string{month, csvCell(teamID), csvCell(labels.teams[teamID]), csvCell(userID), csvCell(labels.emails[userID]), csvCell(model),
					strconv.FormatInt(s.requests, 10), strconv.FormatInt(s.prompt, 10), strconv.FormatInt(s.output, 10), csvCell(s.spend)})
			}
		}
	}
	cw.Flush()
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", `attachment; filename="spend-`+month+`.csv"`)
	_, _ = w.Write(buf.Bytes()) // 쓰기 실패는 클라이언트가 끊은 것이다
}
