# llm-gateway

폐쇄망용 LLM 게이트웨이. litellm 프록시를 대체한다. **Go 단일 실행 파일**이라 대상 서버에 런타임을 설치하지 않아도 된다.
설계: [GATEWAY_DESIGN.md](GATEWAY_DESIGN.md) · 작업 규칙: [CLAUDE.md](CLAUDE.md)

## 만들기·점검

```
./build.sh          # dist/ 에 linux amd64·arm64, darwin arm64·amd64 + SHA256SUMS
./build.sh check    # 같은 소스를 두 번 빌드해 해시가 같은지 (재현 가능한 빌드)
./check.sh          # 서식 · vet · 테스트(모듈 경계 포함) · govulncheck · 다른 OS vet · 재현 빌드 · 훅 테스트
```

## 띄우기

```
GATEWAY_MASTER_KEY=sk-... GATEWAY_DATABASE_URL=postgres://user:pass@db:5432/gateway ./llm-gateway-linux-amd64
```

| 환경 변수 | 기본값 | 뜻 |
|---|---|---|
| `GATEWAY_MASTER_KEY` | 없음(필수) | 관리자 키. 없으면 기동하지 않는다 |
| `GATEWAY_DATABASE_URL` | 없음(필수) | PostgreSQL. 기동 때 마이그레이션을 적용한다(여러 대가 동시에 떠도 한 대만) |
| `GATEWAY_LISTEN` | `:4000` | 수신 주소(litellm 기본 포트) |
| `GATEWAY_LOGIN_METHODS` | 비면 `password`(`GATEWAY_SSO_ISSUER` 가 있으면 `sso,password`) | 로그인 방식: `password`(litellm 자체 로그인), `sso`(Keycloak), `sso,password`. `sso` 를 고르면 `GATEWAY_SSO_ISSUER`·`GATEWAY_SSO_CLIENT_ID`·`GATEWAY_SSO_CLIENT_SECRET`·`GATEWAY_PUBLIC_URL` 이 필요하다 |
| `GATEWAY_SSO_KEEP_IDP_TOKEN` | 없음 | `true` 면 SSO 로그인 때 IdP 의 id_token·refresh_token 을 봉해 DB 에 두고, 앱이 로그인 키로 `POST /gateway/sso/idp_token` 을 부르면 IdP access token 을 새로 받아 준다(앱·플러그인이 사내 API 를 부를 때). `sso_reauth_required` 를 받으면 앱이 `GET /gateway/sso/idp_reauth` 를 브라우저로 열어 로그인 키는 그대로 두고 토큰만 다시 받는다. 켜면 SSO 로그인 때 `offline_access` 도 청한다(IdP 가 허용해야 한다). 로그인 방식에 `sso` 가 있어야 한다. 마스터 키를 바꾸면 보관한 값은 못 풀고 다음 SSO 로그인 때 새로 저장된다 |
| `GATEWAY_COUNTER_STORE` | `memory` | 한도 카운터 저장소. 게이트웨이를 여러 대 띄울 때는 `redis` |
| `GATEWAY_REDIS_URL` | 없음 | `redis` 일 때 필수. `redis://[:비밀번호@]호스트:6379/0`(TLS 는 `rediss://`). 기동 때 연결을 확인한다 |
| `GATEWAY_LIMITS_FAIL_CLOSED` | 없음 | `true` 면 Redis 장애 동안 RPM·TPM·TPD·동시성 한도가 걸린 요청을 503 으로 거부한다(예산만 있거나 한도 없는 요청은 통과). 기본은 메모리 카운터로 이어서 처리한다. `redis` 저장소에서만 쓸 수 있다 |
| `GATEWAY_TLS_CERT_FILE`, `GATEWAY_TLS_KEY_FILE` | 없음 | 둘 다 있으면 게이트웨이가 TLS 를 직접 종단한다(TLS 1.2 이상, HSTS, 파일이 바뀌면 재기동 없이 다시 읽음). 하나만 있으면 기동하지 않는다. 비우면 평문이고 앞단이 종단해야 한다. [docs/security/tls.md](docs/security/tls.md) |
| `GATEWAY_AUDIT_RETENTION_DAYS` | `365` | 감사 기록(`audit_log`) 보관 일수. 지난 기록은 하루마다 지우고, 지운 사실은 감사 기록 한 줄(`retention_purged`)로 남는다. `0` 이면 영구 보관(테이블이 계속 커지므로 기동 로그에 경고). 정수가 아니거나 음수면 기동하지 않는다. 사용량 기록은 90일 고정이다 |
| `GATEWAY_DRAIN_TIMEOUT_SECONDS` | `60` | 정상 종료(`SIGTERM`) 때 진행 중인 요청을 기다리는 초. 넘으면 남은 요청을 취소하고 그때까지의 사용량을 기록한다. 긴 스트림이 배포 때 잘리면 늘린다. 컨테이너의 강제 종료 시간(compose `GATEWAY_STOP_GRACE_PERIOD`, k8s `terminationGracePeriodSeconds`)은 이보다 15초 이상 길어야 한다. 1 이상의 정수가 아니면 기동 거부 |
| `GATEWAY_ALLOWED_IPS_DISABLE` | 없음 | `true` 면 대시보드에서 정한 IP 허용 목록을 무시한다(목록에서 자기 IP 를 빼고 저장해 잠겼을 때의 비상 해제. 기동 로그에 경고) |
| `GATEWAY_TRUSTED_PROXIES` | 없음 | 앞단 프록시(nginx 등)의 IP·CIDR, 쉼표로 구분. 앞단 뒤에서 로그인 시도 제한이 사용자별로 걸리게 `X-Forwarded-For` 를 믿는다. 게이트웨이를 직접 열면 비워 둔다 |

로컬에서 SSO 를 시험하려면 `docker compose -f dev/compose.yaml up -d` 로 시험용 Keycloak 을 띄운다. 게이트웨이 환경 변수와 로그인 계정은 그 파일 머리에 있다(값은 모두 시험용).

`SIGTERM` 을 받으면 liveness 를 503 으로 내리고, 진행 중인 요청을 최대 60초(`GATEWAY_DRAIN_TIMEOUT_SECONDS`) 기다린 뒤 끝난다.

## 코드 구조

의존은 한 방향이다: `cmd` → `app` → `admin` → `inference` → `auth` · `limits` → `core`. 모두 `internal/` 안이고, 방향은 `internal/app/architecture_test.go` 가 검사한다.

| 패키지 | 책임 |
|---|---|
| `cmd/llm-gateway` | 진입점 — `app.Run` 만 부른다 |
| `internal/app` | 조립: 설정, 모듈 라우트를 권한 검사로 감싸 등록, CORS·TLS·`/metrics`, 기동·정상 종료 |
| `internal/admin` | litellm 모양 관리 API(키·팀·사용자·조직·프로젝트·모델·가드레일·사용량·감사 기록 등)와 관리 화면(`webui/`, [docs/webui.md](docs/webui.md)), 빈 응답 라우트(`stubs.go`). auth 와 limits 값을 합쳐 응답을 조립한다. 자기 테이블은 `audit_log` 하나 |
| `internal/auth` | 신원: 키 검증(캐시), 마스터 키·비밀번호 로그인, Keycloak SSO·JWT, 그룹 매핑, IP 허용 목록, 라우트 권한 검사(`Guard`), 키·사용자·팀·조직·프로젝트·초대 |
| `internal/inference` | 추론: `/v1/*` 라우트, 모델 배포 선택·failover·쿨다운, SSE 중계·keepalive, 가드레일, 요청·응답 본문 캡처 |
| `internal/limits` | 한도: 예산·RPM·TPM·TPD·동시성 검사(`limit_policy`), 카운터(메모리·Redis), 사용량 기록(`request_log`)·조회, 예산 리셋·기록 보관 기한 |
| `internal/core` | 바탕: 라우트 권한 선언(`Route`·`Access`·`Role`), litellm 모양 오류, 헬스, DB(트랜잭션을 ctx 로), 마이그레이션(`migrations/*.sql` 를 실행 파일에 넣는다) |
| `internal/core/dbtest` | 시험 도우미: 실제 PostgreSQL(docker 또는 `GATEWAY_TEST_DATABASE_URL`)에 시험마다 새 DB |

시험은 실제 PostgreSQL 에서 돈다. Docker 가 있으면 `postgres:16-alpine` 을 알아서 띄우고, 없으면 `GATEWAY_TEST_DATABASE_URL` 을 준다.
