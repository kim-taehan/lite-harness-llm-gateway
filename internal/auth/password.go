package auth

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/scrypt"
)

// 비밀번호는 표준 라이브러리 PBKDF2-SHA256 으로 저장한다(설계 6장, 외부 패키지 없음).
// 저장 문자열 모양: pbkdf2_sha256$<반복 횟수>$<소금 base64>$<해시 base64>. 반복 횟수를 함께 남겨 나중에 올려도 옛 해시를 읽는다
const (
	passwordIterations = 600_000 // OWASP 2023 권고값
	passwordSaltBytes  = 16
	passwordKeyBytes   = 32
)

func hashPassword(password string) (string, error) {
	salt := make([]byte, passwordSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, passwordIterations, passwordKeyBytes)
	if err != nil {
		return "", err
	}
	enc := base64.RawStdEncoding
	return fmt.Sprintf("pbkdf2_sha256$%d$%s$%s", passwordIterations, enc.EncodeToString(salt), enc.EncodeToString(key)), nil
}

// hashSlots 는 동시에 돌릴 PBKDF2 계산 수다. 계산 하나가 CPU 코어 하나를 한참 쓰므로, 공개 로그인 라우트에 요청이 몰려도
// 서버가 다른 일을 못 하게 되지 않도록 제한한다. 슬롯을 기다리다 클라이언트가 끊으면 바로 포기한다
var hashSlots = make(chan struct{}, max(2, runtime.NumCPU()/2))

// verifyPasswordLimited 는 슬롯을 얻어서 verifyPassword 를 돌린다
func verifyPasswordLimited(ctx context.Context, stored, password string) (bool, error) {
	select {
	case hashSlots <- struct{}{}:
		defer func() { <-hashSlots }()
		return verifyPassword(stored, password), nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// PasswordPolicyError 는 비밀번호 정책 위반이다. Message 는 litellm 문구 그대로다(400 validation_error, param=password)
type PasswordPolicyError struct{ Message string }

func (e *PasswordPolicyError) Error() string { return e.Message }

// passwordMinLength 는 litellm 기본 정책이다(password_policy.py): 12자 이상, 대문자·소문자·숫자·특수 문자 각각.
// litellm 이 기본으로 켜는 유출 비밀번호 검사(haveibeenpwned 호출)는 폐쇄망이라 하지 않는다(설계 9장)
const passwordMinLength = 12

func checkPasswordPolicy(password string) error {
	var upper, lower, digit, special bool
	for _, r := range password {
		switch {
		case unicode.IsUpper(r):
			upper = true
		case unicode.IsLower(r):
			lower = true
		case unicode.IsDigit(r):
			digit = true
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			special = true
		}
	}
	var violations []string
	for _, c := range []struct {
		failed bool
		text   string
	}{
		{utf8.RuneCountInString(password) < passwordMinLength, "be at least 12 characters long"},
		{!upper, "include an uppercase letter"},
		{!lower, "include a lowercase letter"},
		{!digit, "include a number"},
		{!special, "include a special character"},
	} {
		if c.failed {
			violations = append(violations, c.text)
		}
	}
	if len(violations) == 0 {
		return nil
	}
	return &PasswordPolicyError{Message: "Password does not meet the required policy: must " + strings.Join(violations, ", ") + "."}
}

// verifyPassword 는 저장 문자열과 맞는지 본다. 모양이 틀린 저장값은 맞지 않는 것으로 본다.
// litellm 에서 옮긴 해시(scrypt·sha256)도 읽는다. 해시는 원문으로 되돌릴 수 없어 옮길 때 바꾸지 못하고, 로그인에 성공하면 다시 저장한다(needsRehash)
func verifyPassword(stored, password string) bool {
	if rest, ok := strings.CutPrefix(stored, "scrypt:"); ok {
		return verifyLitellmScrypt(rest, password)
	}
	if isSHA256Hex(stored) {
		sum := sha256.Sum256([]byte(password))
		return subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(stored)) == 1
	}
	parts := strings.Split(stored, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2_sha256" {
		return false
	}
	iterations, err := strconv.Atoi(parts[1])
	if err != nil || iterations <= 0 {
		return false
	}
	enc := base64.RawStdEncoding
	salt, err1 := enc.DecodeString(parts[2])
	want, err2 := enc.DecodeString(parts[3])
	if err1 != nil || err2 != nil {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iterations, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

// verifyLitellmScrypt 는 litellm hash_password 의 값(base64(소금 16바이트 || 해시 32바이트), N=16384 r=8 p=1)을 확인한다
func verifyLitellmScrypt(encoded, password string) bool {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(raw) <= 16 {
		return false
	}
	salt, want := raw[:16], raw[16:]
	got, err := scrypt.Key([]byte(password), salt, 16384, 8, 1, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

// isSHA256Hex 는 litellm 옛 버전이 저장한 비밀번호(sha256 hex)인지 본다
func isSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}

// needsRehash 는 지금 방식(현재 반복 횟수의 pbkdf2)이 아닌 저장값이다. 로그인에 성공했을 때 다시 저장한다
func needsRehash(stored string) bool {
	return !strings.HasPrefix(stored, fmt.Sprintf("pbkdf2_sha256$%d$", passwordIterations))
}
