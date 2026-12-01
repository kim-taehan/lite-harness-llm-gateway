package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sync"
	"time"

	"llm-gateway/internal/core"
)

// hashKey 는 저장·조회에 쓰는 키 해시다. 원문은 저장하지 않는다(설계 6장). litellm 의 hash_token 과 같은 sha256 hex 다
func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// TokenOf 는 관리 API 가 받은 키 값을 저장 해시로 바꾼다. litellm hash_token_if_needed 처럼
// sk- 로 시작하면 원문으로 보고 해시하고, 아니면 이미 해시로 본다(대시보드는 해시를 보낸다)
func TokenOf(keyOrHash string) string {
	if len(keyOrHash) >= 3 && keyOrHash[:3] == "sk-" {
		return hashKey(keyOrHash)
	}
	return keyOrHash
}

// resolvedKey 는 검증에 필요한 것을 한 번에 읽어 둔 키다. 만료는 시각이 지나면 바뀌므로 캐시하지 않고 매번 본다
type resolvedKey struct {
	key  Key
	role core.Role // 키 소유자의 역할. 사용자 행이 없으면 빈 문자열(litellm 의 role=None)
	// 키 소유자가 정지한 계정이다(SEC-05)
	userDisabled bool
	teamBlocked  bool
	teamModels   []string
	// 팀의 metadata. 가드레일 설정(guardrails.go)을 읽는다
	teamMetadata map[string]any
	// 키가 프로젝트에 속할 때의 프로젝트 차단 여부와 허용 모델
	projectBlocked bool
	projectModels  []string
	// 키의 팀이 속한 조직(없으면 빈 문자열)
	organizationID string
}

// KeyCache 는 검증한 키를 잠깐 기억해 요청마다 DB 를 읽지 않게 한다. 키·팀·사용자를 바꾸는 쪽(차단·삭제·수정)이 그 자리에서 지우고,
// 다른 인스턴스에서 바뀐 것은 TTL 이 지나면 반영된다(설계 3.2). 없는 키는 기억하지 않는다(아무 문자열이나 보내 캐시를 채우지 못하게).
// 지울 때마다 세대를 올린다. DB 에서 옛 값을 읽는 사이 누가 지웠으면 그 옛 값을 다시 넣지 않기 위해서다(넣으면 차단한 키가 TTL 동안 통과한다)
type KeyCache struct {
	ttl time.Duration
	now func() time.Time

	mu         sync.Mutex
	entries    map[string]cachedKey
	generation uint64
}

type cachedKey struct {
	value   resolvedKey
	expires time.Time
}

// NewKeyCache 의 TTL 은 litellm 기본(DEFAULT_MANAGEMENT_OBJECT_IN_MEMORY_CACHE_TTL 60초)과 같게 쓴다
func NewKeyCache(ttl time.Duration, now func() time.Time) *KeyCache {
	return &KeyCache{ttl: ttl, now: now, entries: map[string]cachedKey{}}
}

// lookup 은 기억한 값이다. 없으면 지금 세대를 돌려주고, 부르는 쪽은 DB 에서 읽은 값을 그 세대로 store 한다
func (c *KeyCache) lookup(token string) (resolvedKey, uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[token]
	if !ok || !c.now().Before(entry.expires) {
		delete(c.entries, token)
		return resolvedKey{}, c.generation, false
	}
	return entry.value, c.generation, true
}

// store 는 lookup 이후 지운 일이 없을 때만 넣는다
func (c *KeyCache) store(token string, value resolvedKey, generation uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != c.generation {
		return
	}
	c.entries[token] = cachedKey{value: value, expires: c.now().Add(c.ttl)}
}

// removeWhere 는 조건에 맞는 항목을 지우고 세대를 올린다
func (c *KeyCache) removeWhere(match func(token string, r resolvedKey) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	for token, entry := range c.entries {
		if match(token, entry.value) {
			delete(c.entries, token)
		}
	}
}

func (c *KeyCache) forget(tokens ...string) {
	c.removeWhere(func(token string, _ resolvedKey) bool { return slices.Contains(tokens, token) })
}

// forgetTeam 은 팀을 막거나 지울 때 그 팀 키를 모두 지운다
func (c *KeyCache) forgetTeam(teamIDs ...string) {
	c.removeWhere(func(_ string, r resolvedKey) bool {
		return r.key.TeamID != nil && slices.Contains(teamIDs, *r.key.TeamID)
	})
}

// forgetProject 는 프로젝트를 막거나 모델을 바꿀 때 그 프로젝트 키를 모두 지운다
func (c *KeyCache) forgetProject(projectID string) {
	c.removeWhere(func(_ string, r resolvedKey) bool {
		return r.key.ProjectID != nil && *r.key.ProjectID == projectID
	})
}

// forgetUser 는 사용자 역할·정지가 바뀌거나 지울 때 그 사용자 키를 모두 지운다
func (c *KeyCache) forgetUser(userIDs ...string) {
	c.removeWhere(func(_ string, r resolvedKey) bool {
		return r.key.UserID != nil && slices.Contains(userIDs, *r.key.UserID)
	})
}
