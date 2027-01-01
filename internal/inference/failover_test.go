package inference

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// 재시도·쿨다운·폴백의 판단: litellm router.py·cooldown_handlers.py 와 같은 규칙(연결 오류 쿨다운만 다르다)

func TestNextAfter_ClassifiesLikeLitellm(t *testing.T) {
	for _, c := range []struct {
		outcome attemptOutcome
		group   int
		want    nextStep
	}{
		{attemptOutcome{connError: true}, 1, retrySameModel},
		{attemptOutcome{status: 500}, 1, retrySameModel},
		{attemptOutcome{status: 503}, 2, retrySameModel},
		{attemptOutcome{status: 429}, 1, retrySameModel},
		{attemptOutcome{status: 408}, 1, retrySameModel},
		{attemptOutcome{status: 401}, 2, retrySameModel}, // 다른 배포는 키가 다를 수 있다
		{attemptOutcome{status: 401}, 1, tryNextModel},
		{attemptOutcome{status: 404}, 2, tryNextModel},
		{attemptOutcome{status: 400}, 2, giveUp}, // 요청이 틀렸다. 다른 모델에도 같다
		{attemptOutcome{status: 422}, 1, giveUp},
		{attemptOutcome{internal: true}, 2, giveUp}, // 업스트림 키를 못 푼 것은 배포 탓이 아니다
	} {
		if got := nextAfter(c.outcome, c.group); got != c.want {
			t.Errorf("%+v (배포 %d개) = %v, 기대 %v", c.outcome, c.group, got, c.want)
		}
	}
}

func deployment(id string, params map[string]any) Deployment {
	return Deployment{ID: id, ModelName: "m", Weight: 1, ExtraParams: params}
}

func TestChooseDeployment_LowestOrderFirstAndUntriedBeforeTried(t *testing.T) {
	primary := deployment("primary", map[string]any{"order": 1.0}) // DB 에서 읽은 숫자는 float64 다
	backup := deployment("backup", map[string]any{"order": json.Number("2")})
	unordered := deployment("unordered", nil)
	all := []Deployment{backup, unordered, primary}
	for range 20 {
		if got := chooseDeployment(all, map[string]bool{}, pick); got.ID != "primary" {
			t.Fatalf("order 1 이 있으면 그것만 써야 한다: %s", got.ID)
		}
	}
	if got := chooseDeployment(all, map[string]bool{"primary": true}, pick); got.ID != "backup" {
		t.Errorf("주 서버가 실패한 뒤에는 다음 order: %s", got.ID)
	}
	if got := chooseDeployment(all, map[string]bool{"primary": true, "backup": true, "unordered": true}, pick); got.ID != "primary" {
		t.Errorf("모두 보냈으면 처음 규칙으로 돌아간다: %s", got.ID)
	}
	plain := []Deployment{deployment("a", nil), deployment("b", nil)}
	if got := chooseDeployment(plain, map[string]bool{"a": true}, pick); got.ID != "b" {
		t.Errorf("실패한 배포를 먼저 피한다: %s", got.ID)
	}
}

func TestLeastBusy_FewestInFlightWinsAndTiesGoToTheFirst(t *testing.T) {
	a, b, c := deployment("a", nil), deployment("b", nil), deployment("c", nil)
	b.Weight = 100 // least-busy 는 weight 를 보지 않는다
	if got := leastBusy([]Deployment{a, b, c}, []int64{3, 1, 2}); got.ID != "b" {
		t.Errorf("가장 적은 배포 = %s, b", got.ID)
	}
	if got := leastBusy([]Deployment{a, b, c}, []int64{2, 0, 0}); got.ID != "b" {
		t.Errorf("같으면 앞의 배포 = %s, b", got.ID)
	}
}

func TestCooldowns_FollowLitellmRulesExceptConnectionErrors(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	c := NewCooldowns(func() time.Time { return now })
	s := defaultRouterSettings()
	group := []Deployment{deployment("a", nil), deployment("b", nil)}
	cooling := func() []string {
		left, _ := c.available(group)
		var ids []string
		for _, d := range group {
			found := false
			for _, l := range left {
				found = found || l.ID == d.ID
			}
			if !found {
				ids = append(ids, d.ID)
			}
		}
		return ids
	}

	// 연결 오류는 바로 뺀다(litellm 과 다른 점). 쿨다운 시간이 지나면 돌아온다
	c.record("a", 2, attemptOutcome{connError: true}, s)
	if got := cooling(); len(got) != 1 || got[0] != "a" {
		t.Fatalf("연결 오류 뒤 쿨다운 = %v", got)
	}
	now = now.Add(s.CooldownTime)
	if got := cooling(); len(got) != 0 {
		t.Fatalf("쿨다운 시간이 지났는데 = %v", got)
	}

	// 500 은 1분에 5건 이상, 실패율 50% 초과일 때만
	now = now.Add(time.Minute)
	for range 2 {
		c.record("b", 2, attemptOutcome{status: 200}, s)
	}
	for range 2 {
		c.record("b", 2, attemptOutcome{status: 500}, s)
	}
	if got := cooling(); len(got) != 0 {
		t.Fatalf("4건에서 빼면 안 된다: %v", got)
	}
	c.record("b", 2, attemptOutcome{status: 500}, s) // 5건 중 3건 실패
	if got := cooling(); len(got) != 1 || got[0] != "b" {
		t.Fatalf("실패율 규칙 = %v", got)
	}

	// 배포가 하나뿐인 모델은 어떤 오류로도 빼지 않는다
	solo := []Deployment{deployment("solo", nil)}
	c.record("solo", 1, attemptOutcome{connError: true}, s)
	c.record("solo", 1, attemptOutcome{status: 429}, s)
	if left, _ := c.available(solo); len(left) != 1 {
		t.Error("배포가 하나뿐인데 뺐다")
	}

	// allowed_fails 를 정하면 이번 분 실패 수가 그보다 많을 때 뺀다
	now = now.Add(time.Minute)
	two := 2
	strict := s
	strict.AllowedFails = &two
	for range 2 {
		c.record("a", 2, attemptOutcome{status: 500}, strict)
	}
	if got := cooling(); len(got) != 0 {
		t.Fatalf("허용 실패 수 안인데 = %v", got)
	}
	c.record("a", 2, attemptOutcome{status: 500}, strict)
	if left, wait := c.available([]Deployment{group[0]}); len(left) != 0 || wait != 5 {
		t.Errorf("허용 실패 수를 넘었는데 = %v 남은 %v초", left, wait)
	}
}

func TestRouterSettings_ParseValidateAndFallbackLookup(t *testing.T) {
	s, err := parseRouterSettings(map[string]any{"num_retries": json.Number("1"), "retry_after": 2.0, "allowed_fails": 3.0, "cooldown_time": 0.0,
		"fallbacks": []any{map[string]any{"m1": []any{"m2", "m1", "m3"}}, map[string]any{"*": []any{"m9"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if s.NumRetries != 1 || s.RetryAfter != 2*time.Second || s.AllowedFails != nil || s.CooldownTime != 5*time.Second {
		t.Errorf("읽은 값 = %+v(allowed_fails 3 은 정하지 않은 것, cooldown_time 0 은 기본값)", s)
	}
	if got := s.fallbacksFor("m1"); len(got) != 2 || got[0] != "m2" || got[1] != "m3" {
		t.Errorf("m1 의 폴백 = %v(자기 자신은 뺀다)", got)
	}
	if got := s.fallbacksFor("other"); len(got) != 1 || got[0] != "m9" {
		t.Errorf("줄이 없는 모델은 * = %v", got)
	}
	many := RouterSettings{Fallbacks: []map[string][]string{{"m": {"a", "b", "c", "d", "e", "f"}}}}
	if got := many.fallbacksFor("m"); len(got) != defaultMaxFallbacks {
		t.Errorf("폴백은 최대 %d단계 = %v", defaultMaxFallbacks, got)
	}
	for _, bad := range []map[string]any{
		{"num_retries": -1.0}, {"num_retries": 1.5}, {"num_retries": 11.0}, {"retry_after": 61.0}, {"cooldown_time": "5"},
		{"fallbacks": map[string]any{"m1": []any{"m2"}}}, {"fallbacks": []any{map[string]any{"m1": "m2"}}},
		{"fallbacks": []any{map[string]any{"a": []any{"b"}, "c": []any{"d"}}}},
	} {
		if _, err := parseRouterSettings(bad); !errors.Is(err, ErrRouterSettingInvalid) {
			t.Errorf("%v 를 받았다: %v", bad, err)
		}
	}
}

func TestRetryAfter_SecondsAndDates(t *testing.T) {
	now := time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)
	for header, want := range map[string]time.Duration{
		"3": 3 * time.Second, " 60 ": time.Minute, "61": 0, "0": 0, "-5": 0, "": 0, "soon": 0,
		"Fri, 01 Jan 2027 09:00:20 GMT": 20 * time.Second,
		"Fri, 01 Jan 2027 08:59:00 GMT": 0, // 이미 지났다
		"Fri, 01 Jan 2027 10:00:00 GMT": 0, // 60초보다 멀다
	} {
		if got := retryAfter(header, now); got != want {
			t.Errorf("%q = %v, want %v", header, got, want)
		}
	}
}

func TestRetryDelay_ImmediateWithOtherDeploymentsElseBackoff(t *testing.T) {
	s := defaultRouterSettings()
	last := &upstreamFailure{}
	if d := retryDelay(last, 2, 1, s); d != 0 {
		t.Errorf("다른 배포가 있으면 바로 = %v", d)
	}
	if d := retryDelay(last, 1, 1, s); d != 500*time.Millisecond {
		t.Errorf("첫 재시도 = %v", d)
	}
	if d := retryDelay(last, 1, 6, s); d != 8*time.Second {
		t.Errorf("최대 = %v", d)
	}
	if d := retryDelay(&upstreamFailure{retryAfter: 3 * time.Second}, 1, 1, s); d != 3*time.Second {
		t.Errorf("업스트림 Retry-After = %v", d)
	}
	s.RetryAfter = 2 * time.Second
	if d := retryDelay(last, 1, 1, s); d != 2*time.Second {
		t.Errorf("retry_after 보다 짧게 기다리지 않는다 = %v", d)
	}
}
