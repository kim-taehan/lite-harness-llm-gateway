package core

import (
	"math"
	"strconv"
	"strings"
)

// PyFloat 는 Python str(float) 모양이다(0.0, 12.5, 5e-06). litellm 이 헤더·오류 문구에 넣는 숫자와 같은 글자를 내기 위해 쓴다
func PyFloat(v float64) string {
	if abs := math.Abs(v); abs != 0 && (abs < 1e-4 || abs >= 1e16) {
		return strconv.FormatFloat(v, 'e', -1, 64)
	}
	s := strconv.FormatFloat(v, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}
