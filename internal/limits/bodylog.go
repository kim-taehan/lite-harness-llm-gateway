package limits

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"llm-gateway/internal/core"
)

// 요청·응답 본문 저장. litellm 의 general_settings.store_prompts_in_spend_logs 와 같은 스위치이고 기본은 꺼져 있다.
// 값은 IP 허용 목록과 같은 setting 행(general_settings)의 한 칸이다

const (
	// BodyLoggingField 는 general_settings 안의 칸 이름이다(litellm 과 같다)
	BodyLoggingField   = "store_prompts_in_spend_logs"
	bodyLoggingSetting = "general_settings"
	// bodyLoggingTTL 은 스위치 캐시 시간이다. 이 인스턴스가 바꾼 것은 바로, 다른 인스턴스가 바꾼 것은 이 시간 안에 반영된다
	bodyLoggingTTL = 30 * time.Second
)

// RequestBody 는 요청 하나의 본문이다. 세 칸 모두 JSON 이고, 대시보드 로그 상세(GET /spend/logs/ui/{request_id})가 그대로 읽는다
type RequestBody struct {
	Messages           json.RawMessage
	Response           json.RawMessage
	ProxyServerRequest json.RawMessage
}

// BodyLogging 은 본문 저장 스위치다. 추론 경로는 요청마다 Enabled 로 묻고, 관리 API 가 Set·Reset 으로 바꾼다
type BodyLogging struct {
	settings *core.Settings
	now      func() time.Time
	logger   *slog.Logger

	mu          sync.Mutex
	enabled     bool
	nextRefresh time.Time
}

func NewBodyLogging(settings *core.Settings, now func() time.Time, logger *slog.Logger) *BodyLogging {
	return &BodyLogging{settings: settings, now: now, logger: logger}
}

// Enabled 는 지금 본문을 저장하는지다. 설정을 읽지 못하면 마지막 값을 쓰고, 한 번도 읽지 못했으면 저장하지 않는다
// (본문 저장은 켜는 쪽이 개인정보 위험이라, 모를 때는 끈 쪽으로 둔다. 요청 처리는 막지 않는다)
func (b *BodyLogging) Enabled(ctx context.Context) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.now().Before(b.nextRefresh) {
		return b.enabled
	}
	stored, err := b.Stored(ctx)
	if err != nil {
		b.logger.Warn("본문 저장 설정을 읽지 못해 마지막 값을 쓴다", "enabled", b.enabled, "err", err)
		b.nextRefresh = b.now().Add(bodyLoggingTTL)
		return b.enabled
	}
	b.enabled, b.nextRefresh = stored != nil && *stored, b.now().Add(bodyLoggingTTL)
	return b.enabled
}

// Invalidate 는 캐시를 비워 다음 요청이 DB 에서 다시 읽게 한다(저장이 트랜잭션째 되돌려졌을 때)
func (b *BodyLogging) Invalidate() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nextRefresh = time.Time{}
}

// Stored 는 저장된 값이다. 한 번도 정하지 않았거나 지웠으면 nil 이다(관리 화면은 이때 기본값 false 를 보인다)
func (b *BodyLogging) Stored(ctx context.Context) (*bool, error) {
	current, err := b.settings.Get(ctx, bodyLoggingSetting)
	if err != nil {
		return nil, err
	}
	value, ok := current[BodyLoggingField].(bool)
	if !ok {
		return nil, nil
	}
	return &value, nil
}

// Set 은 값을 저장하고 이 인스턴스에 바로 반영한다. 같은 행의 다른 칸(IP 허용 목록)은 그대로 둔다
func (b *BodyLogging) Set(ctx context.Context, enabled bool) error {
	return b.change(ctx, func(next map[string]any) { next[BodyLoggingField] = enabled }, enabled)
}

// Reset 은 저장된 값을 지워 기본값(끔)으로 되돌린다
func (b *BodyLogging) Reset(ctx context.Context) error {
	return b.change(ctx, func(next map[string]any) { delete(next, BodyLoggingField) }, false)
}

func (b *BodyLogging) change(ctx context.Context, edit func(map[string]any), enabled bool) error {
	err := b.settings.Update(ctx, bodyLoggingSetting, func(current map[string]any) (map[string]any, error) {
		next := maps.Clone(current)
		if next == nil {
			next = map[string]any{}
		}
		edit(next)
		return next, nil
	})
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.enabled, b.nextRefresh = enabled, b.now().Add(bodyLoggingTTL)
	return nil
}

// RequestBody 는 저장된 본문이다. 없으면(저장을 켜기 전의 요청이거나 아직 배치가 쓰지 않았으면) nil 이다
func (q *UsageQuery) RequestBody(ctx context.Context, requestID string) (*RequestBody, error) {
	var body RequestBody
	err := q.db.Q(ctx).QueryRow(ctx, "SELECT messages, response, proxy_server_request FROM request_body WHERE request_id = $1", requestID).
		Scan(&body.Messages, &body.Response, &body.ProxyServerRequest)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &body, nil
}
