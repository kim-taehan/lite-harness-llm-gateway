# Go 게이트웨이 설계

> 상태: M1~M4 구현, 2026-11-30부터 운영 중(12장). 코드가 바뀌면 이 문서도 함께 고친다. litellm 조사(`docs/litellm-inventory/`) 결과와 확정된 결정만 근거로 쓴다. 확인하지 못한 것은 "미확인"
> 위치: 이 저장소(`llm-gateway`) 루트 설계 문서. 이전 저장소(litellm 포크)는 `../gateway`, 그쪽 문서·규칙은 `docs/legacy/` 에 참고용으로 둔다
> 이전 설계 `docs/legacy/GATEWAY_DESIGN.old.md`(Spring MVC + 가상 스레드, 클린슬레이트)를 이 문서가 대체한다. 스키마·에러 포맷·키 발급 흐름은 그쪽을 이어 쓴다
> 언어: 2026-11-21 Kotlin(Spring WebFlux)에서 **Go 로 바꿨다**. 이유는 단일 바이너리 배포와 배포 서버(`../deploy-server`, Go)와 같은 언어. Kotlin 진행분은 `archive/kotlin` 브랜치에 있다

---

## 1. 목적과 범위

Python litellm 프록시를 내리고, 폐쇄망용 LLM 게이트웨이를 Go 로 새로 만든다. 별개 서비스·새 저장소·독립 스키마다. 기존 데이터(키·사용량)는 옮기지 않는다.

- 추론 API: OpenAI 표준(`/v1/chat/completions`, `/v1/models`, `/v1/embeddings`)을 그대로 따른다. 클라이언트는 주소와 키만 바꾼다
- 인증·관리: 키·팀·사용자·모델·예산·사용량을 운영자가 직접 다룬다
- 비목표: litellm 의 부가 기능 전반(아래 12장), 유료(premium) 개념, 외부 SaaS 연동
- **원칙: 만드는 기능의 동작은 litellm 과 같게 하는 것이 기본이다.** 이 문서에는 litellm 과 다르게 하는 곳만 이유와 함께 적는다

## 2. 확정된 결정

| 항목 | 결정 |
|---|---|
| 서버 | Go 표준 `net/http`(1.22+ 패턴 라우팅). 웹 프레임워크는 쓰지 않는다 |
| 런타임 | Go(`go.mod` 의 `toolchain go1.26.12` 로 고정). `CGO_ENABLED=0` 단일 실행 파일, 재현 가능한 빌드(`build.sh check`). 배포 서버 `deploy-server` 와 같은 관례 |
| 의존성 | 표준 라이브러리 우선. 하나 더할 때마다 여기에 이유를 적는다. 지금: `github.com/jackc/pgx/v5`(PostgreSQL 드라이버·커넥션 풀. 표준 `database/sql` 만으로는 드라이버가 없다). `github.com/prometheus/client_golang`(`/metrics` 의 Prometheus 텍스트 형식·히스토그램·Go 런타임 지표를 직접 만들지 않으려고. 지표 이름·라벨 규약을 표준 그대로 따른다). `github.com/redis/go-redis/v9`(Redis 카운터의 Lua 스크립트·연결 관리. RESP 프로토콜과 재연결·타임아웃을 직접 구현하면 위험이 커서 검증된 클라이언트를 쓴다. 사용자 결정 2026-11-27). `golang.org/x/crypto`(scrypt 만. litellm 에서 옮긴 사용자의 비밀번호 해시 `scrypt:…` 를 확인하려고. 표준 라이브러리에 scrypt 가 없고 암호 알고리즘을 직접 짜지 않는다. 로그인에 성공하면 pbkdf2 로 다시 저장한다. 2026-11-30). 시험 전용: `github.com/alicebob/miniredis/v2`(Docker·Redis 없이 Lua 스크립트까지 시험하려고. 실행 파일에는 들어가지 않는다) |
| DB 접근 | `pgx`(`pgxpool`). 블로킹 모양으로 쓰지만 Go 런타임이 소켓 I/O 를 논블로킹으로 처리한다. 모든 쿼리에 요청 `ctx` 를 넘겨 클라이언트가 끊으면 쿼리도 취소된다. 쓰기는 배치 goroutine 하나가 맡는다 |
| 사용량 기록 | 요청 후 채널에 넣고 끝낸다. 100건 또는 1초마다 묶어 `request_log` INSERT, `limit_policy.spend` 합산 UPDATE |
| 예산 확인 | DB 값 + 카운터 누적분(메모리 또는 Redis). 배치 주기만큼 늦게 막혀도 허용 |
| 인스턴스 | 수평 확장할 수 있어야 한다. 비정상 종료 시 인스턴스마다 최대 1초치 기록 유실 허용. 정상 종료 시 채널을 비운다 |
| Redis | 옵션. 공유 상태(예산·RPM·TPM·동시성 카운터, 키 차단 전파)는 `CounterStore` 포트 뒤에 둔다. Redis 가 없으면 메모리 구현으로 인스턴스 1개, 있으면 여러 대. 진실 원천은 PostgreSQL |
| 큐 초과 | 버퍼가 있는 채널. 가득 차면(`select` + `default`) 경고 로그와 지표를 남기고 버린다 |
| 데이터 | 독립 스키마. 기동 시 마이그레이션(litellm 의 Prisma migrate 와 같은 역할). 라이브러리 없이 직접 만든다: `embed` 로 넣은 SQL 파일을 번호 순으로, PostgreSQL advisory lock 을 잡고 적용하고 적용 기록 테이블을 남긴다. 여러 대가 동시에 기동해도 한 대만 적용한다. litellm 테이블과 무관. 이전 없음 |
| 프로바이더 | 1차 Ollama 한 종류(OpenAI 호환 패스스루, 교체 지점은 `send` 하나. 3.1 참고) |
| 모듈 경로 | `llm-gateway` (진입점 `cmd/llm-gateway`, 코드는 모두 `internal/`) |
| 폐쇄망 | 런타임 외부 호출 0. 호출 대상은 Ollama 와 Keycloak, PostgreSQL, (켰다면) Redis 뿐 |

## 3. 구조

**모듈러 모놀리스**로 만든다. 배포 단위는 하나이고, 안쪽은 기능 모듈로 나눠 경계를 테스트로 강제한다. 수평 확장은 같은 애플리케이션을 여러 대 띄우는 것이라 모듈 구조와 무관하다(공유 상태는 7장 `CounterStore`).

```
llm-gateway/
├── go.mod                  모듈 하나. 모듈 경계는 internal/ 아래 패키지로 나눈다
├── cmd/llm-gateway/        진입점(main.go) 하나 — app.Run 만 부른다
└── internal/
    ├── app/        조립 지점: 설정 읽기, 모듈 라우트를 모아 auth 권한 검사로 감싸 등록, 기동·정상 종료. 모든 모듈을 가져올 수 있는 유일한 패키지
    ├── inference/  /v1/* 라우트, 채팅 파이프라인, 배포 선택, SSE 중계, 업스트림 호출(send), 모델 배포 저장소(model_deployment)
    ├── auth/       키 검증(+캐시), Keycloak JWT, SSO·로그인, 라우트 권한 검사(Guard), 키·사용자·팀·조직·프로젝트·초대의 발급·조회와 그 저장소(8.1 표)
    ├── limits/     예산·RPM/TPM/동시성 검사, 사용량 기록·조회, CounterStore(인터페이스)·메모리/Redis 구현, 한도·사용량·고객·태그 저장소(8.1 표)
    ├── admin/      대시보드용 litellm 모양 관리 라우트, 빈 응답 핸들러. 자기 테이블은 `audit_log` 하나이고, 나머지는 다른 모듈의 공개 API 를 부른다
    └── core/       라우트 권한 선언(Route·Access·Role), litellm 모양 오류 응답, 헬스, DB·트랜잭션·마이그레이션 실행기, 설정 저장(`setting`), TTL 캐시(`CachedValue`). 메트릭은 `app/metrics.go` 에 있다
```

모듈 규칙:
- **기능별로 나눈다.** 라우트·로직·저장소를 그 기능 모듈 안에 둔다. 계층(controller/service/repository)으로 나누지 않는다
- **공개 API 와 내부를 나눈다.** 대문자로 시작하는(export 된) 이름만 다른 모듈이 쓴다. 모듈 안에서만 쓰는 하위 패키지가 필요하면 `internal/<모듈>/internal/…` 에 두어 컴파일러가 바깥 참조를 막게 한다
- **테이블은 한 모듈만 소유한다.** 다른 모듈의 테이블을 직접 읽거나 쓰지 않고 소유 모듈의 공개 API 를 부른다
  - `auth` 는 신원(키 해시·사용자·팀·허용 모델·차단·만료)만, `limits` 는 한도·spend·리셋 시각(`limit_policy`)과 사용량(`request_log`)을 가진다. 배치와 리셋 job 은 `limits` 자기 테이블만 갱신한다
  - `request_log` 에는 기록 시점에 `key_id`·`user_id`·`team_id` 를 함께 남긴다. 사용량 집계는 `limits` 가 자기 테이블만으로 하고, 이름 같은 표시 정보는 `admin` 이 `auth` 에서 받아 붙인다
  - 대시보드 응답처럼 여러 모듈 값을 합친 모양은 `admin` 이 조립한다
- **라우트 권한은 라우트와 함께 선언한다.** 모듈은 라우트를 `core.Route{Method, Path, Access, Handler}` 목록으로만 내놓고, `app` 이 하나씩 `auth.Guard` 로 감싸 등록한다. 그래서 권한 선언이 없는 라우트는 만들 수 없다
  - 선언 타입(`Route`, `Access`, `Role`)은 `core` 에 둔다. `core` 의 헬스 라우트도 선언해야 하는데 `core` 는 `auth` 를 볼 수 없기 때문이다. 검사(`Guard`)는 `auth` 에 있다
  - 등록되지 않은 경로는 litellm(FastAPI) 기본과 같은 `404 {"detail":"Not Found"}` 다
- **의존은 한 방향, 순환 금지.** `app → admin → inference → auth·limits → core`. `auth` 와 `limits` 는 서로 가져오지 않는다. `cmd` 는 `app` 만 가져온다
- **인터페이스는 바깥과 닿는 곳에만 둔다.** Redis(`CounterStore`), Keycloak, 시계. 인터페이스는 쓰는 쪽 패키지에 둔다(Go 관례). 모듈 안을 헥사고날 계층으로 다시 나누지 않는다
- **모듈 간 호출은 직접 호출이 기본이다.** 결과가 필요 없는 알림만 이벤트로 보낸다
- **경계는 컴파일러와 테스트로 지킨다.** 순환 import 와 `internal/` 밖 참조는 Go 컴파일러가 막는다. 모듈 사이 의존 방향과 설계에 없는 모듈은 `internal/app/architecture_test.go` 가 import 를 읽어 막는다(`go test` 에 포함). 편집 시점에는 하네스 훅이 같은 규칙으로 먼저 막는다

핸들러는 표준 `http.HandlerFunc` 이고, 라우팅은 `http.ServeMux` 의 `"METHOD /path"` 패턴이다.

### 3.1 모듈 공개 API (초안)

이름과 모양은 뼈대를 만들며 다듬는다. 정해 두는 것은 **무엇을 공개하고 실패를 어떻게 돌려주는지**다. 예상되는 실패(모델 없음, 키 없음)는 이름 붙은 오류 값(`var ErrKeyNotFound = errors.New(…)`)이나 오류 타입으로 돌려주고 `errors.Is`·`errors.As` 로 가른다. 한도 거절(예산 초과·속도 제한)은 호출자가 가를 일이 없어 litellm 모양의 `core.ProxyError` 로 바로 돌려준다. `panic` 은 프로그래머 실수에만 쓴다.

```go
// auth
func (a *Authenticator) Authenticate(ctx context.Context, header http.Header) (Principal, error) // Bearer·x-api-key·JWT
var ErrKeyMissing, ErrKeyInvalid, ErrKeyExpired, ErrKeyBlocked error
type Principal struct {                         // 요청 하나 동안 다른 모듈에 넘기는 신원
    KeyID, UserID, TeamID string
    Role         core.Role
    AllowedModels ModelAccess
}
func (a *Authenticator) Guard(route core.Route) http.Handler   // 라우트 권한 검사. app 이 모든 라우트를 이것으로 감싼다
// 키·사용자·팀 발급·수정·차단·조회. admin 모듈만 부른다

// limits
func (g *Gate) Admit(ctx context.Context, s Subject) (*Permit, error)  // 예산·RPM·TPM·동시성을 한 번에 검사하고 슬롯을 잡는다. 한도는 쿼리 한 번으로 읽는다
// 막으면 litellm 모양의 core.ProxyError 를 그대로 돌려준다(예산 초과 422, 속도 제한 429 + retry-after). 호출자가 가를 별도 오류 타입은 없다
func (p *Permit) Release()                      // 응답이 끝나거나 취소되면 defer 로 반납
func (r *UsageRecorder) Record(u UsageEvent)    // 채널에 넣고 바로 돌아온다(막히지 않는다)
// 기간·키·팀·사용자별 집계, limit_policy 설정·spend 리셋. admin 이 부른다

// inference
// 업스트림은 OpenAI 호환 패스스루다(chat·responses·embeddings 가 같은 중계 경로). 업스트림을 부르는 지점은
// (h *Handlers) send(ctx, deployment, path, payload) 하나이고, 추론 중계와 헬스 체크가 같이 쓴다.
// 주소 조립·헤더·(뒤에 붙일) 업스트림 인증·재시도는 이 함수만 고친다.
// LlmProvider 인터페이스는 만들지 않는다. 패스스루 구조에서 SSE 를 이벤트 채널로 다시 직렬화하게 되어 과하다.
// wire 형식이 다른 두 번째 프로바이더(OpenAI 호환이 아닌 것)가 생길 때 send 앞에 그 변환을 두는 인터페이스를 만든다
//
// 재시도·폴백은 relay 가 응답을 쓰기 전에 dispatch(failover.go)가 send 를 여러 번 부르는 것으로 한다(docs/failover.md)
// 모델 그룹·배포 조회. admin 과 /v1/models 가 쓴다

// core
type Route struct { Method, Path string; Access Access; Handler http.HandlerFunc }
type ProxyError struct { Status int; Message, Type string; Param any }   // 4.3 오류 모델. 본문을 만드는 곳은 core 한 곳
```

### 3.2 캐시와 인스턴스 사이 반영

인스턴스 사이 알림(pub/sub, 이벤트 버스)은 두지 않는다. 캐시는 TTL 로만 맞춘다. 알림 없이도 TTL 안에 반영되고, 인스턴스가 하나인 작은 사이트에는 알림이 필요 없기 때문이다. 늦은 반영이 문제가 되면 그때 Redis pub/sub 을 더한다.

| 캐시 | 모듈 | TTL | 같은 인스턴스의 변경 |
|---|---|---|---|
| 키(`KeyCache`) | auth | 60초(litellm 기본과 같다) | 키·사용자·팀을 바꾸면 그 자리에서 지운다 |
| IP 허용 목록·본문 저장 스위치·라우터 설정(`core.CachedValue`) | auth·limits·inference | 30초 | 관리 API 가 지운다 |
| 가드레일 | inference | 5초 | 관리 API 가 지운다 |
| 배포 목록 | inference | 캐시 없음(요청마다 읽는다) | — |

- 다른 인스턴스에서 바꾼 값은 TTL 이 지나야 보인다. 그래서 키를 막거나 지워도 다른 인스턴스에서는 최대 60초 동안 통과할 수 있다

### 3.3 실행 구조 (goroutine 과 백그라운드 작업)

- 요청 처리는 `net/http` 가 요청마다 만든 goroutine 에서 하고, `r.Context()` 를 끝까지 넘긴다. 요청 안에서 goroutine 을 띄우면 같은 ctx 를 넘기고 끝나기를 기다린다(요청보다 오래 사는 goroutine 금지)
- 백그라운드 작업은 `app` 이 만든 루트 ctx 아래에서 띄우고 `sync.WaitGroup` 으로 모은다. 작업 하나가 실패해도(오류 로그) 다른 작업은 계속된다. 종료 때 루트 ctx 를 취소하고 모두 끝나길 기다린다

| 작업 | 모듈 | 주기 | 여러 대일 때 |
|---|---|---|---|
| UsageWriter | limits | 100건 또는 1초 | 인스턴스마다 돈다(각자 자기 채널) |
| 예산 리셋 | limits | 1분 | `FOR UPDATE SKIP LOCKED` 로 같은 행을 한 대만 잡는다(별도 락 불필요) |
| `request_log` 보관 기간 삭제 | limits | 기동 때와 하루마다(90일 고정) | 같은 조건의 `DELETE` 라 여러 대가 돌아도 결과가 같다(락 불필요). 보관 기간 환경 변수는 필요해질 때 더한다 |
| `audit_log` 보관 기간 삭제 | admin | 하루마다(`GATEWAY_AUDIT_RETENTION_DAYS`) | 같다 |

배포 헬스체크 작업은 없다. 쿨다운은 요청 경로에서 실패를 세어 정한다(인스턴스별, litellm 과 같다).

정상 종료 순서:
1. 새 요청을 받지 않는다(readiness 를 내린다)
2. 진행 중인 스트림이 끝나길 기다린다. 최대 대기 시간은 `GATEWAY_DRAIN_TIMEOUT_SECONDS`(기본 60초)이고, 넘으면 취소한다(취소된 요청도 부분 사용량을 기록한다)
3. 사용량 채널을 닫고 남은 것을 마지막 배치로 쓴다
4. 백그라운드 작업의 ctx 를 취소하고 끝나길 기다린 뒤 DB·Redis 연결을 닫는다

k8s 의 `terminationGracePeriodSeconds` 는 2번 대기 시간보다 길게 잡는다.

## 4. 추론 경로

| 단계 | 처리 | 실패 |
|---|---|---|
| 1 | `Authorization: Bearer` 또는 `x-api-key` → SHA-256 → 60초 캐시 → `api_key` 조회(미스일 때만 DB). 만료·삭제·차단 확인 | 401 |
| 2 | 모델 접근 검사(키·팀의 허용 모델) | 403 |
| 3 | 예산 확인: DB spend + `CounterStore` 누적분 < max_budget(키·팀) | 429 `budget_exceeded` |
| 4 | 속도 제한: RPM·TPM(고정 윈도우, `CounterStore`), 배포별 동시성 제한(`CounterStore`) | 429 `rate_limit_exceeded` |
| 5 | 배포 선택: model group 에서 가중 랜덤, `order` 우선순위, 쿨다운 중인 배포 제외 | 404 `model_not_found` |
| 6 | 업스트림 전달(5장). 첫 청크 전 실패는 재시도(기본 2회, 다른 배포 우선)·쿨다운·모델 폴백(`docs/failover.md`), 이후는 재시도 없음 | 업스트림 오류 / 503 / 429(모두 쿨다운) |
| 7 | 응답 후 사용량을 채널에 넣는다 | 큐 초과 시 경고 후 버림 |

타임아웃은 connect 5초 / 응답 헤더까지 300초(로컬 모델 생성은 느리다), 스트림 도중 침묵 600초(4.2). 오류 모양은 4.3.

### 4.1 모듈 사이 흐름

```mermaid
sequenceDiagram
    participant C as 클라이언트
    participant I as inference
    participant A as auth
    participant L as limits
    participant O as Ollama
    C->>I: POST /v1/chat/completions
    I->>A: authenticate(credential)
    A-->>I: Authenticated(principal) 또는 Rejected
    I->>I: 모델 접근 검사, 배포 선택
    I->>L: admit(principal, deployment)
    L-->>I: Admitted(permit) 또는 Rejected
    I->>O: chat(request) — SSE
    O-->>I: Chunk … Usage
    I-->>C: SSE 중계 … data: [DONE]
    I->>L: record(usage)  (채널에 넣고 끝)
    I->>L: permit.Release()  (defer)
```

순서가 litellm 과 다른 점: 배포 선택(5단계)을 동시성 확인 앞에 둔다. 동시성 한도가 배포 단위라 어느 배포인지 알아야 슬롯을 잡을 수 있기 때문이다. 표의 단계 번호는 실패 응답 기준이다.

### 4.1.1 Anthropic Messages (`/v1/messages`, 2026-12-28)

Claude Code 같은 Anthropic 클라이언트용이다. 인증(`x-api-key` 도 받는다)·모델 권한·한도·사용량 기록·가드레일·폴백은 위 표와 같은 경로를 탄다.
- **litellm 과 다른 점(사용자 결정 2026-12-28)**: litellm 은 Ollama·vLLM 앞에서 Anthropic 요청을 Chat Completions 로 바꿔 보내고 응답을 되돌려 바꾼다(`anthropic/pass_through/adapters`, 약 4,200줄). 우리 업스트림(vLLM)은 `/v1/messages` 를 직접 받으므로 본문을 바꾸지 않고 업스트림의 `/v1/messages` 로 중계한다. 생각·도구 블록이 모델이 낸 그대로 나가고 변환에서 빠지는 칸이 없다. 대신 `/v1/messages` 를 받지 못하는 업스트림(옛 Ollama 등)에 둔 모델은 이 경로로 쓸 수 없다
- 오류는 litellm 처럼 Anthropic 모양 `{"type":"error","error":{"type","message"}}` 이다. 상태로 type 을 정하고(400 `invalid_request_error`, 429 `rate_limit_error` …), 업스트림이 이미 그 모양으로 답했으면 그대로 넘긴다. 인증 실패는 핸들러 앞에서 끝나므로 litellm 처럼 OpenAI 모양 그대로다
- 사용량: 스트림은 입력 토큰을 `message_start` 에서, 출력 토큰을 `message_delta` 에서 읽어 합친다. Anthropic 의 `input_tokens` 는 캐시에서 읽은 것(`cache_read_input_tokens`)과 쓴 것(`cache_creation_input_tokens`)을 뺀 수라(vLLM 도 같다) 둘을 더해 `prompt_tokens` 로 남긴다. Chat·Responses 는 캐시가 이미 들어 있다
- 스트림 도중 가드레일(응답 글 가리기)은 Chat Completions 만 한다. Messages 스트림은 Responses 처럼 요청 검사만 하고, 스트림이 아닌 응답은 응답 검사도 한다
- `/v1/messages/count_tokens`: litellm 처럼 한도를 보지 않고 사용량도 남기지 않는다. litellm 은 토크나이저로 직접 세지만 우리는 업스트림의 `/v1/messages/count_tokens` 에 물어 그 모델의 토크나이저로 센다. 키가 그 모델을 쓸 수 있는지는 본다

### 4.2 스트림 취소와 정리

- 클라이언트가 끊으면 `r.Context()` 가 취소되고, 같은 ctx 로 만든 업스트림 요청(`http.NewRequestWithContext`)이 끊긴다. 업스트림 연결이 닫혀 Ollama 도 생성을 멈춘다
- 정리는 `defer` 로 한다. 동시성 슬롯 반납과 부분 사용량 기록은 요청 ctx 가 이미 취소된 뒤에도 해야 하므로 `context.WithoutCancel(ctx)` 로 만든 ctx 로 한다(사용량 기록은 채널에 넣기만 하므로 ctx 가 필요 없다)
- 부분 사용량: 업스트림 usage 를 받기 전에 스트림이 끝났으면(클라이언트 취소 499, 업스트림 끊김 502·504) 추정하고 `usage_source=estimate` 로 남긴다. 출력은 내용이 있는 청크 수, 입력은 요청 본문의 글자 수(영문 4자·한글 1.5자에 1토큰, 그림·소리는 하나에 1,000토큰)다. 토크나이저는 두지 않는다. 한도와 비용에서 통째로 빠지지 않게 하는 어림값이다. 첫 이벤트를 받기 전에 끝난 요청은 추정하지 않는다
- 첫 토큰 시각(`ttft_ms`)은 글·추론·도구 호출이 처음 온 때다. 내용 없이 먼저 오는 role 청크는 세지 않는다
- 첫 청크 전 실패만 재시도·폴백한다(litellm 과 같은 규칙, 기본 2회, `docs/failover.md`). 첫 청크를 클라이언트에 보낸 뒤에는 재시도하지 않는다(응답이 섞인다)
- 스트림 중간에 업스트림이 끊기면 오류 이벤트를 보내고 닫는다(`inference/streamend.go`). `request_log` 상태는 error 다. 종료 표시(`[DONE]`·`finish_reason`, Responses·Messages 의 종료 이벤트) 없이 연결만 정상으로 닫힌 것도 끊긴 것으로 본다. 모양은 litellm 과 같다: Chat 은 `data: {"error":…}`, Responses 는 `response.failed` 이벤트이고 둘 다 `[DONE]` 이 따른다. Messages 는 Anthropic `event: error` 다
- 업스트림이 스트림 도중 600초 동안 아무것도 보내지 않으면 끊고 504(`upstream_stream_timeout`)로 끝낸다. 클라이언트가 느려서 못 읽는 시간은 세지 않는다. 멈춘 업스트림이 연결과 동시성 슬롯을 계속 붙잡지 않게 하려는 것이다
- 실패·취소한 요청은 어디서 멈췄는지를 `request_log.diagnostics` 에 남긴다: 첫 이벤트까지의 시간, 이벤트 사이의 가장 긴 공백, 마지막 이벤트 뒤의 침묵, 이벤트 수, 업스트림의 `x-request-id`. 성공한 요청은 NULL 이다. 요청·응답의 글은 담지 않는다. 업스트림이 이벤트를 늦게 준 것과 게이트웨이가 느린 클라이언트를 기다린 것은 구분하지 못한다(`inference/diagnostics.go`)
- 업스트림이 스트림 안에서 알린 오류(`{"error":…}`, `response.failed`)는 그대로 넘기고 error 로 기록한다
- **litellm 과 다른 점**: 모델이 스스로 끝냈는데(`stop`·`end_turn`·`response.completed`) 글·추론·도구 호출이 하나도 없는 스트림은 502(`upstream_empty_response`) 오류 이벤트로 끝낸다. 빈 200 을 받은 에이전트가 빈 턴을 저장하고 되풀이하기 때문이다. 길이 제한·필터로 끝났거나 요청에 `stop`·`stop_sequences` 가 있으면 빈 답이 정상일 수 있어 그대로 둔다

### 4.3 오류 모델

OpenAI 오류 형식을 쓴다(litellm 과 같다). 모듈은 이름 붙은 오류를 돌려주고, 본문을 만드는 곳은 core 한 곳(`internal/core/errors.go`)이다.

```json
{ "error": { "message": "...", "type": "...", "param": null, "code": "..." } }
```

| 실패 | HTTP | type | code |
|---|---|---|---|
| 키 없음·형식 오류·없는 키, 관리 라우트 역할 거부 | 401 | `auth_error` | `"401"` (message 는 `Authentication Error, …`, param 은 문자열 `"None"`) |
| 만료·차단된 키 | 401 | `auth_error` | `"401"` |
| 허용되지 않은 모델·경로 | 403 | `permission_error` | `model_not_allowed` / `forbidden` |
| 없는 모델 | 404 | `invalid_request_error` | `model_not_found` |
| 요청 형식 오류·컨텍스트 초과 | 400 | `invalid_request_error` | `bad_request` / `context_length_exceeded` |
| 예산 초과 | 422 | `budget_exceeded` | `"422"` (litellm 과 같다) |
| RPM·TPM·동시성 초과 | 429 | `rate_limit_error` | `rate_limit_exceeded` (+`Retry-After`) |
| 업스트림 5xx | 502 | `server_error` | `upstream_error` |
| 업스트림 연결 실패 | 503 | `server_error` | `upstream_unavailable` |
| 배포가 모두 쿨다운 | 429 | `all_deployments_in_cooldown` | `no_deployments_available` (+`retry-after`, litellm 문구) |
| 업스트림 타임아웃 | 504 | `server_error` | `upstream_timeout` |

성공 응답에는 한도가 있는 대상마다 litellm v3 리미터와 같은 `x-ratelimit-{api_key\|team\|user}-{limit\|remaining}-{requests\|tokens\|max_parallel_requests}` 헤더를 싣는다(스트림 포함, 헤더는 본문보다 먼저 나간다). 값은 검사 시점의 스냅샷이고 응답 뒤 토큰 정산은 반영하지 않는다. 한도가 없는 키의 응답에는 싣지 않는다.
성공 응답에는 litellm `get_custom_headers` 가운데 값을 아는 것도 싣는다: `x-litellm-model-id`·`model-name`(`프로바이더/업스트림 모델`)·`model-api-base`(쿼리 뺌)·`version`·`response-duration-ms`·`key-spend`, 정했을 때만 `key-tpm-limit`·`key-rpm-limit`·`key-max-budget`, 스트림이 아닐 때만 `response-cost`(litellm 도 스트림 시작 때는 비용을 모른다). 숫자는 Python `str(float)` 모양이다. 비용 세부 항목(할인·마진·캐시)은 그 기능이 없어 싣지 않는다.

업스트림의 400·413·422 는 본문을 그대로 돌려주고, `request_log.error_code` 에만 이유를 가려 남긴다: `context_length_exceeded`, `content_filter`, `invalid_history`(역할 순서·도구 호출 짝), `request_too_large`, 모르면 `upstream_error`. 문구로 가르므로 업스트림이 문구를 바꾸면 `upstream_error` 로 떨어진다. 스트림 도중의 끊김은 `upstream_stream_interrupted` 다. 로그 상세(`metadata.failure_reason`·`stream_diagnostics`, litellm 에 없는 칸)에 보인다

code 문자열은 litellm 이 실제로 내는 값과 맞춘다(계약 테스트로 확인, 다르면 litellm 쪽을 따른다).
- 인증 행은 litellm 소스로 확인했다(`auth/auth_exception_handler.py` `_as_proxy_exception`, `_types.py` `ProxyException.to_dict`). litellm 의 `code` 는 OpenAI 코드가 아니라 HTTP 상태 문자열이다. 나머지 행은 해당 기능을 만들 때 같은 방법으로 확인해 고친다
- 관리 라우트에서 역할이 모자라면 litellm 은 403 이 아니라 401 을 준다(`auth/route_checks.py`). 대시보드가 이 상태로 동작하므로 따른다
- 등록되지 않은 경로는 `404 {"detail":"Not Found"}`(FastAPI 기본)

### 4.4 스트리밍 프레임
- 업스트림 SSE 를 줄 단위로 읽어 바로 클라이언트에 쓰고 `http.Flusher` 로 내보낸다. 모아서 보내지 않는다. 클라이언트가 느리면 쓰기가 막히고 그만큼 업스트림 읽기도 늦어진다(자연스러운 백프레셔)
- **클라이언트가 끊으면 업스트림 요청을 즉시 취소한다**(ctx 취소 전파). 그 시점까지의 부분 사용량을 기록한다. 부분 토큰은 추정치(`usage_source=estimate`)
- 업스트림에는 `stream_options.include_usage=true` 를 넣는다. 클라이언트가 켜지 않았으면 usage 청크만 걸러낸다. 우리가 넣은 이 칸을 업스트림이 거절하면 빼고 한 번 더 보낸다
- keepalive: litellm 처럼 기본은 끈다. 간격(`sse_keepalive_ping_interval_seconds`)을 정하면 스트림 요청이 업스트림 첫 응답을 그 간격 안에 못 받을 때 200 SSE 응답을 먼저 열고 간격마다 `: ping` 주석을 보낸다(앞단 프록시 idle 타임아웃 대비). 그 뒤의 실패·스트림이 아닌 본문은 `data: <본문>` 과 `data: [DONE]` 으로 보내고, `x-litellm-attempted-*` 헤더는 실리지 않는다(litellm 과 같다). 부른 모델의 배포가 모두 같은 `litellm_params.keepalive_seconds` 를 가지면 그 값이 먼저다(0 은 끔). 스트림 도중 청크 사이가 비어도 이벤트 사이에 `: ping` 을 끼운다. 이때는 응답한 배포의 `keepalive_seconds`, 없으면 전역 값을 1~300초로 잘라 쓴다(litellm `_resolve_keepalive_seconds`). **litellm 과 다른 점**: 전역 간격은 litellm 에선 `litellm_settings` 칸이지만 우리는 일반 설정 화면에서 같이 고치는 `router_settings` 에 둔다(`/config/update` 의 `router_settings` 로 쓴다). 클라이언트 헤더로 켜는 것은 litellm 도 기본으로 막아 두어 만들지 않는다
- 마지막 `data: [DONE]`, 스트림 중간 오류의 error 이벤트 전달
- 끊긴 요청은 litellm 처럼 그 시점까지 부분 과금하고 499 로 기록한다(조사 A). litellm 도 마지막에 `data: [DONE]` 을 보낸다

## 5. Ollama 어댑터

`/v1/chat/completions` 로 거의 그대로 전달한다(네이티브 `/api/chat` 은 쓰지 않는다). 바꾸는 것은 넷뿐이다.

1. `model` 별칭 → 실제 모델 태그. 응답의 `model` 은 요청한 이름으로 되돌린다
2. `stream_options.include_usage` 주입과 클라이언트용 usage 청크 제거(위 스트리밍)
3. 지원하지 않는 필드는 하나의 정책으로 통일한다. **추천: 조용히 삭제하지 않고 무시 목록을 설정으로 두며, 기본은 삭제 + 로그**. litellm 은 필드에 따라 400/조용한 삭제가 섞여 있어 혼란스럽다
4. 클라이언트의 `Authorization` 은 업스트림에 전달하지 않는다

litellm 의 `frequency_penalty → repeat_penalty` 이름 바꾸기는 의미가 달라 따라 하지 않는다.
확인함(2026-11-21, Ollama 0.40.13 · lfm3:1.7b): Ollama `/v1` 은 `stream_options.include_usage` 를 받아 마지막에 usage 청크(`choices: []`)를 준다. 그래서 스트림 사용량은 업스트림 값(`usage_source=provider`)으로 남는다. 미확인: `tool_choice`, `reasoning_effort`, `json_schema`, `n`, `logprobs` 처리. 이전 저장소 `../gateway/docker-dev/` 의 실물 Ollama 로 확인해 결과를 4장 계약 테스트에 넣는다.
`num_ctx`(컨텍스트 길이)는 `/v1` 로 못 바꾼다(외부 지식, 미확인). 필요해지면 Modelfile 로 배포하거나 네이티브 경로를 후순위로 추가한다.

## 6. 인증과 권한

- **가상 키**: `sk-` 형식, SHA-256 해시만 저장, 원문은 발급 응답에서 1회만 반환
- **마스터 키**: 환경 변수·시크릿으로만 주입. 없으면 **기동을 거부한다**(litellm 은 override 로 풀 수 있다)
- **Keycloak JWT**(구현함 2026-11-28, `docs/security/jwt-auth.md`): API 를 JWT 로 직접 호출할 수 있게 한다. 서명은 Keycloak JWKS(내부 주소)로 검증하고 캐시한다. litellm 에서 유료로 막힌 핵심 기능이다. 결정(2026-11-28): 처음 온 사용자는 SSO 와 같은 규칙으로 자동 생성, 한도는 사용자·팀·조직·프로젝트 그대로(키 단위 없음), 취소는 짧은 토큰 수명 + 팀 차단 즉시 반영(Keycloak 에 매번 묻지 않음), 그룹 매핑은 환경 변수 표(SSO 로그인도 같은 표로 로그인 때 팀원 기록·관리자 역할을 맞춘다: 표에 나오는 팀만 그룹이 기준, 그룹이 올린 관리자만 그룹이 내림, 그룹 클레임이 없는 응답은 아무것도 바꾸지 않음)
- **SSO(OIDC, PKCE)**: Keycloak 전용. 그룹 → 팀·역할 매핑. 신규 사용자 기본값. **사용자 수 제한 없음**
- **아이디·비밀번호 로그인(사용자 결정 2026-11-21)**: SSO 와 함께, **모든 사용자**가 게이트웨이 계정(app_user)의 아이디·비밀번호로도 로그인한다(이전의 "비상 관리자 하나만"을 넓힘)
  - 데스크탑: CLI SSO 흐름의 브라우저 단계(`/sso/key/generate`)에서 로그인 페이지를 보이고 "회사 계정(SSO)"·"아이디·비밀번호" 중 고른다. 어느 쪽이든 같은 방식으로 키를 발급해 `/sso/cli/poll` 로 넘긴다. 데스크탑 코드는 바꾸지 않는다
  - 대시보드: litellm 의 아이디·비밀번호 로그인(`/login`)을 그대로 받는다
  - 비밀번호는 litellm 처럼 초대 링크(`/invitation/new` → 온보딩)에서 사용자가 정하거나, 관리자가 `/user/update` 로 정한다
  - 저장: 표준 라이브러리 PBKDF2-SHA256(소금·반복 횟수 포함 문자열). 로그인 시도 제한. 외부 유출 비밀번호 검사(pwnedpasswords)는 하지 않는다(폐쇄망)
  - 로그인 페이지 흐름의 세부(SSO 를 켰을 때 litellm 의 `/sso/key/generate` 동작과의 관계)는 `docs/litellm-inventory/K_sso_cli_contract.md` 를 보고 정한다
  - **어떤 로그인 방식을 둘지는 운영 설정으로 고른다(사용자 결정 2026-11-27. 2026-11-21 의 "빌드 시점에 고정"을 바꿨다).** 환경 변수 `GATEWAY_LOGIN_METHODS` 가 `password`(litellm 자체 로그인: 아이디·비밀번호), `sso`(Keycloak), `sso,password`(둘 다) 중 하나다. 비어 있으면 비밀번호는 늘 켜고 SSO 는 `GATEWAY_SSO_ISSUER` 가 있을 때만 켠다(이전 기본 빌드와 같은 결과). 프로세스를 띄울 때 정해지고 관리 API 로는 바꿀 수 없다. 고르지 않은 방식은 라우트를 등록하지 않는다(404, 로그인 페이지에도 없음). 값이 틀리거나 `sso` 를 골랐는데 Keycloak 설정(`GATEWAY_SSO_ISSUER`·`GATEWAY_SSO_CLIENT_ID`)이 없으면 기동하지 않고, 기동 로그에 로그인 방식을 남긴다. 빌드는 하나라 고객사마다 따로 빌드하지 않는다. 대신 환경 변수 실수로 비밀번호 로그인이 켜질 수 있으므로 SSO 만 쓰는 곳은 `sso` 를 명시한다. Keycloak 주소·client id 같은 연결 정보는 고객사 환경마다 달라 환경 변수로 받는다
- **전역 IP 허용 목록(사용자 결정 2026-11-27)**: 대시보드(`/get/allowed_ips`·`/add/allowed_ip`·`/delete/allowed_ip`)에서 DB(`setting` 의 `general_settings.allowed_ips`)로 관리한다. litellm 은 설정 파일 항목이고 유료 기능이다. 목록이 비어 있으면 모두 허용하고, 있으면 목록 밖 IP 의 요청을 403(`Access forbidden: IP address … not allowed.`)으로 막는다
  - **litellm 과 다르게 한 점**: IP 뿐 아니라 **CIDR** 도 받고(`10.1.0.5/16` 은 `10.1.0.0/16` 으로 저장해 같은 대역이 두 번 들어가지 않게 한다), 잘못된 IP 는 400 으로 거절하고, 관리 API 는 **관리자만** 부른다(목록에 내부 대역이 들어 있다). 변경은 감사 로그에 남긴다(`LiteLLM_Config`/`general_settings`)
  - **적용 범위**: 로그인·SSO 콜백 같은 공개 라우트와 `/metrics` 도 막는다(Prometheus 수집기 IP 는 목록에 넣는다). `/health/liveness`·`/health/liveliness`·`/health/readiness` 만 항상 연다(앞단 프로브)
  - **클라이언트 IP**: 연결 주소를 쓰고, 연결한 상대가 `GATEWAY_TRUSTED_PROXIES` 에 있을 때만 `X-Forwarded-For` 의 오른쪽부터 신뢰 대역을 건너뛴 첫 주소를 쓴다(로그인 시도 제한과 같은 규칙)
  - **잠금 방지**: 같은 서버에서 앞단 헤더(`X-Forwarded-For`·`X-Real-IP`·`Forwarded`) 없이 직접 연결한 로컬(127.0.0.0/8, ::1) 요청은 목록과 무관하게 허용한다. 앞단 헤더가 하나라도 있으면 직접 호출이 아니다(같은 서버의 nginx 를 거친 요청은 연결 주소가 늘 로컬이라, 이 예외를 적용하면 모든 클라이언트가 우회한다). 그래도 잠겼으면 `GATEWAY_ALLOWED_IPS_DISABLE=true` 로 다시 띄워 목록을 무시하고(기동 로그에 경고) 고친 뒤 지운다
  - **캐시와 실패**: 목록은 30초 캐시한다(이 인스턴스가 바꾼 것은 바로, 다른 인스턴스가 바꾼 것은 30초 안에 반영). 목록을 읽지 못하면 마지막으로 읽은 목록을 계속 쓰고, **한 번도 읽지 못했으면 요청을 503 으로 거절한다**(읽지 못해서 허용 목록이 풀리면 안 된다). 두 관리자가 동시에 고쳐도 한쪽이 사라지지 않게 행을 잠가 읽고-고치고-쓴다
- **역할**: litellm 역할 문자열을 그대로 쓴다(대시보드가 이 값으로 메뉴를 나눈다). `proxy_admin`, `proxy_admin_viewer`, `internal_user`, `internal_user_viewer`, `team`. `org_admin` 은 만들지 않는다(2026-11-28 결정: 조직은 전체 관리자만 관리한다). 고객(end user)은 역할이 아니라 요청의 `user` 값으로 식별하는 한도 대상이다. 계층은 조직(선택) → 팀 → 프로젝트(선택, 팀 필수) → 키이고, 팀·프로젝트 없는 키도 그대로 만들 수 있다
- **라우트 권한은 허용 목록**(역할별로 허용 경로를 적는다). litellm 의 viewer 쓰기 차단은 차단 목록이라 새 API 를 빠뜨리면 뚫린다
- 세션 쿠키는 litellm 과 같이 `token` 쿠키로 둔다. 대시보드가 `document.cookie` 로 읽으므로 HttpOnly 로 할 수 없다(조사 B). SameSite=Lax
- 미확인: oauth2-proxy 헤더 인증의 유료 여부(쓰지 않으므로 영향 없음)

## 7. 예산·제한

조사에서 나온 사실이 설계를 바꾼다: **litellm 은 단가표에 없는 모델(Ollama 포함)의 비용을 0 으로 계산하고, 비용 0 인 모델은 예산 검사를 건너뛴다.** 폐쇄망에서는 $ 예산이 사실상 걸리지 않는다.

- 한도 단위는 **토큰**(TPM·일일 토큰·기간 토큰)을 기본으로 둔다
- $ 예산은 **배포(model_deployment)에 단가를 직접 넣은 모델에만** 적용한다. 단가가 없으면 비용 0 이고 토큰 한도만 걸린다. 가격표 자동 다운로드는 하지 않는다(번들 JSON 도 두지 않고 운영자 입력만). 캐시에서 읽은 입력은 `cache_read_input_token_cost` 로 계산하고, 비어 있으면 litellm 처럼 입력 단가를 쓴다. 입력·출력 단가가 비어 있는 모델은 모델 화면에 "단가 미설정" 경고가 보인다. 0 을 넣으면 무료로 정한 것이라 경고하지 않는다
- 예산 확인은 `CounterStore` 의 카운터를 본다. 응답 직후 카운터를 올리고 DB 는 배치로 반영한다(litellm 도 같은 구조다). 카운터 채우기는 아래 규칙을 따른다
- RPM·TPM 은 고정 윈도우. 카운터는 `CounterStore` 에 둔다
- `CounterStore` 구현은 둘이다. 메모리(기본, 인스턴스 1개 전용)와 Redis(옵션, 여러 대). 설정으로 고르고, Redis 없이 여러 대를 띄우면 한도가 대수만큼 늘어나므로 지원하지 않는다
- 카운터 채우기: 메모리 구현은 기동 시 DB 값으로 채운다. Redis 구현은 키가 **없을 때만** DB 값으로 채우고(`SET NX`), 있으면 Redis 값을 그대로 쓴다(지금 주기는 Redis 가 가장 정확하고 DB 는 배치만큼 늦다). Redis 가 비워지면 다음 요청에서 같은 규칙으로 다시 채운다. 최대 1초치 배치분이 덜 세어질 수 있고, 이미 허용한 오차다
- Redis 카운터 키의 TTL 은 예산 주기(`budget_reset_at`)와 RPM·TPM 윈도우에 맞춘다. 주기가 바뀌면 키가 저절로 사라진다
- 키 차단·삭제는 바꾼 인스턴스의 키 캐시만 지운다. 다른 인스턴스는 캐시 TTL(60초) 안에 반영된다(3.2)
- spend 는 배치에서 `spend = spend + ?` 로 더한다(여러 인스턴스가 같은 행을 갱신해도 맞게)
- 예산 주기 리셋은 `budget_reset_at` 컬럼과 주기 job 으로 한다. litellm 은 600초 간격이라 최대 10분 늦는다. 새 설계는 1분 간격이면 충분하다(추천). 여러 대일 때 한 대만 실행되게 PostgreSQL advisory lock 을 잡는다
- 요청 전에 최대 비용을 미리 잡는 예약 방식은 만들지 않는다(1차에는 과하다)

### 7.1 CounterStore

```go
type CounterStore interface {
    // 고정 윈도우 카운터를 올리고 올린 뒤 값을 돌려준다. 한도 검사와 증가를 원자적으로 한다
    IncrementIfBelow(ctx context.Context, key CounterKey, amount, limit int64, window time.Duration) (CounterResult, error)
    Add(ctx context.Context, key CounterKey, amount int64, ttl time.Duration) error        // 응답 후 토큰·spend 반영
    Get(ctx context.Context, keys []CounterKey) ([]*int64, error)
    SeedIfAbsent(ctx context.Context, key CounterKey, value int64, ttl time.Duration) error // 7장 카운터 채우기 규칙
    AcquireSlot(ctx context.Context, key CounterKey, limit int, lease time.Duration) (SlotResult, error) // 동시성
    ReleaseSlot(ctx context.Context, key CounterKey, slot SlotID) error
}
```

| 카운터 | 키(Redis 기준) | 값 | 만료 |
|---|---|---|---|
| RPM | `gw:rpm:{scope}:{id}:{분}` | 요청 수 | 윈도우 끝 |
| TPM | `gw:tpm:{scope}:{id}:{분}` | 토큰 수(응답 후 더함) | 윈도우 끝 |
| 기간 spend | `gw:spend:{scope}:{id}:{주기 시작}` | 비용(소수 6자리 고정소수) | `budget_reset_at` |
| 기간 토큰 | `gw:tok:{scope}:{id}:{주기 시작}` | 토큰 수 | `budget_reset_at` |
| 동시성 | `gw:conc:{deploymentId}`, `gw:conc:{scope}:{id}` | 슬롯 집합(만료 시각 점수) | 임대 시간 |

- `scope` 는 `key`·`team`, 배포 동시성은 `deployment`
- 메모리 구현은 `sync.Mutex` 로 지키는 맵(또는 `sync.Map` + `atomic.Int64`), Redis 구현은 Lua 스크립트로 검사와 증가를 한 번에 한다
- **동시성 슬롯은 임대(lease)로 잡는다.** 인스턴스가 죽으면 반납이 안 되므로 슬롯마다 만료 시각을 두고, 긴 스트림은 진행 중에 임대를 연장한다. 만료된 슬롯은 다음 획득 때 지운다
- spend 를 `numeric` 대신 고정소수(정수)로 세는 것은 Redis 의 원자 증가가 정수·실수만 지원하기 때문이다. DB 에는 `numeric` 으로 남긴다
- 키 범위(예: 키 + 팀)를 함께 검사할 때는 한 스크립트에서 모두 확인한 뒤 모두 올린다. 하나라도 넘으면 아무것도 올리지 않는다

## 8. 스키마 (이전 설계 7테이블 + 조사로 보강)

조사(G)에서 새 7테이블에 빠져 있던 것 중 **넣을 것**:
- `limit_policy`(`limits` 소유, scope=키·팀 + 대상 id): `max_budget`, `spend`, `tpm_limit`, `rpm_limit`, `max_parallel`, `budget_duration`, `budget_reset_at`
- `api_key`·`team`(`auth` 소유): `blocked`
- `model_deployment`: `input_cost_per_token`, `output_cost_per_token`(없으면 비용 0)
- `audit_log`: 관리 변경 기록(litellm 은 유료라 쓰지 않았지만 운영자에게 필요하다). 9장에 기록 범위
- 키 재생성은 `api_key.token` 교체 + 옛 해시 유예 기간(`deprecated_api_key`: `token`, `active_token`, `revoke_at`, auth 소유)

**넣지 않을 것**: MCP·에이전트·벡터·프롬프트·워크플로 같은 부가 기능 테이블 약 50개, 일별 롤업(처음에는 `request_log` GROUP BY. 느려지면 추가), 요청·응답 본문 컬럼(litellm 도 기본 꺼짐). 본문은 2026-11-30 에 `request_log` 가 아닌 별도 표 `request_body` 로 넣었다(집계가 읽는 표를 무겁게 하지 않으려고, `docs/security/request-body-logging.md`).
### 8.1 테이블

칸의 정본은 마이그레이션(`internal/core/migrations/`)이다. 이 표는 소유 모듈과 쓰임만 적는다. 테이블을 쓰는(INSERT·UPDATE·DELETE) 코드는 소유 모듈에만 있다.

| 테이블 | 소유 | 쓰임 |
|---|---|---|
| `app_user` | auth | 사용자. 역할, 비밀번호 해시, SSO 주체, 대시보드 로그아웃·비밀번호 변경 시각(그 전에 받은 로그인 키 거부), 정지 시각 |
| `team`, `team_member` | auth | 팀과 팀원(`admin`·`user`), 팀원 권한 목록 |
| `organization`, `organization_member` | auth | 조직과 조직원 |
| `project` | auth | 프로젝트(팀 아래 키 묶음) |
| `api_key` | auth | 가상 키. `token` 은 키 해시 |
| `deprecated_api_key` | auth | 재발급한 키의 옛 해시와 유예 끝 시각 |
| `deleted_api_key`, `deleted_user` | auth | 지운 키·사용자 기록. 지운 사용자는 아직 유효한 SSO 토큰이 계정을 다시 만들지 못하게 남긴다 |
| `invitation` | auth | 초대 링크 |
| `sso_identity_assertion` | auth | 보관한 IdP 토큰(봉인) |
| `limit_policy`, `limit_model_policy` | limits | 대상(키·팀·사용자·팀원·프로젝트·조직·고객·태그·프로바이더)별 한도·spend·리셋 시각, 모델별 한도 |
| `customer`, `tag` | limits | 등록한 고객(end user)과 태그. 등록한 것만 사용액을 쌓는다 |
| `request_log` | limits | 요청별 사용량. 기록 시점의 `key_token`·`user_id`·`team_id` 를 함께 남긴다 |
| `request_body` | limits | 요청·응답 본문(켰을 때만, `docs/security/request-body-logging.md`) |
| `model_deployment` | inference | 모델 배포와 봉인한 업스트림 키 |
| `guardrail` | inference | 가드레일 규칙 |
| `audit_log` | admin | 관리 변경 기록. litellm LiteLLM_AuditLog 와 같은 모양이라 대시보드 감사 화면이 그대로 읽는다. 변조 방지로 `seq`·`prev_hash`·`row_hash`(마스터 키 파생 키의 HMAC 해시 체인, advisory lock 으로 한 줄씩 잇는다)를 더했고 `GET /audit/verify` 가 확인한다 |
| `setting` | core | 이름-값 설정 표. 각 모듈이 자기 이름(IP 허용 목록, 본문 저장, 라우터 설정 등)만 읽고 쓴다 |

- 다른 모듈의 id 를 가리키는 컬럼(`request_log.key_token`, `limit_policy.target_id` 등)에는 외래 키를 걸지 않는다. 모듈 경계를 넘는 제약이기 때문이다. 그래서 키·사용자를 지울 때 그 대상의 `limit_policy` 행은 admin 이 소유 모듈 API 로 함께 지운다. 같은 모듈 안(`api_key.team_id → team`)에는 건다
- `request_log` 인덱스: (`created_at`), (`key_token`, `created_at`), (`team_id`, `created_at`), (`user_id`, `created_at`), (`session_id`, `created_at`)(세션 id 가 있는 행만). 파티셔닝은 보관 기간 삭제가 느려지면 월 단위로 추가한다
- 세션 저장 테이블은 두지 않는다. 세션은 litellm 과 같이 서명된 `token` 쿠키(JWT)라 서버 상태가 없고, 여러 대여도 sticky session 이 필요 없다

spend 는 `numeric` 으로 저장한다(litellm 은 Float). 스키마 변경은 마이그레이션 파일(`<4자리 번호>_<이름>.sql`)로만 하고, 적용된 파일은 고치지 않는다. 마이그레이션은 스키마만 바꾼다(행을 다시 쓰는 UPDATE·DELETE 금지).

## 9. 관리 API

조사(C): litellm 관리 엔드포인트는 514행, 이 중 **필수 41 / 후순위 150 / 제외 323**.

**필수 최소 세트**: 키(generate·update·delete·info·list·block·unblock·reset_spend), 팀 CRUD·멤버 add/delete/update·차단, 사용자 CRUD·`/me`, 모델(new·update·delete·info·그룹 정보), 헬스 프로브 3개, Keycloak 로그인·콜백·로그아웃, 사용자·팀 일별 사용량.

**바뀐 결정(사용자 결정, 2026-11-30)**: litellm 대시보드를 빼고 **자체 관리 화면**을 쓴다(`docs/webui.md`, 설계 `docs/superpowers/specs/2026-11-30-webui-design.md`). 대시보드는 화면이 40개가 넘고 그중 다수가 이 게이트웨이에서 빈 응답이라, 필요한 화면 9개만 둔다. 화면은 아래 litellm 모양 관리 API 를 그대로 부르고, 데스크탑 앱·CLI 도 같은 API 를 쓰므로 API 는 바꾸지 않는다. 아래 대시보드 화면 분류는 이전 결정의 기록이다. 대시보드만 쓰던 빈 응답 엔드포인트(`stubs.go`)는 앱·CLI 가 쓰지 않는 것부터 따로 정리한다.

**이전 결정(사용자 확인)**: UI 는 **공식 litellm 대시보드**(`../gateway/ui/litellm-dashboard`, Next.js. 이하 `ui/` 경로는 이전 저장소 기준)를 계속 쓴다. 따라서 기존 설계의 자체 `/api/v1/*` spec 은 **폐기**하고, **대시보드가 쓰는 화면에 한해 litellm 관리 API 와 같은 경로·요청·응답 모양**으로 만든다. (`ui/ko-dashboard` 는 저장소에 없고 설계 문서에만 있던 것이라 쓰지 않는다)

진행 방식:
1. **대시보드는 코드 수정 없이 그대로 쓴다**(사용자 결정). 서버 설정 `enabled_ui_pages_internal_users` 는 일반 사용자에게만 적용되고(`leftnav.tsx:142` 의 `!isAdmin` 조건) 관리자 메뉴는 그대로 보인다. 그래서 만들지 않는 기능의 엔드포인트는 **화면이 깨지지 않는 빈 응답**(빈 목록·기본값)으로 답한다. 화면은 `ui/litellm-dashboard/src/app/(dashboard)/` 폴더 기준이고, 아래 분류는 "동작을 보장할 화면"과 "빈 응답으로 두는 화면"이다(폴더 이름만 보고 나눈 것이라 각 화면의 실제 동작은 미확인)
   - **동작 보장**: `home`, `api-keys`, `teams`, `users`, `models-and-endpoints`, `model-hub-table`, `usage`, `logs`, `playground`, `change-password`, `ui-theme`, `api-reference`, `guardrails`(2026-11-28 에 로컬 내용 필터를 만들면서 빈 응답에서 옮김. `docs/security/guardrails.md`)
   - **빈 응답(확정)**: `guardrails-monitor`, `policies`, `tool-policies`, `workflows` (사용자 결정. 정책 기능은 만들지 않는다. 가드레일 목록·생성은 위처럼 실제 기능이고, 사용 현황·로그 화면만 빈 응답이다)
   - **빈 응답(제안, 미확정)**: `mcp-servers`, `agents`, `skills`, `memory`, `prompts`, `vector-stores`, `lens`, `cost-optimization`, `logging-and-alerts`(외부 SaaS 콜백), `telemetry`(폐쇄망 원칙상 반드시 숨김)
   - **쓰는지 확인 필요(그때까지 빈 응답, M5 후보)**: `budgets`(별도 예산 객체 필요), `cost-tracking`, `router-settings`, `caching`, `admin-panel`, `access-groups`, `model-insights`, `old-usage`, `transform-request`, `search-tools`
2. 동작을 보장할 화면이 부르는 엔드포인트만 구현한다. 나머지 화면의 엔드포인트는 대시보드가 부르는 경로 전부를 빈 응답으로 받아 준다(목록은 대시보드 소스에서 뽑는다). 모양의 근거는 대시보드의 타입 클라이언트(`ui/litellm-dashboard/src/lib/http/schema.d.ts`, OpenAPI 에서 생성)와 litellm OpenAPI 스냅샷(`litellm/proxy/_lazy_openapi_snapshot.json`)이다. 이 둘로 **계약 테스트**를 만든다(요청·응답 필드가 같은지)
3. 대시보드를 새 게이트웨이에 실제로 붙여 화면마다 브라우저로 확인한다(M3·M4 종료 기준)

규모: **대시보드 화면은 전부 쓴다**(사용자 결정). 대시보드가 부르는 관리 엔드포인트 전부(조사 추정 최대 약 269개, 정규식 추정이라 동적 경로는 놓쳤을 수 있음)를 처음부터 등록하고, 실제 구현(필수 최소 41개부터)과 빈 응답 중 하나로 답한다.

위험(확인 필요):
- **유료(premium) 기능은 라이선스로 잠그지 않는다.** 대시보드에 주는 `premium_user` 같은 플래그는 항상 켜진 값으로 줘서 화면이 잠기거나 업셀 문구가 뜨지 않게 한다. 유료 기능이 필요해지면 우리가 직접 만든다(그 전까지는 빈 응답)
- 안 만드는 기능의 화면이 관리자 메뉴에 그대로 남는다. 빈 응답이 화면을 깨뜨리지 않는지 **화면마다 브라우저로 확인**해야 하고, 깨지는 화면은 그 엔드포인트 응답의 모양을 조정한다(UI 는 고치지 않는다). 확인 전에는 몇 개가 깨질지 알 수 없다
- (2026-11-30 에 자체 관리 화면으로 바뀌었다. 위 "바뀐 결정" 참고. 아래는 그 전 기록이다) **이번에는 백엔드만 바꾼다**(사용자 결정). 대시보드는 지금 소스(`ui/litellm-dashboard`)와 지금 배포 방식(`ui/Dockerfile` 의 nginx 컨테이너가 정적 파일을 서빙)을 그대로 쓰고, nginx 의 백엔드 주소만 새 게이트웨이로 바꾼다. 코드는 수정하지 않고, upstream 대시보드 업데이트는 따라가지 않고 고정한다. 전달 방식은 **실행 파일에 포함**으로 정했다(사용자 결정 2026-11-28, `docs/dashboard.md`): 게이트웨이가 `/ui`·`/_next` 를 직접 내준다. 아래 11장의 nginx 배치는 `DASHBOARD_DIR=none` 으로 빌드하는 경우의 대안이다
- litellm 의 모양을 따르므로 응답에 litellm 의 유료 기능 빈자리 필드가 남을 수 있다. 계약 테스트에서 필요한 필드만 본다

**litellm 과 다르게 하는 것(버그라서 따르지 않는다, 사용자 결정)** — 근거는 `docs/litellm-inventory/H_team_user_contract.md`
- `/team/info`·`/team/list` 응답에 키 해시(`token`)를 넣지 않는다. litellm 은 팀의 키 목록에 해시를 그대로 노출한다
- `/user/update` 에 없는 `user_id` 가 오면 만들지 않고 404 로 답한다. litellm 은 proxy_admin 이 부르면 새 사용자를 만든다
- SSO 로 처음 들어온 사용자의 별칭은 litellm 기본(Keycloak `sub` UUID, K 2.4) 대신 `name`(없으면 `preferred_username`) 클레임을 쓴다. 데스크탑이 별칭을 이름으로 보이기 때문이다
- 대시보드 세션 키도 데스크탑과 같은 자기 완결 로그인 키다(`L_dashboard_login_contract.md`). litellm 은 로그인마다 DB 에 가상 키(`team_id="litellm-dashboard"`, 예산 1 USD)를 하나씩 만들고 지우지 않는다. 그래서 세션 키에 1 USD 예산이 없고 `/key/list` 에 나올 일이 없다. 로그아웃은 그 사용자의 대시보드 세션을 **모두** 끊는다(사용자 행의 `ui_sessions_revoked_at` 보다 먼저 발급된 세션을 거부한다. litellm 은 그 세션 하나만). 데스크탑 로그인 키는 로그아웃과 상관없다
- 대시보드 세션도 7일간 유효하다(litellm `LITELLM_UI_SESSION_DURATION` 기본 24시간)
- 대시보드 관리자 로그인(`admin` + 마스터 키, litellm `UI_USERNAME`·`UI_PASSWORD` 기본)은 `GATEWAY_LOGIN_METHODS=sso` 만 골라도 된다. 대시보드를 처음 여는 길이기 때문이다. DB 사용자의 비밀번호 로그인은 로그인 방식에 `password` 가 있을 때만 된다
- 감사 로그(`/audit`, `/audit/{id}`)는 litellm 에서 유료 기능이라 비어 있지만 우리는 무료로 기록한다. 키·팀·사용자의 생성·수정·삭제·차단·해제·재발급(팀원 변경은 팀 수정)을 응답이 성공일 때만 남긴다. `updated_values` 는 요청 본문(키 원문·비밀번호 제외)이고 `before_value` 는 아직 비어 있다(litellm 은 바뀌기 전 행을 싣는다). 대상은 키 해시·팀 id·사용자 id 다. 모델·설정 변경과 일괄 수정(`/user/bulk_update`)은 아직 기록하지 않는다. 조회는 `proxy_admin`·`proxy_admin_viewer` 만 된다
- 키 재발급(`/key/{key}/regenerate`)의 `grace_period`(`24h`·`2d` 등)를 받는다. 그 기간 동안 옛 키도 새 키로 인증된다(`deprecated_api_key` 표, 유예 중 키는 캐시하지 않아 끝나는 때 바로 막힌다). 비었거나 형식이 틀리거나 0 이하면 litellm 처럼 무시하고 바로 폐기한다. 환경 변수 기본값(`LITELLM_KEY_ROTATION_GRACE_PERIOD`)은 받지 않는다. 유예 중 다시 재발급하면 옛 해시는 가장 새 키를 가리키게 옮겨 가 약속한 기간을 지킨다(litellm 은 이때 끊긴다)
- 숫자 필드에 온 숫자 문자열(`"4.25"`)은 litellm(pydantic)처럼 숫자로 받는다. 대시보드의 숫자 입력이 문자열로 보내기 때문이다(`core.Change` 로 읽는 수정 필드). 숫자로 읽을 수 없는 문자열은 422 `int_type`·`float_type` 이고, 오류 위치(`loc`)는 JSON 키만, `input` 은 보낸 값이다
- 팀원별 한도(`max_budget_in_team`, `tpm_limit`, `rpm_limit`, `budget_duration`)를 `limit_policy` 의 `team_member` 종류(대상 id `팀id:사용자id`, litellm descriptor 와 같다)로 저장한다. `/team/member_update`, 팀원 일괄 수정(merge-patch), `/team/bulk_member_add` 의 `max_budget_in_team` 으로 정하고, 팀 키를 가진 사용자의 요청마다 검사한다(예산 초과 422 `Budget has been exceeded! User=… in Team=…`, 속도 제한 429). 사용액은 그 팀에서 그 사용자가 쓴 만큼 쌓이고 `reset_spend` 로 되돌린다. `reset_budget` 은 팀원 한도를 모두 지운다. 팀원을 빼거나 팀·사용자를 지우면 팀원 한도·사용액도 지워진다. 다음은 아직 없다: 팀 기본 팀원 예산(`team_member_budget_id`, `budget_source` 는 늘 `none`/`member`), 팀원별 허용 모델(`allowed_models` 를 정하는 행은 결과 행에 실패로 남긴다), 임시 예산 증액
- 모델 추가 폼의 제공자는 우리가 중계하는 Ollama·Ollama Chat·Hosted vLLM 만 보인다. 업스트림 API 키(`api_key` 등)는 저장하지 않는다
- 사용량·로그 화면(`N_usage_logs_contract.md`)은 litellm 의 일별 집계 표 대신 `request_log` 를 그때그때 묶어 만든다. 그래서 다음이 다르다:
  - 로그의 키 별명·팀 이름은 요청 시점 값이 아니라 지금 값이다
  - 사용자 없는 키(서비스 계정)로 비관리자가 로그를 보면 litellm 은 전부 보여 주지만 우리는 아무것도 보여 주지 않는다
  - 클라이언트가 끊은 요청(취소)도 실패로 센다
  - 태그·응답 캐시(`cache_hit`)·최종 사용자는 기록하지 않으므로 빈 값으로 내고, 그 값으로 거르면 빈 결과다.
  - 세션 id 는 litellm 과 같은 곳(`x-litellm-trace-id`·`x-litellm-session-id`·`x-*-session-id` 헤더, Anthropic `metadata.user_id`, 본문 `litellm_session_id`·`litellm_trace_id`·`metadata.session_id`·`metadata.trace_id`)에서 꺼낸다. 다른 점: 세션이 없으면 litellm 은 요청마다 새 uuid 를 넣지만 우리는 NULL 로 둔다(묶음 결과는 같다). `x-*-session-id` 가 여럿이면 litellm 은 헤더 순서로 고르지만 우리는 이름순으로 고르고 `*-parent-session-id` 는 뺀다. 200자를 넘는 값은 세션이 없는 것으로 본다. 본문은 저장을 켠 뒤의 요청만 로그 상세에 있다(`docs/security/request-body-logging.md`)
- 비밀번호 정책(12자 이상, 대문자·소문자·숫자·특수 문자)은 litellm 과 같다. litellm 이 기본으로 켜는 유출 비밀번호 검사(haveibeenpwned 호출)는 폐쇄망이라 하지 않는다
- 본인이 비밀번호를 바꾸면 그 사용자의 대시보드 세션이 지금 세션까지 모두 끊긴다(litellm 은 지금 세션은 남긴다). 세션을 DB 에 두지 않아 하나만 남길 수 없다
- 관리자가 정한 비밀번호의 "다음 로그인 때 변경" 강제는 대시보드 세션에만 건다. 데스크탑 로그인은 막지 않는다
- 초대 온보딩으로 연 세션은 비밀번호 로그인 세션으로 본다(바로 비밀번호를 바꿀 수 있다). litellm 은 이 세션에서 변경이 403 이다
- 팀·사용자 라우트 권한(H 1장 표)은 핸들러가 판정한다. 팀 admin 의 `/team/update` 는 litellm 처럼 설정 `team_admin_editable_team_fields` 가 열어 준 필드만 되고(기본은 비어 있어 못 바꾼다), 우리는 `tpm_limit`·`rpm_limit`·`max_budget`(올리려면 `raise_max_budget`)·`soft_budget`·`metadata` 만 열 수 있다
- 비관리자의 `/user/info`(v1)를 `user_id` 없이 부르면 litellm 은 모든 팀을 보여 주지만 우리는 본인 정보만 준다
- 모델 기능 점검 `POST /gateway/models/{id}/check`(litellm 에 없음, 관리 화면 모델 서랍의 "기능 점검", 2027-01-01): 적어 둔 `supports_*` 가 맞는지 보려고 배포를 실제로 불러 스트리밍·이미지·도구 호출·추론 강도를 본다(요청 최대 10개, 동시에 3개까지. `/health` 처럼 사용량에는 남지 않는다). 거절(400·415·422·501)하거나 못 해낸 것만 `unsupported` 이고 시간 초과·5xx·인증 오류는 `unknown` 이다. 설정은 점검이 바꾸지 않고, 관리자가 결과를 보고 반영한다. vLLM 은 추론하지 않는 모델에도 모든 `reasoning_effort` 를 받으므로 추론이 실제로 온 적이 있어야 추론 모델로 본다
- 월별 지출 보고서 `GET /gateway/spend/monthly?month=YYYY-MM[&format=csv]`(litellm 에 없음, 관리 화면 활동 → 비용 탭, 2026-12-14): 부서별 월 청구를 위해 한국 시간 달로 팀 → 사람 → 모델별 금액을 준다. litellm `/global/spend/report` 는 유료 기능이고 UTC 일 단위라 쓰지 않는다. 전체 조회 권한(관리자·관리 조회자)만 본다. 금액 단위는 `ui_settings.currency`(USD·KRW, 표시만 바꾸고 환산하지 않는다)
- SSO 로 들어온 사용자를 이메일로 기존 계정에 묶을 때 litellm 은 아무것도 보지 않지만 우리는 다음을 막는다. 이미 다른 SSO 주체(`sub`)에 묶인 계정은 거부한다. 아직 SSO 에 묶이지 않은 계정(관리자가 만든 계정)은 IdP 가 `email_verified=false` 라고 한 이메일로는 묶지 않는다. 새 사용자는 이메일 확인 여부와 상관없이 만든다(관리자가 만든 Keycloak 계정은 확인 표시가 없는 경우가 많다)
- SSO 로그인은 litellm(user_id·이메일로 찾는다)과 달리 먼저 SSO 주체(`sub`, `sso_user_id`)로 계정을 찾는다. 회사 IdP(pims)가 이메일을 주지 않아 사번 계정이 따로 생기므로, 관리자가 `POST /gateway/user/merge_sso`(litellm 에 없음, 관리 화면 사람 서랍의 "SSO 계정 합치기")로 그 계정의 `sub` 를 기존 계정에 옮기고 사번 계정은 `/user/delete` 처럼 지운다(키 삭제, 사용 기록은 사번 user_id 로 남음). 이후 로그인은 기존 계정으로 들어온다
- SSO 로그인 토큰 보관(`GATEWAY_SSO_KEEP_IDP_TOKEN=true`): litellm `SSOIdentityAssertion` 처럼 SSO 로그인 때 IdP 의 id_token·refresh_token 을 봉해(마스터 키에서 파생한 AES-256-GCM) `sso_identity_assertion` 에 사용자당 한 행 두고, 마지막 로그인이 덮어쓴다. litellm 은 MCP 서버(`oauth2_id_jag`)가 있을 때만 저장하고 게이트웨이 안에서만 쓰지만, 우리는 MCP 가 없어 설정으로 켜고 앱에 내준다: `POST /gateway/sso/idp_token`(litellm 에 없음)을 로그인 키로 부르면 refresh_token 으로 IdP access token 을 새로 받아 `{access_token, token_type, expires_in}` 로 준다(IdP 가 새 refresh_token 을 주면 바꿔 둔다, 갱신은 한 번에 하나). 사용자의 SSO 토큰을 앱에 내주는 기능이다. 앱·플러그인은 이 토큰으로 같은 IdP 를 믿는 사내 API 를 부른다(어떤 API 인지는 게이트웨이가 모른다). 가상 키·마스터 키·비밀번호 로그인 키로는 받지 못하고(403 `type=sso_login_required` — 가드의 다른 403 과 가르려고 따로 둔다, desktop #2943), 보관이 없으면 404, IdP 가 갱신을 거절하면 401(둘 다 `type=sso_reauth_required`). 그때 앱은 `GET /gateway/sso/idp_reauth`(litellm 에 없음, 공개)를 브라우저로 연다. 다시 SSO 로그인하되 로그인 키는 새로 내주지 않고 보관한 토큰만 바꾸므로, 앱은 쥔 로그인 키로 idp_token 을 다시 부르면 된다(바뀌는 것은 브라우저에서 로그인한 그 사람의 토큰뿐). 켜면 SSO 로그인 scope 에 `offline_access` 를 더한다: 보통 refresh_token 은 IdP 로그인 세션과 함께 끝나 7일짜리 로그인 키보다 먼저 죽을 수 있는데(2026-12-02 지금 IdP 에서 약 46시간), offline 토큰은 고정 만료가 없고 쓰지 않은 채 지나는 시간(Keycloak 기본 30일)으로만 끝난다(IdP 가 client 에 offline_access 를 허용해야 한다. 지금 IdP 는 허용함, 2026-12-02 확인. litellm 은 보관할 때 Microsoft 는 `offline_access`, Google 은 `access_type=offline` 을 알아서 붙이고, generic OIDC 는 운영자가 `GENERIC_SCOPE` 에 넣어야 청한다. 우리는 Keycloak 하나라 켜면 붙인다). 게이트웨이는 이 토큰으로 다른 서비스를 직접 부르지 않는다
- SSO 코드 교환이 IdP 에서 거절되면 그 이유(litellm 문구)를 보여 주고, 연결 실패 같은 그 밖의 오류는 내부 주소가 섞여 있어 감추고 로그에만 남긴다
- 로그인 시도 제한은 같은 아이디·IP 조합(10회)과 같은 IP 총량(50회)을 각각 15분 창으로 센다. 비밀번호를 확인하는 모든 길(데스크탑 로그인, 대시보드 로그인, 비밀번호 변경)이 같은 문(`passwordGate`)을 지난다. PBKDF2 계산은 동시에 CPU 코어 절반(최소 2개)까지만 돌린다
- 비밀번호를 바꾸거나 관리자가 정해도 데스크탑 로그인 키는 끊지 않는다(사용자 결정). 데스크탑 키는 대시보드 로그아웃·비밀번호 변경과 상관없이 7일 유효하고, 사용자 차단·팀 제외는 요청마다 바로 반영된다
- 부팅 설정의 `proxy_base_url` 은 늘 null 이다. 그러면 대시보드는 `LITELLM_BACKEND_URL`(호스트 분리) 또는 자기 출처(한 호스트)로 API 를 부른다(11장 운영 구성)
- 로그인 키의 암호 키(AES-256-GCM)와 대시보드 JWT 의 서명 키(HMAC-SHA256)는 마스터 키에서 용도별로 파생한다(`HMAC(마스터, 용도)`). litellm 은 마스터 키를 직접 쓴다. 파생 방식을 바꾼 배포에서는 이전에 발급한 로그인 키·대시보드 세션·초대 링크가 무효가 되어 다시 로그인해야 한다
- 데스크탑이 받는 로그인 키(`litellm_login_…`)는 7일간 유효하다. litellm 기본은 24시간(`CLI_JWT_EXPIRATION_HOURS`)이다. 요청마다 사용자·팀을 다시 읽으므로 차단·팀 제외는 기간과 상관없이 바로 반영된다
- 데스크탑 로그인 화면은 로그인 방식에 SSO 와 비밀번호가 둘 다 있으면 둘 중 고르게 한다(litellm 원본은 SSO 만, 포크는 설정으로 하나만)
- 팀 admin 은 자기 팀 사용자에게 초대 링크를 만들 수 있지만, 대상이 관리자 역할(`proxy_admin`, `proxy_admin_viewer`)이면 거부한다. 초대 링크로 비밀번호를 새로 정하면 그 계정으로 로그인하게 되어, 허용하면 팀 admin 이 관리자 계정을 가로챌 수 있다(실제로 재현했다). litellm 은 대상의 역할을 보지 않는다
- `/v2/team/list` 를 일반 사용자가 `user_id` 없이 부르면 호출자 id 로 채운다. litellm 은 채우는 코드가 실행되지 않아 401 을 준다(`I_team_user_screens_contract.md`)
- 팀원은 `team_member` 한 곳에만 둔다. litellm 은 팀의 `members_with_roles` 와 사용자의 `teams` 두 곳에 따로 저장해 v1·v2 목록이 어긋날 수 있다. 응답 모양은 litellm 과 같게 두 필드 모두 `team_member` 에서 만든다

## 10. 폐쇄망 검증

litellm 에서 **기본으로 외부에 나가는 것**(조사 B·D·E·F): 모델 가격표(GitHub), 블로그 RSS, GitHub 최신 릴리스 확인, Anthropic beta 헤더·오토라우터·정책 템플릿 원격 로딩, HuggingFace 토크나이저, pwnedpasswords, 라이선스 검증, telemetry. 새 게이트웨이는 **해당 기능을 만들지 않는다**.
검증: e2e 를 외부 네트워크를 막은 컨테이너(Ollama·Keycloak·Postgres 만 연결)에서 돌려 외부 연결 시도가 0 임을 본다. 코드에는 사설·내부 주소 외 URL 이 들어가지 않게 린트로 막는다(`docs/legacy/gateway-rules/architecture.md` 5번 방식을 이어 쓴다).
로그: 구조 JSON, 기본 INFO(litellm 은 DEBUG 가 기본이라 요청 본문이 남을 수 있다). 키·토큰·Authorization 은 마스킹. 요청 본문은 기본으로 남기지 않는다.

## 11. 운영 구성

### 11.1 설정

설정은 환경 변수로 받는다(설정 파일 없음). 모델 배포·키·팀·한도는 DB(관리 API)로 다루고 설정 파일에 두지 않는다.

| 키 | 기본값 | 뜻 |
|---|---|---|
| `GATEWAY_LISTEN` | `:4000` | 수신 주소. litellm 기본 포트와 같다 |
| `GATEWAY_TRUSTED_PROXIES` | 없음 | `X-Forwarded-For` 를 믿을 앞단(리버스 프록시)의 IP·CIDR(쉼표). 앞단 뒤에서는 모든 요청의 출발지가 앞단 주소라 이 값 없이는 로그인 시도 제한이 사용자 구분 없이 전체에 걸린다. 직접 연결한 상대가 이 목록에 있을 때만 헤더를 읽고, 오른쪽부터 신뢰 대역을 건너뛴 첫 주소를 쓴다. 비면 헤더를 쓰지 않는다(litellm 의 `use_x_forwarded_for` 와 같은 뜻) |
| `GATEWAY_DATABASE_URL` | 없음(필수, M1 DB 부터) | PostgreSQL 연결 문자열 |
| `GATEWAY_MASTER_KEY` | 없음(필수) | 없으면 기동 거부. 환경 변수·시크릿으로만 |
| `GATEWAY_ALLOWED_IPS_DISABLE` | 없음 | `true` 면 IP 허용 목록(6장)을 무시한다. 목록에서 자기 IP 를 빼고 저장해 잠겼을 때의 비상 해제이며 기동 로그에 경고를 남긴다. 목록을 고친 뒤 지우고 다시 띄운다 |
| `GATEWAY_TLS_CERT_FILE`, `GATEWAY_TLS_KEY_FILE` | 없음 | 둘 다 있으면 직접 TLS 종단(1.2 이상, HSTS `max-age=31536000`, 인증서 파일 변경을 10초 간격으로 확인해 재기동 없이 교체, 새 파일이 깨졌으면 이전 것 유지). 하나만 있으면 기동 거부. 비우면 평문(기동 경고)이고 앞단이 종단한다. 앞단 뒤에서는 신뢰 앞단의 `X-Forwarded-Proto: https` 로 쿠키 `Secure` 를 정한다. `docs/security/tls.md` |
| `GATEWAY_AUDIT_RETENTION_DAYS` | `365` | 감사 기록(`audit_log`) 보관 일수. 하루마다 지난 기록을 5000줄씩 나눠 지우고 지운 사실을 `retention_purged` 한 줄로 남긴다. `0` 은 영구 보관(기동 경고). 정수가 아니거나 음수면 기동 거부. 사용량 기록(`request_log`)은 90일 고정 |
| `GATEWAY_DRAIN_TIMEOUT_SECONDS` | `60` | 정상 종료(`SIGTERM`) 때 진행 중인 요청을 기다리는 초. 넘으면 남은 요청을 취소하고 그때까지의 사용량을 기록한다. 긴 스트림이 배포 때 잘리면 늘린다. 컨테이너의 강제 종료 시간(compose `GATEWAY_STOP_GRACE_PERIOD`, k8s `terminationGracePeriodSeconds`)은 이보다 15초 이상 길어야 한다. 1 이상의 정수가 아니면 기동 거부 |
| `GATEWAY_LOGIN_METHODS` | 비면 `password`, `GATEWAY_SSO_ISSUER` 가 있으면 `sso,password` | `password`(litellm 자체 로그인), `sso`(Keycloak), `sso,password`. 틀린 값이면 기동 거부. 6장 |
| `GATEWAY_COUNTER_STORE` | `memory` | `memory`(인스턴스 1개) 또는 `redis`(여러 대). 틀린 값이면 기동 거부 |
| `GATEWAY_REDIS_URL` | 없음 | `counter-store=redis` 일 때 필수(`redis://[:비밀번호@]호스트:6379/0`, TLS 는 `rediss://`). 기동 때 연결을 확인하고 닿지 않으면 기동하지 않는다. 운영 중 장애는 메모리 카운터로 이어서 처리한다(연속 3번 실패하면 5초간 Redis 를 건너뜀) |
| `GATEWAY_LIMITS_FAIL_CLOSED` | `false` | Redis 장애 시 요청 거부 여부(litellm `fail_closed_rate_limit_enforcement`). 구현함: 서킷 브레이커가 열린 동안 카운터가 필요한 한도(RPM·TPM·TPD·동시성)가 걸린 요청만 503. 브레이커가 열리기 전 연속 실패 3번까지와 열린 시간이 지난 시험 요청은 메모리로 처리된다. `redis` 저장소에서만 쓸 수 있다 |
| `GATEWAY_SSO_ISSUER` / `_CLIENT_ID` | 없음 | SSO(Keycloak) |
| `GATEWAY_JWT_ISSUER` / `_AUDIENCE` / `_JWKS_URL` | 없음(꺼짐) | Keycloak 토큰으로 API 직접 호출. 발급자가 있어야 켜지고 대상은 필수 |
| `GATEWAY_GROUP_MAP` / `GATEWAY_GROUPS_CLAIM` | 없음 | Keycloak 그룹 → 팀·관리자 표. JWT 호출과 SSO 로그인이 같이 쓴다(`docs/security/group-mapping.md`) |
| (없음) | | `model_deployment.api_key_encrypted`(업스트림 키)의 암호화 키는 별도 환경 변수 없이 마스터 키에서 용도별로 파생한다(`HMAC(마스터, 용도)`, 로그인 키와 같은 방식). 마스터 키를 바꾸면 저장된 업스트림 키는 풀 수 없고, 그 모델의 추론만 실패하며 모델 편집에서 키를 다시 넣으면 된다 |

설정 키 이름은 우리 것으로 두되, 같은 뜻의 litellm 설정이 있으면 표에 함께 적는다.

다음은 환경 변수 없이 코드에 고정한 값이다(`internal/app/app.go`). 바꿀 요구가 생기면 그때 환경 변수로 연다.

| 값 | 고정값 |
|---|---|
| 사용량 배치(건수 / 주기 / 채널 크기) | `100` / `1s` / `10000` |
| DB 가 답하지 못한 사용량 배치 다시 쓰기 | `3` 번, `1s`·`2s`·`4s` 뒤(litellm `n_retry_times=3`, `2**i` 초). DB 가 거절한 배치는 반으로 나눠 거절된 행만 버린다 |
| 키 캐시 TTL | `60s`(litellm 기본과 같다) |
| `request_log` 보관 기간 | `90일` |
| 업스트림 HTTP 클라이언트 시간 제한 | `upstreamClient()` 안 |

### 11.2 배포 형태

| 형태 | 구성 | 쓰는 곳 |
|---|---|---|
| 작은 사이트 | 게이트웨이 1대 + PostgreSQL (+ Ollama, Keycloak) | 기본. `counter-store=memory` |
| 확장 | 게이트웨이 N대(로드밸런서 뒤) + PostgreSQL + Redis (+ Ollama, Keycloak) | `counter-store=redis` |

- **관리 화면은 게이트웨이 실행 파일에 들어 있다**(2026-11-30, `docs/webui.md`). `http(s)://게이트웨이/ui/` 로 열고 같은 출처라 웹 SSO 가 된다. 따로 내리는 화면 컨테이너는 없다(2026-11-28 까지는 litellm 대시보드를 넣었다)
- 컨테이너 이미지는 폐쇄망 반입용으로 만든다. 런타임에 아무것도 내려받지 않는다
- 헬스: liveness·readiness 는 litellm 과 같이 인증 없이 연다. readiness 는 DB 연결만 본다. Redis 장애는 메모리 카운터로 이어서 처리하므로(11.1 `GATEWAY_REDIS_URL`) 트래픽을 빼지 않는다

### 11.3 관측

- 메트릭: Prometheus 텍스트 형식 `/metrics`(외부 패키지 없이 `app/metrics.go` 가 쓴다)(인증 여부는 litellm 기본을 따른다). 요청 수·지연·첫 토큰까지 시간·토큰 수(모델·키·팀별), 429 사유별 수, 사용량 채널 길이와 버린 건수, 배치 쓰기 실패, Redis 서킷 상태, 배포별 동시 요청 수
- 업스트림 지표: `gateway_llm_failures_total{model,reason}`(실패로 끝난 요청, reason 은 `error_code`), `gateway_upstream_failures_total{model,status,recovered}`(실패한 호출. `recovered="true"` 는 재시도·폴백이 흡수해 클라이언트는 모르는 실패다), `gateway_upstream_retries_total`·`gateway_upstream_fallbacks_total`(부른 모델별), `gateway_deployment_cooldowns_total`
- 로그: 구조 JSON, 기본 INFO. 요청마다 요청 ID 를 남기고 응답 헤더로도 돌려준다(litellm `x-litellm-call-id` 와 같은 이름). 키·토큰·`Authorization` 은 마스킹하고 본문은 남기지 않는다
- 트레이싱: 1차에는 넣지 않는다. 필요해지면 폐쇄망 안의 수집기로만 보낸다

### 11.4 테스트

| 층 | 무엇을 | 어떻게 |
|---|---|---|
| 단위 | 한도 계산, 배포 선택, 오류 변환, SSE 정규화 | `go test`, 가짜 시계·`httptest` 업스트림·메모리 `CounterStore` |
| vLLM 모양 | usage·스트림 이벤트·오류 문구를 세 API(Chat·Messages·Responses)로 끝까지 | vLLM 소스에 맞춘 가짜 서버 `internal/inference/vllmtest`, 시험은 `internal/app/vllm_test.go`. 손으로 볼 때는 `go run ./internal/inference/vllmtest/serve`. 진짜 vLLM 을 대신하지는 못하므로 버전을 올릴 때는 실제 서버로도 본다 |
| 모듈 | 모듈 하나의 공개 API 동작 | 패키지 단위 `go test`, 다른 모듈은 인터페이스 가짜 |
| 경계 | 순환 의존, `internal` 참조, 모듈 의존 방향, 라우트 권한 선언 누락 | 컴파일러, `internal/app/architecture_test.go`, 라우트 검사 테스트 |
| 계약 | OpenAI SDK 요청·응답 모양, 대시보드가 기대하는 관리 API 모양 | OpenAI SDK 실호출, 대시보드 `schema.d.ts`·litellm OpenAPI 스냅샷과 비교 |
| 저장소 | pgx 쿼리, 마이그레이션, Redis Lua 스크립트 | 실제 PostgreSQL·Redis. 테스트 도우미가 `docker run` 으로 띄우고(외부 패키지 없이 `os/exec`), `GATEWAY_TEST_DATABASE_URL` 이 있으면 그것을 쓴다. Docker 가 없으면 건너뛰지 않고 실패한다(CI 에서 조용히 빠지지 않게). 폐쇄망 CI 는 이미지를 미리 반입 |
| e2e | 실제 Ollama 스트리밍, 끊김 시 취소, 외부 연결 0 | 외부 네트워크를 막은 compose |
| 확장 | 2대 + Redis 에서 한도 공유, 키 차단 전파 | compose 에 게이트웨이 2대 |

## 12. 단계

| 단계 | 내용 | 끝났다는 기준 |
|---|---|---|
| M1 (완료 2026-11-21) | 신원 기반: DB(pgx·마이그레이션), 마스터 키 인증, 라우트 권한 선언, 오류 envelope, 팀·사용자·팀원 관리 API(litellm 모양) | 마스터 키로 팀·사용자를 만들고 팀에 사용자를 넣고 조회한다. 다른 키·키 없음은 401 |
| M2 | 키 발급·수정·차단·삭제·조회(`/key/*`), 키 검증(60초 캐시) | 발급한 키로 인증되고, 차단하면 401 |
| M3 | 추론 프록시: chat(스트리밍)·models·embeddings, 모델 관리 API, 예산·제한, 배치 기록, 사용량 조회, `/metrics` | OpenAI SDK 가 주소·키만 바꿔 동작, 클라이언트 끊김 시 업스트림 취소 확인, 운영자가 사용량을 본다 |
| M4 | Keycloak SSO·JWT 직접 인증, 그룹 매핑, 대시보드 | SSO 로그인으로 키 발급, JWT 로 API 호출 |
| M5 | 후순위 필요한 것만: `/v1/completions`, `/v1/responses`, `/v1/messages`, 이미지·음성, openai-compatible 프로바이더. **빈 응답으로 둔 화면을 필요할 때 실제 기능으로 교체**(예: 예산 객체, 비용 설정, 라우터 설정, 가드레일). 교체는 화면 단위로 하나씩 | 사용자가 요청한 것만. 교체한 화면은 브라우저에서 동작 확인 |

**순서 변경(2026-11-21, 사용자 결정): lite 데스크탑에서 쓰는 기능을 먼저 만든다.** 데스크탑은 API 키(기본) 또는 SSO CLI 흐름으로 붙고 `/v1/models`, `/v1/chat/completions`(스트리밍), `/model_group/info` 를 부른다. 그래서 M3 의 추론 경로 핵심(모델 배포 등록 `/model/new`, 위 세 라우트, 모델 접근 검사, 스트림 중계·끊김 취소)을 M2 직후 먼저 만들었다. 이어서 데스크탑 SSO(`/sso/cli/start`·`/sso/cli/poll`·`/sso/key/generate`, M4 의 일부)와 계정 화면이 부르는 `/v2/user/info`·`/key/info`·`/team/info`·`/user/daily/activity`·`/spend/logs` 를 먼저 하고, 예산·속도 제한·사용량 기록·대시보드 나머지는 그 뒤에 한다.

**빈 응답 → 실제 기능 교체를 쉽게 하는 구조**: 관리 API 의 경로마다 핸들러를 한 곳(`admin/routes`)에 등록하고, 빈 응답용 핸들러(`StubHandler`)를 실제 핸들러로 바꾸는 것만으로 교체되게 한다. 경로·요청·응답 모양은 대시보드가 이미 기대하는 것이라 바뀌지 않는다. 기능이 늘어도 UI 는 손대지 않는다.

**제외**(조사 A·F·B): files·batches·fine_tuning·assistants·vector_stores·realtime·A2A·MCP(약 5.4만 줄)·프로바이더 패스스루(약 1.8만 줄, 기본 업스트림이 외부 주소)·자동 라우터(약 1.2만 줄)·외부 SaaS 콜백 약 58종·외부 SaaS 가드레일 약 40종·SCIM·알림·청구 내보내기. (조직·프로젝트·고객·태그·프로바이더 예산은 2026-11-27~28 에 제외에서 뺐고 모두 구현했다. 조직 관리자 역할은 만들지 않는다.)
가장 큰 구현 덩어리는 스트리밍 안정성(끊김 과금, 첫 청크 버퍼링, keepalive, 취소). litellm 은 이 로직이 `common_request_processing.py` 4830줄 안에 있다.

## 13. 아직 정하지 못한 것

(지금 남은 항목 없음)

정한 것: **CI·린트는 `check.sh` 하나**다(배포 서버와 같다). gofmt · `go vet` · `go test`(모듈 경계 테스트 포함) · govulncheck · 다른 OS vet · 재현 가능한 빌드 · 하네스 훅 테스트. 별도 린터(golangci-lint 등)는 들이지 않는다. 이전 저장소 규칙 중 제품 원칙(`docs/legacy/gateway-rules/product.md`)은 이어 가고 fork·upstream 규칙은 버린다

litellm 과 같게 하기로 정리한 것(1장 원칙):
- 내용 필터(`litellm_content_filter`)가 막으면 litellm 처럼 **HTTP 400**(`error.message` = "Content blocked: …", `provider_specific_fields` 에 패턴·가드레일 이름). 조사 문서의 "200 + `finish_reason=content_filter`" 는 litellm 의 passthrough 모드에서만 나오는 동작이라 따르지 않는다(2026-11-28 확인)
- `/v1/models` 의 응답 형식과 클라이언트별 변형은 litellm 과 같게 한다
- 요청·응답 본문 저장은 기본으로 끄고 설정으로 켤 수 있게 한다(구현함 2026-11-30: litellm 과 같은 `store_prompts_in_spend_logs` 스위치를 대시보드 Logging Settings 에서 켠다. 저장하는 것은 가드레일이 가린 뒤의 요청과 클라이언트가 받은 응답이다)
- Redis 장애 시: 기본은 인스턴스 자기 메모리 카운터로 이어서 처리하고 경고 로그를 남긴다. 설정(`fail_closed_rate_limit_enforcement` 와 같은 뜻)을 켜면 요청을 거부한다. Redis 호출은 서킷 브레이커로 감싼다(litellm `parallel_request_limiter_v3.py`, `dual_cache.py`)

## 14. 이전 저장소(`../gateway`, Python 쪽)에 별도로 남는 일

새 게이트웨이 전환과 무관하게, 전환이 끝나기 전까지 운영 중이라면: 기본 외부 호출 6곳(가격표·블로그 RSS·릴리스 확인 등)을 끄는 설정, `LITELLM_LOG` 기본 DEBUG, `ui/Dockerfile` 의 nginx 1.31.5 패치(공지 영향 범위 1.31.0~1.31.8).
