package admin

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"time"

	"llm-gateway/internal/auth"
	"llm-gateway/internal/core"
	"llm-gateway/internal/limits"
)

// regenerateKey 는 POST /key/{key}/regenerate 다(J 3.9). 본문의 key 가 경로보다 우선한다.
// 바꾸는 값(alias·기간·한도)은 새 키에 함께 적용한다. grace_period 가 있으면 옛 키도 그 기간 동안 새 키로 인증된다
func (h *Handlers) regenerateKey(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key         *string             `json:"key"`
		NewKey      *string             `json:"new_key"`
		KeyAlias    core.Change[string] `json:"key_alias"`
		Duration    *string             `json:"duration"`
		GracePeriod *string             `json:"grace_period"`
		limitFields
	}
	if _, ok := requestBody(w, r, &req); !ok {
		return
	}
	input := cmp.Or(derefOr(req.Key, ""), r.PathValue("key"))
	if input == "" {
		proxyError(400, "No key passed in.").Write(w)
		return
	}
	ctx := r.Context()
	p := principal(ctx)
	key, ok := h.keyToRegenerate(w, r, input)
	if !ok {
		return
	}
	patch := auth.KeyPatch{KeyAlias: req.KeyAlias, UpdatedBy: p.UserID}
	if req.Duration != nil && *req.Duration != "" { // 대시보드는 빈 문자열을 보낼 수 있고 litellm 은 무시한다
		expires, err := expiresAfter(*req.Duration, h.now().UTC())
		if err != nil {
			plainProxyError(500, err.Error()).Write(w)
			return
		}
		patch.Expires = core.To(expires)
	}
	plain, regenerated, err := h.rotateKey(ctx, keyRotation{oldToken: key.Token, newKey: req.NewKey, by: p.UserID, graceUntil: h.graceDeadline(req.GracePeriod),
		patch: patch, limitPatch: req.patch()})
	var invalid *limits.InvalidError
	var badKey *auth.InvalidCustomKeyError
	switch {
	case err == nil:
		h.writeRegenerated(w, r, plain, regenerated)
	case errors.As(err, &badKey):
		proxyError(400, badKey.Message).Write(w)
	case errors.Is(err, auth.ErrKeyAliasTaken):
		aliasTakenError(derefOr(req.KeyAlias.Value, "")).Write(w)
	case errors.As(err, &invalid):
		proxyError(400, invalid.Message).Write(w)
	default:
		h.internalError(w, r, err)
	}
}

// keyToRegenerate 는 재발급할 키를 찾고 부른 사람이 바꿀 수 있는지 본다. 아니면 응답을 쓰고 false 를 돌려준다
func (h *Handlers) keyToRegenerate(w http.ResponseWriter, r *http.Request, input string) (auth.Key, bool) {
	ctx := r.Context()
	key, err := h.keys.Find(ctx, auth.TokenOf(input))
	if errors.Is(err, auth.ErrKeyNotFound) {
		proxyError(404, "Key "+input+" not found.").Write(w)
		return auth.Key{}, false
	}
	if err != nil {
		h.internalError(w, r, err)
		return auth.Key{}, false
	}
	allowed, err := h.canModifyKey(ctx, principal(ctx), key, "/key/regenerate")
	if err != nil {
		h.internalError(w, r, err)
		return auth.Key{}, false
	}
	if !allowed {
		proxyError(403, "You are not authorized to regenerate this key").Write(w)
		return auth.Key{}, false
	}
	return key, true
}

func (h *Handlers) writeRegenerated(w http.ResponseWriter, r *http.Request, plain string, regenerated auth.Key) {
	kr, err := h.keyRowOf(r.Context(), regenerated)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	// litellm: token 은 빼고(null) token_id 에 새 해시, key 에 새 원문(이 응답에서만)
	kr["key"], kr["token_id"], kr["token"] = plain, regenerated.Token, nil
	core.WriteJSON(w, http.StatusOK, kr)
}

// graceDeadline 은 grace_period("24h", "2d" 등)가 끝나는 때다. litellm 처럼 비었거나 형식이 틀리거나 0 이하면 유예 없이 바로 폐기한다
func (h *Handlers) graceDeadline(period *string) *time.Time {
	if period == nil || *period == "" {
		return nil
	}
	now := h.now().UTC()
	deadline, err := expiresAfter(*period, now)
	if err != nil || !deadline.After(now) {
		return nil
	}
	return &deadline
}

// rotateKey 는 새 해시로 키를 바꾸고(옛 해시는 graceUntil 까지 남긴다), 그 키의 한도를 새 해시로 옮기고, 바꾸는 값을 적용한다. 한 트랜잭션이다
func (h *Handlers) rotateKey(ctx context.Context, rot keyRotation) (string, auth.Key, error) {
	var plain string
	var rotated auth.Key
	err := h.db.InTx(ctx, func(ctx context.Context) error {
		var err error
		if plain, rotated, err = h.keys.Regenerate(ctx, rot.oldToken, rot.newKey, rot.by, rot.graceUntil); err != nil {
			return err
		}
		if err := h.limits.Retarget(ctx, limits.ScopeKey, rot.oldToken, rotated.Token); err != nil {
			return err
		}
		if rotated, err = h.keys.Update(ctx, rotated.Token, rot.patch); err != nil {
			return err
		}
		_, err = h.limits.Apply(ctx, limits.ScopeKey, rotated.Token, rot.limitPatch)
		return err
	})
	return plain, rotated, err
}

// keyRotation 은 키 재발급 한 번에 필요한 값이다. newKey 가 nil 이면 새로 만들고, graceUntil 이 nil 이면 옛 키를 바로 폐기한다
type keyRotation struct {
	oldToken   string
	newKey     *string
	by         string
	graceUntil *time.Time
	patch      auth.KeyPatch
	limitPatch limits.Patch
}
