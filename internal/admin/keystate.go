package admin

import (
	"errors"
	"fmt"
	"net/http"

	"llm-gateway/internal/auth"
	"llm-gateway/internal/core"
	"llm-gateway/internal/limits"
)

func (h *Handlers) blockKey(w http.ResponseWriter, r *http.Request)   { h.setKeyBlocked(w, r, true) }
func (h *Handlers) unblockKey(w http.ResponseWriter, r *http.Request) { h.setKeyBlocked(w, r, false) }

// setKeyBlocked 는 litellm 처럼 권한을 존재 확인보다 먼저 본다(J 3.8). 개인 키는 소유자도 막을 수 없다
func (h *Handlers) setKeyBlocked(w http.ResponseWriter, r *http.Request, blocked bool) {
	var req struct {
		Key *string `json:"key"`
	}
	raw, ok := requestBody(w, r, &req)
	if !ok {
		return
	}
	if req.Key == nil {
		validationError{missing(raw, "key")}.write(w)
		return
	}
	if !validKeyFormat(*req.Key) {
		core.ProxyError{Status: 400, Message: "Invalid key format.", Type: "bad_request_error", Param: "key"}.Write(w)
		return
	}
	ctx := r.Context()
	p := principal(ctx)
	token := auth.TokenOf(*req.Key)
	route := "/key/block"
	if !blocked {
		route = "/key/unblock"
	}
	key, err := h.keys.Find(ctx, token)
	if errors.Is(err, auth.ErrKeyNotFound) {
		if p.IsAdmin() {
			core.ProxyError{Status: 404, Message: "Key not found.", Type: "not_found_error", Param: "key"}.Write(w)
		} else {
			detailError(404, "Key not found: "+token).Write(w)
		}
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	allowed := p.IsAdmin()
	if !allowed && key.TeamID != nil {
		if allowed, err = h.teamMemberMay(ctx, p, *key.TeamID, route); err != nil {
			h.internalError(w, r, err)
			return
		}
	}
	if !allowed {
		detailError(403, fmt.Sprintf("Only proxy admins, team admins, or org admins can call %s. user_role=%s, user_id=%s", route, p.Role, p.UserID)).Write(w)
		return
	}
	updated, err := h.keys.SetBlocked(ctx, token, blocked, p.UserID)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	kr, err := h.keyRowOf(ctx, updated)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	core.WriteJSON(w, http.StatusOK, kr)
}

// resetKeySpend 는 litellm 처럼 값 검증을 권한 검사보다 먼저 한다. 오류는 (B) 모양이다(J 3.10)
func (h *Handlers) resetKeySpend(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ResetTo *float64 `json:"reset_to"`
	}
	raw, ok := requestBody(w, r, &req)
	if !ok {
		return
	}
	if req.ResetTo == nil {
		validationError{missing(raw, "reset_to")}.write(w)
		return
	}
	ctx := r.Context()
	p := principal(ctx)
	input := r.PathValue("key")
	key, err := h.keys.Find(ctx, auth.TokenOf(input))
	if errors.Is(err, auth.ErrKeyNotFound) {
		detailError(404, "Key "+input+" not found.").Write(w)
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	policies, err := h.limits.Find(ctx, limits.ScopeKey, []string{key.Token})
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	policy := policies[key.Token]
	resetTo := *req.ResetTo
	switch {
	case resetTo < 0:
		detailError(400, "reset_to must be >= 0").Write(w)
		return
	case resetTo > policy.Spend:
		detailError(400, fmt.Sprintf("reset_to (%v) must be <= current spend (%v)", resetTo, policy.Spend)).Write(w)
		return
	case policy.MaxBudget != nil && resetTo > *policy.MaxBudget:
		detailError(400, fmt.Sprintf("reset_to (%v) must be <= budget (%v)", resetTo, *policy.MaxBudget)).Write(w)
		return
	}
	allowed := p.IsAdmin()
	if !allowed && key.TeamID != nil {
		if allowed, err = h.teamMemberMay(ctx, p, *key.TeamID, "/key/{key_id}/reset_spend"); err != nil {
			h.internalError(w, r, err)
			return
		}
	}
	if !allowed {
		detailError(403, "You must be a proxy admin or team admin to reset key spend").Write(w)
		return
	}
	previous, err := h.limits.SetSpend(ctx, limits.ScopeKey, key.Token, resetTo)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	core.WriteJSON(w, http.StatusOK, row{"key_hash": key.Token, "spend": resetTo, "previous_spend": previous,
		"max_budget": policy.MaxBudget, "budget_reset_at": utc(policy.BudgetResetAt)})
}
