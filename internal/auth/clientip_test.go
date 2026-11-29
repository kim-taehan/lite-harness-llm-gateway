package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func requestFrom(peer, forwardedFor string) *http.Request {
	r := httptest.NewRequest("POST", "/login", nil)
	r.RemoteAddr = peer
	if forwardedFor != "" {
		r.Header.Set("X-Forwarded-For", forwardedFor)
	}
	return r
}

func TestClientIP_UsesForwardedForOnlyFromTrustedProxies(t *testing.T) {
	proxies, err := ParseTrustedProxies("10.0.0.5, 172.16.0.0/12")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name         string
		trusted      TrustedProxies
		peer, header string
		want         string
	}{
		{"신뢰 목록이 비면 헤더를 무시한다", nil, "10.0.0.5:4000", "1.2.3.4", "10.0.0.5"},
		{"신뢰하는 앞단이 알려 준 클라이언트", proxies, "10.0.0.5:4000", "1.2.3.4", "1.2.3.4"},
		{"클라이언트가 앞에 끼워 넣은 위조 값은 무시한다", proxies, "10.0.0.5:4000", "9.9.9.9, 1.2.3.4", "1.2.3.4"},
		{"앞단이 둘이면 신뢰 대역을 건너뛴 오른쪽 주소", proxies, "10.0.0.5:4000", "1.2.3.4, 172.16.3.3", "1.2.3.4"},
		{"신뢰하지 않는 상대의 헤더는 위조일 수 있어 무시한다", proxies, "8.8.8.8:4000", "1.2.3.4", "8.8.8.8"},
		{"헤더가 없으면 직접 연결 주소", proxies, "10.0.0.5:4000", "", "10.0.0.5"},
		{"헤더 값이 IP 가 아니면 직접 연결 주소", proxies, "10.0.0.5:4000", "not-an-ip", "10.0.0.5"},
		{"전부 신뢰 대역이면 직접 연결 주소", proxies, "10.0.0.5:4000", "172.16.3.3", "10.0.0.5"},
		{"IPv6", proxies, "[::1]:4000", "2001:db8::1", "::1"},
	}
	for _, c := range cases {
		if got := c.trusted.clientIP(requestFrom(c.peer, c.header)); got != c.want {
			t.Errorf("%s: %q, 기대 %q", c.name, got, c.want)
		}
	}
}

// 앞단 주소를 IPv6 모양(::ffff:10.0.0.5)으로 적어도 같은 주소로 믿는다(IP 허용 목록과 같은 해석)
func TestParseTrustedProxies_MappedIPv4MatchesThePlainAddress(t *testing.T) {
	proxies, err := ParseTrustedProxies("::ffff:10.0.0.5")
	if err != nil {
		t.Fatal(err)
	}
	if got := proxies.clientIP(requestFrom("10.0.0.5:4000", "1.2.3.4")); got != "1.2.3.4" {
		t.Errorf("앞단을 믿지 않았다: %q", got)
	}
}

// CLI 로그인 시작 기록은 창이 지난 IP 를 지운다(한 번 온 IP 마다 영원히 남지 않게)
func TestCLIFlows_StartRecordsOfIdleIPsAreSwept(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	f := newCLIFlows(func() time.Time { return now })
	f.start("ip-a")
	now = now.Add(cliStartWindow)
	f.start("ip-b")
	if _, ok := f.starts["ip-a"]; ok || len(f.starts) != 1 {
		t.Errorf("남은 시작 기록 = %v", f.starts)
	}
}

func TestParseTrustedProxies_RejectsBadEntriesAndAcceptsEmpty(t *testing.T) {
	if p, err := ParseTrustedProxies(""); err != nil || len(p) != 0 {
		t.Errorf("빈 값 = %v, %v", p, err)
	}
	for _, bad := range []string{"not-an-ip", "10.0.0.5, nope", "10.0.0.0/99"} {
		if _, err := ParseTrustedProxies(bad); err == nil {
			t.Errorf("%q 가 받아들여졌다", bad)
		}
	}
}
