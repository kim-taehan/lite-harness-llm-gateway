package limits

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"llm-gateway/internal/core"
)

// UsageEvent 는 요청 하나의 사용량이다. 응답이 끝나거나 끊긴 뒤 추론 경로가 넣는다
type UsageEvent struct {
	RequestID        string
	CreatedAt        time.Time
	KeyToken         string
	UserID           string
	TeamID           string
	ProjectID        string   // 키가 속한 프로젝트. 프로젝트 사용액에 더한다
	OrganizationID   string   // 키의 팀이 속한 조직. 조직 사용액에 더한다
	EndUserID        string   // 요청이 밝힌 고객. 사용액을 고객 한도에 더하는 데만 쓰고 request_log 에는 남기지 않는다
	Tags             []string // 요청이 붙인 태그. 마찬가지로 등록한 태그의 사용액에만 더한다
	Provider         string   // 요청을 처리한 배포의 provider. 예산을 정한 프로바이더의 사용액에만 더한다
	Model            string
	DeploymentID     string
	PromptTokens     int
	CompletionTokens int
	// 내역이다. 캐시는 PromptTokens 에, 추론은 CompletionTokens 에 이미 들어 있다
	CacheReadTokens     int
	CacheCreationTokens int
	ReasoningTokens     int
	Estimated           bool // 업스트림 usage 를 받기 전에 끊겨 요청 본문과 받은 청크로 어림했다(설계 4.2)
	Cost                float64
	Status              string // success · error · cancelled
	HTTPStatus          int
	ErrorCode           string
	LatencyMS           int
	TTFTMS              *int
	SessionID           string       // 요청이 밝힌 대화 id. 없으면 빈 문자열이고 NULL 로 남는다
	Diagnostics         *Diagnostics // 실패·취소한 요청에만 있다
	Body                *RequestBody // 본문 저장을 켰을 때만 있다(request_body 에 같은 배치로 쓴다)
}

// Diagnostics 는 실패·취소한 요청이 어디서 멈췄는지다(request_log.diagnostics). 시각은 ms 이고, 이벤트를 받지 못했으면 nil 이다
type Diagnostics struct {
	FirstEventMS *int64 `json:"first_event_ms,omitempty"` // 요청을 받은 때부터 업스트림의 첫 이벤트까지
	MaxGapMS     *int64 `json:"max_gap_ms,omitempty"`     // 이벤트 사이의 가장 긴 공백(마지막 이벤트 뒤의 침묵 포함)
	TailGapMS    *int64 `json:"tail_gap_ms,omitempty"`    // 마지막 이벤트부터 끝날 때까지의 침묵
	Events       int    `json:"event_count"`
	// UpstreamRequestID 는 업스트림이 준 x-request-id 다
	UpstreamRequestID string `json:"upstream_request_id,omitempty"`
}

// column 은 jsonb 칸에 넣을 값이다. 없으면 NULL
func (d *Diagnostics) column() (*string, error) {
	if d == nil {
		return nil, nil
	}
	data, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	text := string(pgJSON(data)) // 요청 ID 는 업스트림이 정하는 값이다
	return &text, nil
}

// subject 는 이 사용량이 쌓일 대상들이다. 요청이 들어올 때 Gate.Admit 이 한도를 본 Subject 와 같은 값이다
func (e UsageEvent) subject() Subject {
	return Subject{KeyToken: e.KeyToken, TeamID: e.TeamID, UserID: e.UserID, ProjectID: e.ProjectID, OrganizationID: e.OrganizationID,
		EndUserID: e.EndUserID, Tags: e.Tags, Model: e.Model}
}

// UsageOptions 는 배치 설정이다(설계 11.1 고정값)
type UsageOptions struct {
	BatchSize     int
	FlushInterval time.Duration
	QueueCapacity int
}

// UsageRecorder 는 사용량을 채널에 받아 배치로 쓴다. Record 는 막히지 않는다:
// 채널이 가득 차면 경고 로그를 남기고 버린다(설계 2장 큐 초과). 비정상 종료 시 최대 한 배치 주기만큼 잃을 수 있다(허용한 오차)
type UsageRecorder struct {
	db      *core.DB
	logger  *slog.Logger
	opts    UsageOptions
	events  chan UsageEvent
	dropped atomic.Int64
	// closing 은 Close 와 Record 를 가른다. 종료 대기를 넘겨 남은 요청이 닫힌 채널에 보내면 panic 이라 읽기 잠금 안에서만 보낸다
	closing sync.RWMutex
	closed  bool
	done    chan struct{}
	// retryWait 는 DB 가 답하지 못했을 때 처음 다시 쓰기 전까지 기다리는 시간이다. 다시 쓸 때마다 두 배로 늘린다
	retryWait time.Duration
}

// usageWriteRetries 는 DB 가 답하지 못한 배치를 다시 쓰는 횟수다(litellm n_retry_times=3)
const usageWriteRetries = 3

func NewUsageRecorder(db *core.DB, logger *slog.Logger, opts UsageOptions) *UsageRecorder {
	return &UsageRecorder{db: db, logger: logger, opts: opts, events: make(chan UsageEvent, opts.QueueCapacity), done: make(chan struct{}),
		retryWait: time.Second}
}

// Record 는 채널에 넣고 바로 돌아온다. 닫힌 뒤(종료 대기를 넘긴 요청)에는 버리고 센다
func (u *UsageRecorder) Record(e UsageEvent) {
	u.closing.RLock()
	defer u.closing.RUnlock()
	if u.closed {
		n := u.dropped.Add(1)
		u.logger.Warn("종료한 뒤에 들어온 사용량을 버렸다", "request_id", e.RequestID, "dropped_total", n)
		return
	}
	select {
	case u.events <- e:
	default:
		n := u.dropped.Add(1)
		u.logger.Warn("사용량 채널이 가득 차 기록을 버렸다", "request_id", e.RequestID, "dropped_total", n)
	}
}

// Run 은 배치 쓰기 goroutine 이다. Close 로 채널을 닫으면 남은 것을 마지막 배치로 쓰고 끝난다.
// ctx 는 DB 쓰기에만 쓴다. 정상 종료 중에도 마지막 배치를 쓰도록 조립 지점은 Run 이 끝난 뒤에 ctx 를 취소한다
func (u *UsageRecorder) Run(ctx context.Context) {
	defer close(u.done)
	ticker := time.NewTicker(u.opts.FlushInterval)
	defer ticker.Stop()
	batch := make([]UsageEvent, 0, u.opts.BatchSize)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		u.store(ctx, batch)
		batch = batch[:0]
	}
	for {
		select {
		case e, open := <-u.events:
			if !open {
				flush()
				return
			}
			batch = append(batch, e)
			if len(batch) >= u.opts.BatchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

// Queued 는 아직 쓰지 않은 채 채널에 쌓인 건수다(지표용)
func (u *UsageRecorder) Queued() int { return len(u.events) }

// Dropped 는 채널이 가득 차 버린 누적 건수다(지표용)
func (u *UsageRecorder) Dropped() int64 { return u.dropped.Load() }

// Close 는 새 기록을 받지 않고 남은 배치를 다 쓸 때까지 기다린다(설계 3.3 정상 종료 3번)
func (u *UsageRecorder) Close() {
	u.closing.Lock()
	if !u.closed {
		u.closed = true
		close(u.events)
	}
	u.closing.Unlock()
	<-u.done
}

// store 는 배치를 쓴다. DB 가 배치를 거절하면(값 오류·교착) 반으로 나눠 다시 써서 거절된 행만 버린다.
// 한 요청의 값 때문에 같은 배치에 든 다른 요청의 사용액까지 사라지면 예산 검사가 느슨해지기 때문이다.
// 연결 오류 등 DB 가 답하지 못한 실패는 나눠도 같으므로 나누지 않고 잠깐 뒤 다시 쓴다
func (u *UsageRecorder) store(ctx context.Context, batch []UsageEvent) {
	err := u.writeRetrying(ctx, batch)
	var rejected *pgconn.PgError
	switch {
	case err == nil:
	case len(batch) > 1 && errors.As(err, &rejected):
		half := len(batch) / 2
		u.store(ctx, batch[:half])
		u.store(ctx, batch[half:])
	default:
		u.logger.Error("사용량 배치 쓰기 실패", "count", len(batch), "err", err)
	}
}

// writeRetrying 은 DB 가 답하지 못한 실패(연결 끊김·시간 초과)면 retryWait 부터 두 배씩 기다리며 usageWriteRetries 번 다시 쓴다
// (litellm 은 2**i 초). 커밋은 됐는데 응답만 잃었다면 다시 쓴 request_log 가 같은 request_id 로 거절되므로 사용액이 두 번 더해지지 않는다
func (u *UsageRecorder) writeRetrying(ctx context.Context, batch []UsageEvent) error {
	err := u.write(ctx, batch)
	var rejected *pgconn.PgError
	for attempt := 0; attempt < usageWriteRetries && err != nil && !errors.As(err, &rejected); attempt++ {
		select {
		case <-ctx.Done():
			return err
		case <-time.After(u.retryWait << attempt):
		}
		err = u.write(ctx, batch)
	}
	return err
}

// write 는 request_log 를 넣고 키·팀·사용자 spend 를 더한다. 한 트랜잭션이다.
// spend 는 spend = spend + ? 로 더해 여러 인스턴스가 같은 행을 갱신해도 맞는다(설계 7장)
func (u *UsageRecorder) write(ctx context.Context, batch []UsageEvent) error {
	batch = storable(batch)
	return u.db.InTx(ctx, func(ctx context.Context) error {
		tx, ok := u.db.Q(ctx).(pgx.Tx)
		if !ok {
			return fmt.Errorf("트랜잭션 밖에서 불렸다")
		}
		if err := insertLogs(ctx, tx, batch); err != nil {
			return err
		}
		return addSpend(ctx, tx, batch)
	})
}

// insertLogs 는 request_log 와, 본문이 있는 기록의 request_body 를 넣는다
func insertLogs(ctx context.Context, tx pgx.Tx, batch []UsageEvent) error {
	rows := make([][]any, len(batch))
	for i, e := range batch {
		source := "provider"
		if e.Estimated {
			source = "estimate"
		}
		diagnostics, err := e.Diagnostics.column()
		if err != nil {
			return fmt.Errorf("request_log 진단값: %w", err)
		}
		rows[i] = []any{e.RequestID, e.CreatedAt, nullable(e.KeyToken), nullable(e.UserID), nullable(e.TeamID), e.Model, nullable(e.DeploymentID),
			e.PromptTokens, e.CompletionTokens, source, e.Cost, e.Status, e.HTTPStatus, nullable(e.ErrorCode), e.LatencyMS, e.TTFTMS, nullable(e.SessionID),
			e.CacheReadTokens, e.CacheCreationTokens, e.ReasoningTokens, diagnostics}
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"request_log"}, []string{"request_id", "created_at", "key_token", "user_id", "team_id", "model",
		"deployment_id", "prompt_tokens", "completion_tokens", "usage_source", "cost", "status", "http_status", "error_code", "latency_ms", "ttft_ms", "session_id",
		"cache_read_tokens", "cache_creation_tokens", "reasoning_tokens", "diagnostics"},
		pgx.CopyFromRows(rows)); err != nil {
		return fmt.Errorf("request_log: %w", err)
	}
	if bodies := bodyRows(batch); len(bodies) > 0 {
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"request_body"}, []string{"request_id", "messages", "response", "proxy_server_request"},
			pgx.CopyFromRows(bodies)); err != nil {
			return fmt.Errorf("request_body: %w", err)
		}
	}
	return nil
}

// spendOf 는 배치의 사용액을 (범위, 대상)별, (범위, 대상, 모델)별로 더한 것이다
func spendOf(batch []UsageEvent) (spend map[[2]string]float64, modelSpend map[[3]string]float64) {
	spend, modelSpend = map[[2]string]float64{}, map[[3]string]float64{}
	for _, e := range batch {
		if e.Cost <= 0 {
			continue
		}
		// 사용액은 한도를 본 대상과 같은 목록에 쌓는다(범위를 더하면 Subject.targets 한 곳만 고친다)
		for _, t := range e.subject().targets() {
			spend[[2]string{string(t.scope), t.id}] += e.Cost
			modelSpend[[3]string{string(t.scope), t.id, e.Model}] += e.Cost
		}
		// 프로바이더 예산은 요청 단위 한도가 아니라 배포를 고를 때 보므로 사용액에만 쌓는다
		if e.Provider != "" {
			spend[[2]string{string(ScopeProvider), e.Provider}] += e.Cost
		}
	}
	return spend, modelSpend
}

// addSpend 는 배치의 사용액을 한도 행에 더한다.
// 행은 늘 같은 순서(정렬한 키 순)로 갱신한다. 맵 순서대로 하면 두 인스턴스가 같은 행을 반대 순서로 잠가 교착이 나고 배치가 통째로 사라진다
func addSpend(ctx context.Context, tx pgx.Tx, batch []UsageEvent) error {
	spend, modelSpend := spendOf(batch)
	for _, target := range slices.SortedFunc(maps.Keys(spend), func(a, b [2]string) int { return slices.Compare(a[:], b[:]) }) {
		// 고객과 태그는 호출자가 요청에 적는 값이라, 등록한 것만 행을 만든다(아무 값이나 보내 행을 늘리지 못하게)
		if _, err := tx.Exec(ctx, `
			INSERT INTO limit_policy (scope, target_id, spend)
			SELECT $1::text, $2::text, $3::numeric
			WHERE ($1::text <> 'end_user' OR EXISTS (SELECT 1 FROM customer WHERE user_id = $2::text))
			  AND ($1::text <> 'tag' OR EXISTS (SELECT 1 FROM tag WHERE name = $2::text))
			  AND ($1::text <> 'provider' OR EXISTS (SELECT 1 FROM limit_policy WHERE scope = 'provider' AND target_id = $2::text))
			ON CONFLICT (scope, target_id) DO UPDATE SET spend = limit_policy.spend + EXCLUDED.spend, updated_at = now()`,
			target[0], target[1], spend[target]); err != nil {
			return fmt.Errorf("spend: %w", err)
		}
	}
	// 모델별 한도가 이미 있는 (대상, 모델)에만 더한다. 없으면 갱신되는 행이 없다
	for _, target := range slices.SortedFunc(maps.Keys(modelSpend), func(a, b [3]string) int { return slices.Compare(a[:], b[:]) }) {
		if _, err := tx.Exec(ctx, `
			UPDATE limit_model_policy SET spend = spend + $4, updated_at = now() WHERE scope = $1 AND target_id = $2 AND model = $3`,
			target[0], target[1], target[2], modelSpend[target]); err != nil {
			return fmt.Errorf("모델별 spend: %w", err)
		}
	}
	return nil
}

// bodyRows 는 본문이 있는 기록의 request_body 행이다. jsonb 칸은 문자열로 넘겨 COPY 가 JSON 으로 읽게 한다
func bodyRows(batch []UsageEvent) [][]any {
	var rows [][]any
	for _, e := range batch {
		if e.Body == nil {
			continue
		}
		rows = append(rows, []any{e.RequestID, jsonOrEmpty(e.Body.Messages), jsonOrEmpty(e.Body.Response), jsonOrEmpty(e.Body.ProxyServerRequest)})
	}
	return rows
}

// storable 은 요청이 적는 값을 Postgres 가 받는 모양으로 고친 사본이다. text 칸은 NUL·잘못된 UTF-8 을, jsonb 칸은 \u0000 을 거절한다
func storable(batch []UsageEvent) []UsageEvent {
	out := make([]UsageEvent, len(batch))
	for i, e := range batch {
		e.SessionID, e.EndUserID, e.Model = pgText(e.SessionID), pgText(e.EndUserID), pgText(e.Model)
		if e.Tags != nil {
			tags := make([]string, len(e.Tags))
			for j, tag := range e.Tags {
				tags[j] = pgText(tag)
			}
			e.Tags = tags
		}
		if e.Body != nil {
			e.Body = &RequestBody{Messages: pgJSON(e.Body.Messages), Response: pgJSON(e.Body.Response), ProxyServerRequest: pgJSON(e.Body.ProxyServerRequest)}
		}
		out[i] = e
	}
	return out
}

func pgText(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "\uFFFD")
}

// pgJSON 은 JSON 문자열 안의 \u0000 을 바꾼다. \\u0000(역슬래시 글자 뒤 u0000)도 바뀌지만 여전히 올바른 JSON 이고 기록용이라 괜찮다
func pgJSON(raw json.RawMessage) json.RawMessage {
	return bytes.ReplaceAll(raw, []byte(`\u0000`), []byte(`\ufffd`))
}

func jsonOrEmpty(raw []byte) string {
	if len(raw) == 0 {
		return "{}"
	}
	return string(raw)
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
