package inference

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"llm-gateway/internal/core"
)

// 라우터 설정(재시도·쿨다운·폴백). litellm 의 router_settings 가운데 우리가 지원하는 칸만 setting 표의 router_settings 행에 둔다.
// 대시보드 Router Settings 화면이 /config/update 의 router_settings 로 쓰고 /get/config/callbacks·/router/settings 로 읽는다

const (
	routerSettingName = "router_settings"
	// routerSettingsTTL 은 캐시 시간이다. 이 인스턴스가 바꾼 것은 바로, 다른 인스턴스가 바꾼 것은 이 시간 안에 반영된다
	routerSettingsTTL = 30 * time.Second

	// litellm 기본값(constants.py, router.py)
	defaultNumRetries   = 2 // openai.DEFAULT_MAX_RETRIES
	defaultAllowedFails = 3 // litellm.allowed_fails. 이 값이면 "정하지 않음"으로 보고 실패율 규칙을 쓴다
	defaultCooldownTime = 5.0
	defaultMaxFallbacks = 5
	maxNumRetries       = 10 // 한 요청이 업스트림을 수십 번 두드리지 않게 막는 상한(litellm 에는 없다)
	maxRetryAfter       = 60.0
)

// KeepaliveSettingKey 는 스트림 keepalive 간격(초)이다. litellm 은 litellm_settings 에 두지만 우리는 같은 화면에서 고치는 라우터 설정과 함께 둔다(설계 4.4)
const KeepaliveSettingKey = "sse_keepalive_ping_interval_seconds"

// RouterSettingKeys 는 우리가 저장하는 router_settings 칸이다(화면에 내는 순서)
var RouterSettingKeys = []string{"routing_strategy", "num_retries", "retry_after", "allowed_fails", "cooldown_time", "fallbacks", KeepaliveSettingKey}

// ErrRouterSettingInvalid 는 값의 모양이 틀린 설정이다. 메시지에 칸 이름이 있다
var ErrRouterSettingInvalid = errors.New("라우터 설정 값이 올바르지 않다")

// RouterSettings 는 지금 적용되는 값이다(저장하지 않은 칸은 litellm 기본값)
type RouterSettings struct {
	RoutingStrategy string // routing.go 의 전략 이름
	NumRetries      int
	RetryAfter      time.Duration
	AllowedFails    *int // nil 이면 실패율 규칙(1분 5건 이상 중 50% 초과)을 쓴다
	CooldownTime    time.Duration
	Fallbacks       []map[string][]string // [{"모델": ["폴백1", "폴백2"]}], "*" 는 모든 모델
	// Keepalive 는 스트림 요청이 업스트림 첫 응답을 기다리는 동안 SSE 주석을 보내는 간격이다. 0 이면 끈다(litellm 기본값)
	Keepalive time.Duration
}

func defaultRouterSettings() RouterSettings {
	return RouterSettings{RoutingStrategy: strategySimpleShuffle, NumRetries: defaultNumRetries, CooldownTime: time.Duration(defaultCooldownTime * float64(time.Second))}
}

// fallbacksFor 는 model 의 폴백 모델이다. 그 모델의 줄이 없으면 "*" 줄을 쓴다. 최대 defaultMaxFallbacks 개다
func (s RouterSettings) fallbacksFor(model string) []string {
	var generic []string
	for _, rule := range s.Fallbacks {
		if targets, ok := rule[model]; ok {
			return capFallbacks(targets, model)
		}
		if targets, ok := rule["*"]; ok && generic == nil {
			generic = targets
		}
	}
	return capFallbacks(generic, model)
}

func capFallbacks(targets []string, model string) []string {
	var out []string
	for _, t := range targets {
		if t != model && len(out) < defaultMaxFallbacks {
			out = append(out, t)
		}
	}
	return out
}

// RouterConfig 는 라우터 설정 저장소다. 추론 경로는 요청마다 Current 로 읽고, 관리 API 가 Update 로 바꾼다
type RouterConfig struct {
	settings *core.Settings
	cache    *core.CachedValue[RouterSettings]
}

func NewRouterConfig(settings *core.Settings, now func() time.Time, logger *slog.Logger) *RouterConfig {
	c := &RouterConfig{settings: settings}
	load := func(ctx context.Context) (RouterSettings, error) {
		stored, err := c.Stored(ctx)
		if err != nil {
			return RouterSettings{}, err
		}
		return parseRouterSettings(stored) // DB 를 손으로 고쳐 틀린 값이 들어갔으면 마지막 값(처음이면 기본값)을 쓴다
	}
	c.cache = core.NewCachedValue(routerSettingName, defaultRouterSettings(), load, routerSettingsTTL, routerSettingsTTL, now, logger)
	return c
}

// Current 는 적용할 값이다. 읽지 못하면 마지막 값(처음이면 litellm 기본값)을 쓴다. 요청 처리는 막지 않는다
func (c *RouterConfig) Current(ctx context.Context) RouterSettings {
	settings, _ := c.cache.Get(ctx) // 한 번도 읽지 못했으면 기본값이 온다
	return settings
}

// Invalidate 는 캐시를 비워 다음 요청이 DB 에서 다시 읽게 한다(저장이 트랜잭션째 되돌려졌을 때)
func (c *RouterConfig) Invalidate() { c.cache.Invalidate() }

// Stored 는 저장된 칸만이다(화면의 출처 표시용)
func (c *RouterConfig) Stored(ctx context.Context) (map[string]any, error) {
	return c.settings.Get(ctx, routerSettingName)
}

// Effective 는 화면에 보일 지금 값이다. 저장하지 않은 칸은 litellm 처럼 기본값을 채운다
func (c *RouterConfig) Effective(ctx context.Context) (map[string]any, error) {
	stored, err := c.Stored(ctx)
	if err != nil {
		return nil, err
	}
	settings, err := parseRouterSettings(stored)
	if err != nil {
		return nil, err
	}
	allowedFails := defaultAllowedFails
	if settings.AllowedFails != nil {
		allowedFails = *settings.AllowedFails
	}
	fallbacks := settings.Fallbacks
	if fallbacks == nil {
		fallbacks = []map[string][]string{}
	}
	var keepalive any // litellm 기본값 None
	if settings.Keepalive > 0 {
		keepalive = settings.Keepalive.Seconds()
	}
	return map[string]any{"routing_strategy": settings.RoutingStrategy, "num_retries": settings.NumRetries, "retry_after": settings.RetryAfter.Seconds(),
		"allowed_fails": allowedFails, "cooldown_time": settings.CooldownTime.Seconds(), "fallbacks": fallbacks, KeepaliveSettingKey: keepalive}, nil
}

// Update 는 changes 의 칸만 바꾼다. 값이 null 인 칸은 지워 기본값으로 되돌린다. 모양이 틀리면 ErrRouterSettingInvalid 이고 아무것도 바꾸지 않는다
func (c *RouterConfig) Update(ctx context.Context, changes map[string]any) error {
	var saved RouterSettings
	err := c.settings.Update(ctx, routerSettingName, func(fields map[string]any) error {
		for key, value := range changes {
			if value == nil {
				delete(fields, key)
				continue
			}
			fields[key] = value
		}
		parsed, err := parseRouterSettings(fields)
		saved = parsed
		return err
	})
	if err != nil {
		return err
	}
	c.cache.Set(saved)
	return nil
}

// parseRouterSettings 는 저장 모양(JSON 객체)을 읽는다. 저장할 때와 읽을 때 같은 검사를 한다
func parseRouterSettings(raw map[string]any) (RouterSettings, error) {
	s := defaultRouterSettings()
	if v, ok := raw["routing_strategy"]; ok {
		name, _ := v.(string)
		if _, known := RoutingStrategies[name]; !known {
			return s, fmt.Errorf("%w: routing_strategy 는 %s 또는 %s 여야 한다", ErrRouterSettingInvalid, strategySimpleShuffle, strategyLeastBusy)
		}
		s.RoutingStrategy = name
	}
	if v, ok := raw["num_retries"]; ok {
		n, ok := wholeNumber(v)
		if !ok || n < 0 || n > maxNumRetries {
			return s, fmt.Errorf("%w: num_retries 는 0~%d 의 정수여야 한다", ErrRouterSettingInvalid, maxNumRetries)
		}
		s.NumRetries = n
	}
	if v, ok := raw["retry_after"]; ok {
		f, ok := number(v)
		if !ok || f < 0 || f > maxRetryAfter {
			return s, fmt.Errorf("%w: retry_after 는 0~%g 초여야 한다", ErrRouterSettingInvalid, maxRetryAfter)
		}
		s.RetryAfter = seconds(f)
	}
	if v, ok := raw["allowed_fails"]; ok {
		n, ok := wholeNumber(v)
		if !ok || n < 0 {
			return s, fmt.Errorf("%w: allowed_fails 는 0 이상의 정수여야 한다", ErrRouterSettingInvalid)
		}
		if n != defaultAllowedFails {
			s.AllowedFails = &n
		}
	}
	if v, ok := raw["cooldown_time"]; ok {
		f, ok := number(v)
		if !ok || f < 0 {
			return s, fmt.Errorf("%w: cooldown_time 은 0 이상의 초여야 한다", ErrRouterSettingInvalid)
		}
		if f > 0 { // litellm 은 0 을 "정하지 않음"으로 보고 기본값을 쓴다(cooldown_time or DEFAULT)
			s.CooldownTime = seconds(f)
		}
	}
	if v, ok := raw[KeepaliveSettingKey]; ok {
		f, ok := number(v)
		if !ok || f < 0 {
			return s, fmt.Errorf("%w: %s 는 0 이상의 초여야 한다(0 은 끔)", ErrRouterSettingInvalid, KeepaliveSettingKey)
		}
		s.Keepalive = seconds(f)
	}
	if v, ok := raw["fallbacks"]; ok {
		rules, err := parseFallbacks(v)
		if err != nil {
			return s, err
		}
		s.Fallbacks = rules
	}
	return s, nil
}

// parseFallbacks 는 [{"모델": ["폴백", …]}, …] 모양이다(litellm 표준 모양). 항목마다 키는 하나다
func parseFallbacks(v any) ([]map[string][]string, error) {
	invalid := fmt.Errorf(`%w: fallbacks 는 [{"모델": ["폴백 모델", …]}, …] 모양이어야 한다`, ErrRouterSettingInvalid)
	list, ok := v.([]any)
	if !ok {
		return nil, invalid
	}
	rules := make([]map[string][]string, 0, len(list))
	for _, item := range list {
		obj, ok := item.(map[string]any)
		if !ok || len(obj) != 1 {
			return nil, invalid
		}
		for model, targets := range obj {
			names, ok := targets.([]any)
			if !ok || model == "" {
				return nil, invalid
			}
			rule := make([]string, 0, len(names))
			for _, name := range names {
				s, ok := name.(string)
				if !ok || s == "" {
					return nil, invalid
				}
				rule = append(rule, s)
			}
			rules = append(rules, map[string][]string{model: rule})
		}
	}
	return rules, nil
}

// number 는 JSON 숫자다(요청 본문은 json.Number, DB 에서 읽은 값은 float64)
func number(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, !math.IsNaN(t) && !math.IsInf(t, 0)
	case json.Number:
		f, err := t.Float64()
		return f, err == nil
	case int:
		return float64(t), true
	}
	return 0, false
}

func wholeNumber(v any) (int, bool) {
	f, ok := number(v)
	if !ok || f != math.Trunc(f) || f > math.MaxInt32 || f < math.MinInt32 {
		return 0, false
	}
	return int(f), true
}

func seconds(f float64) time.Duration { return time.Duration(f * float64(time.Second)) }
