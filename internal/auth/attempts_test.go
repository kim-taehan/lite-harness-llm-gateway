package auth

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// blocked 는 실패를 기록하지 않고 막혔는지만 본다
func (a *loginAttempts) blocked(login, ip string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.over(login, ip)
}

// 비밀번호 확인(해시 계산)이 느린 동안 동시에 들어온 요청도 제한을 넘지 못해야 한다
func TestPasswordGate_ConcurrentAttemptsCannotExceedTheLimit(t *testing.T) {
	gate := passwordGate{attempts: newLoginAttempts(time.Now)}
	release := make(chan struct{})
	var verifying, rejected atomic.Int64
	var wg sync.WaitGroup
	const attackers = 30
	for range attackers {
		wg.Go(func() {
			_, err := gate.attempt("kim", "1.1.1.1", func() (User, error) {
				verifying.Add(1)
				<-release
				return User{}, ErrBadCredentials
			})
			if errors.Is(err, ErrTooManyAttempts) {
				rejected.Add(1)
			}
		})
	}
	deadline := time.After(3 * time.Second)
	for verifying.Load()+rejected.Load() < attackers {
		select {
		case <-deadline:
			close(release)
			t.Fatalf("확인 중 %d, 거절 %d: 제한을 넘은 요청이 확인 단계에서 기다리고 있다", verifying.Load(), rejected.Load())
		case <-time.After(5 * time.Millisecond):
		}
	}
	close(release)
	wg.Wait()
	if verifying.Load() > maxFailedLogins {
		t.Errorf("동시에 %d 번 비밀번호를 확인했다(제한 %d)", verifying.Load(), maxFailedLogins)
	}
	if gate.attempts.blocked("kim", "1.1.1.1") != true {
		t.Error("실패가 기록되지 않았다")
	}
}

// 비밀번호가 맞거나 자격 증명과 무관한 오류면 미리 잡아 둔 실패 기록을 되돌린다
func TestPasswordGate_SuccessAndOtherErrorsDoNotCountAsFailures(t *testing.T) {
	gate := passwordGate{attempts: newLoginAttempts(time.Now)}
	for range maxFailedLoginsPerIP + 5 {
		if _, err := gate.attempt("kim", "1.1.1.1", func() (User, error) { return User{}, nil }); err != nil {
			t.Fatalf("성공이 실패로 쌓였다: %v", err)
		}
		if _, err := gate.attempt("lee", "1.1.1.1", func() (User, error) { return User{}, errors.New("db down") }); errors.Is(err, ErrTooManyAttempts) {
			t.Fatal("자격 증명과 무관한 오류가 실패로 쌓였다")
		}
	}
}

func TestLoginAttempts_PairAndIPLimitsAndSweep(t *testing.T) {
	now := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	a := newLoginAttempts(func() time.Time { return now })

	for i := 0; i < maxFailedLogins; i++ {
		a.reserve("kim", "1.1.1.1")
	}
	if !a.blocked("KIM", "1.1.1.1") {
		t.Error("같은 아이디·IP 로 10번 틀리면(대소문자 무시) 막혀야 한다")
	}
	if a.blocked("kim", "2.2.2.2") || a.blocked("lee", "1.1.1.1") {
		t.Error("다른 IP·다른 아이디는 막히지 않아야 한다(남이 계정을 잠그지 못하게)")
	}
	a.succeed("kim", "1.1.1.1")
	if a.blocked("kim", "1.1.1.1") {
		t.Error("성공하면 그 아이디·IP 의 실패는 지워진다")
	}

	// 아이디를 바꿔 가며 같은 IP 로 찔러 보는 것은 IP 총량으로 막는다
	for i := 0; i < maxFailedLoginsPerIP; i++ {
		a.reserve("guess-"+string(rune('a'+i%26))+string(rune('a'+i/26)), "3.3.3.3")
	}
	if !a.blocked("brand-new-id", "3.3.3.3") {
		t.Error("같은 IP 의 실패가 총량을 넘으면 처음 보는 아이디도 막혀야 한다")
	}

	// 창이 지나면 풀리고, 한 번 쓰고 버린 항목은 맵에서 사라진다
	now = now.Add(failedLoginWindow + time.Second)
	if a.blocked("brand-new-id", "3.3.3.3") {
		t.Error("창이 지나면 풀려야 한다")
	}
	a.reserve("someone", "4.4.4.4") // 이 호출이 오래된 항목을 쓸어 낸다
	if len(a.failures) != 2 {
		t.Errorf("오래된 실패 기록이 남았다: %d 개", len(a.failures))
	}
}
