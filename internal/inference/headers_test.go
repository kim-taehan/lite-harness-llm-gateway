package inference

import "testing"

// 헤더 값은 litellm(Python str(float))과 같은 글자여야 한다
func TestPyFloat_MatchesPythonStr(t *testing.T) {
	for v, want := range map[float64]string{0: "0.0", 10: "10.0", 12.5: "12.5", 0.007: "0.007", 5e-06: "5e-06", 0.0001: "0.0001", 1e16: "1e+16"} {
		if got := pyFloat(v); got != want {
			t.Errorf("pyFloat(%v) = %q, 기대 %q", v, got, want)
		}
	}
}
