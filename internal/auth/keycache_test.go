package auth

import (
	"testing"
	"time"
)

func TestHashKey_IsSha256HexLikeLitellm(t *testing.T) {
	// printf sk-1234 | shasum -a 256
	const want = "88dc28d0f030c55ed4ab77ed8faf098196cb1c05df778539800c9f1243fe6b4b"
	if got := hashKey("sk-1234"); got != want {
		t.Errorf("hashKey = %s, 기대 %s", got, want)
	}
}

func teamKey(team string) resolvedKey { return resolvedKey{key: Key{TeamID: &team}} }

func TestKeyCache_ExpiresAfterTTLAndRemoves(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := NewKeyCache(30*time.Second, func() time.Time { return now })

	_, gen, _ := c.lookup("h1")
	c.store("h1", teamKey("team-a"), gen)
	c.store("h2", teamKey("team-b"), gen)
	if v, _, ok := c.lookup("h1"); !ok || *v.key.TeamID != "team-a" {
		t.Fatalf("방금 넣은 값: %v %v", v, ok)
	}
	c.forgetTeam("team-b")
	if _, _, ok := c.lookup("h2"); ok {
		t.Error("forgetTeam 이 지우지 않았다")
	}
	now = now.Add(30 * time.Second)
	if _, _, ok := c.lookup("h1"); ok {
		t.Error("TTL 이 지났는데 남았다")
	}
}

// DB 에서 옛 값을 읽는 사이 키를 차단해 캐시를 지웠으면, 읽은 옛 값을 다시 넣지 않는다(넣으면 차단한 키가 TTL 동안 통과한다)
func TestKeyCache_StaleReadAfterForgetIsNotStored(t *testing.T) {
	c := NewKeyCache(time.Minute, time.Now)
	_, gen, _ := c.lookup("h1") // 놓침 → DB 를 읽기 시작
	c.forget("h1")              // 그 사이 다른 요청이 키를 차단
	c.store("h1", teamKey("team-a"), gen)
	if _, _, ok := c.lookup("h1"); ok {
		t.Error("지운 뒤에 옛 값이 다시 들어갔다")
	}
	_, gen, _ = c.lookup("h1")
	c.store("h1", teamKey("team-a"), gen)
	if _, _, ok := c.lookup("h1"); !ok {
		t.Error("지운 일이 없으면 넣어야 한다")
	}
}
