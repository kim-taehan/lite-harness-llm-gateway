package core

import "testing"

// litellm(Python str(float))과 같은 글자여야 한다
func TestPyFloat_MatchesPythonStr(t *testing.T) {
	for v, want := range map[float64]string{0: "0.0", 10: "10.0", 12.5: "12.5", 0.007: "0.007", 5e-06: "5e-06", 0.0001: "0.0001", 1e16: "1e+16", -2: "-2.0"} {
		if got := PyFloat(v); got != want {
			t.Errorf("PyFloat(%v) = %q, 기대 %q", v, got, want)
		}
	}
}
