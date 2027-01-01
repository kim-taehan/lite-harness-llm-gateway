# 재시도·쿨다운·모델 폴백

배포(Ollama 서버)가 죽거나 바쁠 때 요청을 실패로 끝내지 않고, 같은 모델의 다른 배포나 미리 정한 다른 모델로 넘긴다. litellm 라우터(`router.py`, `router_utils/cooldown_handlers.py`)와 같은 규칙이고, 다른 점은 아래 "litellm 과 다른 점"에 모았다.

## 요청 하나가 거치는 순서

1. 부른 모델의 배포 가운데 **쿨다운이 아닌 것**을 고른다. 배포에 `order` 가 있으면 가장 작은 order 의 배포만, 그 안에서는 라우팅 전략(아래)으로 고른다.
2. 실패하면 오류를 보고 정한다.
   - 408·409·429·5xx·연결 실패: 같은 모델로 **다시 보낸다**(`num_retries` 번까지). 이 요청에서 아직 보내지 않은 배포를 먼저 쓴다.
   - 401·403: 배포가 둘 이상이면 다시 보내고, 하나면 폴백 모델로 넘어간다.
   - 402·404: 다시 보내지 않고 폴백 모델로 넘어간다.
   - 그 밖의 4xx(400·422 등, 잘못된 요청): 다시 보내지도 폴백하지도 않고 그 오류를 돌려준다.
3. 다시 보내기 전의 기다림: 배포가 둘 이상이면 바로 보낸다. 하나뿐이면 업스트림의 `Retry-After`(60초 이하), 없으면 0.5초에서 두 배씩 최대 8초를 기다리고, `retry_after` 설정보다 짧게 기다리지 않는다.
4. 재시도까지 실패하면 `fallbacks` 에 적은 모델로 같은 순서를 밟는다(최대 5개 모델). 그 모델의 줄이 없으면 `"*"` 줄을 쓴다.
5. 모두 실패하면 마지막 실패를 돌려준다. 업스트림이 오류로 답했으면 그 본문 그대로, 연결하지 못했으면 503, 배포가 모두 쿨다운이면 429(`No deployments available for selected model, Try again in N seconds. …`, `retry-after` 헤더)다.

응답에는 `x-litellm-attempted-retries`·`x-litellm-attempted-fallbacks` 헤더가 늘 붙는다(litellm 과 같은 이름). 가드레일이 막은 요청과 클라이언트가 끊은 요청은 다시 보내지 않는다.

**스트림**은 업스트림이 성공 상태로 답하기 전(첫 조각 전)의 실패만 다시 보낸다. 글이 나가기 시작한 뒤 끊기면 오류 이벤트를 보내고 끝낸다(litellm 의 이어쓰기는 기본 꺼짐이고 우리는 만들지 않았다). 성공 상태로 시작한 뒤 본문 안에서 오류를 보내는 경우도 다시 보내지 않는다(litellm 은 첫 조각을 읽어 본다).

## 라우팅 전략

한 모델에 배포가 여럿일 때 이번 요청을 보낼 배포를 고르는 규칙이다(`routing_strategy`, litellm 과 같은 이름).

| 전략 | 고르는 법 |
|---|---|
| `simple-shuffle`(기본) | weight 비율로 무작위 |
| `least-busy` | 진행 중인 요청이 가장 적은 배포. 같으면 목록 앞의 배포이고 weight 는 보지 않는다(litellm `least_busy.py` 와 같다) |

- **진행 중**은 업스트림에 보낸 때부터 응답을 다 보내거나(스트림이면 끝까지) 실패·끊김까지다. 모델과 배포마다 센다.
- `GATEWAY_COUNTER_STORE=redis` 면 인스턴스들이 Redis 에서 함께 센다. Redis 장애 동안은 각 인스턴스가 자기 것만 센다(litellm 도 같다).
- 표시마다 1시간 임대가 있어, 반납 없이 인스턴스가 죽어도 1시간 뒤에는 저절로 지워진다(litellm 의 카운터 TTL 3600초와 같은 길이).
- litellm 의 `latency-based-routing`·`usage-based-routing(-v2)`·`cost-based-routing`·`lar1`, 라우팅 그룹, 키·팀별 전략은 만들지 않았다. 고르면 501 이다.

## 쿨다운

실패한 배포를 `cooldown_time`(기본 5초) 동안 후보에서 뺀다. 빼는 조건은 다음과 같다.

- 연결 실패(서버가 꺼짐·응답 헤더를 못 받음), 429, 401·402·404·408: 바로 뺀다.
- 그 밖의 실패(5xx 등): 그 배포의 이번 1분 요청이 5건 이상이고 실패가 50% 를 넘으면 뺀다.
- `allowed_fails` 를 정했으면(3 이 아닌 값) 실패율 대신 "이번 1분 실패 수가 이 값보다 많으면" 뺀다.
- **배포가 하나뿐인 모델은 빼지 않는다.** 빼면 그 모델이 통째로 안 되기 때문이다.

들어간 횟수는 `/metrics` 의 `gateway_deployment_cooldowns_total{model}` 로, 재시도·폴백이 흡수한 실패는 `gateway_upstream_failures_total{recovered="true"}` 로 본다.

상태는 인스턴스마다 메모리에 둔다. 여러 대이면 각 인스턴스가 한 번씩 실패를 겪은 뒤에 빠진다(재기동하면 비워진다).

## 설정(대시보드 Router Settings)

**Settings → Router Settings** 화면에서 정한다. 관리자만 바꾸고, 바꾸면 감사 기록(`LiteLLM_Config`, 대상 `router_settings`)에 이전 값과 함께 남는다. 바꾼 인스턴스는 바로, 다른 인스턴스는 30초 안에 반영된다.

| 칸 | 기본값 | 뜻 |
|---|---|---|
| `routing_strategy` | `simple-shuffle` | 배포 고르기: `simple-shuffle` 또는 `least-busy`(위 "라우팅 전략") |
| `num_retries` | 2 | 모델마다 다시 보내는 횟수(0~10) |
| `retry_after` | 0 | 배포가 하나뿐일 때 다시 보내기 전에 최소로 기다리는 초(0~60) |
| `allowed_fails` | 3(= 실패율 규칙) | 1분 동안 허용하는 실패 수. 3 이 아니면 실패율 규칙 대신 쓴다 |
| `cooldown_time` | 5 | 쿨다운 초. 0 은 기본값 |
| `fallbacks` | 없음 | `[{"모델": ["폴백1", "폴백2"]}, {"*": ["모든 모델의 폴백"]}]`. Fallbacks 탭에서 정한다 |

API 는 litellm 과 같다: 값은 `GET /get/config/callbacks` 의 `router_settings`, 칸 설명과 출처는 `GET /router/settings`, 저장은 `POST /config/update` `{"router_settings": {...}}`. 저장할 때 `null` 인 칸은 기본값으로 되돌린다. 라우팅 전략은 `simple-shuffle`·`least-busy` 만 있고, 다른 전략·`timeout`·`retry_policy`·`context_window_fallbacks` 같은 칸에 값을 넣어 저장하면 501 로 거절하고 아무것도 바꾸지 않는다.

배포의 `order` 는 모델 추가·편집 화면의 LiteLLM Params 에 `"order": 1` 처럼 넣는다(작을수록 먼저). order 가 있는 배포가 하나라도 있으면, 가장 작은 order 의 배포가 모두 실패하거나 쿨다운일 때만 다음 order 로 간다. order 가 없는 배포는 order 가 있는 배포가 모두 실패했거나 쿨다운일 때만 쓴다(litellm 은 order 를 따라 넘어갈 때 order 없는 배포를 고르지 않는다).

## 요청 단위

- `"disable_fallbacks": true`: 이 요청은 폴백 모델로 넘어가지 않는다(재시도는 한다).
- `"mock_testing_fallbacks": true`: 부른 모델을 부르지 않고 일부러 실패시켜 폴백을 시험한다. 대시보드 Playground 의 폴백 시험이 이것을 쓴다. 폴백이 없으면 `This is a mock exception for model=…` 500 이다.

두 칸은 게이트웨이가 꺼내 쓰고 업스트림에는 보내지 않는다.

## 한도와 기록

- 한도(키의 허용 모델, 모델별 예산·RPM 등)는 **부른 모델 기준으로 요청이 들어올 때 한 번** 본다. 폴백은 관리자가 정한 것이라, 키가 폴백 모델을 쓸 권한이 없어도 넘어간다.
- 사용량 기록(`request_log`)과 응답 본문의 `model` 은 **실제로 처리한 모델**이다. 폴백했으면 폴백 모델 이름이 남고, 사용액은 그 모델 기준으로 쌓인다(키·팀 사용액, 그 모델에 정한 모델별 예산).
- 실패한 시도의 토큰은 세지 않는다. 마지막으로 성공한 응답의 토큰만 남는다.
- RPM 은 요청 하나에 한 번만 센다(재시도로 늘지 않는다).

## litellm 과 다른 점

- **연결 실패도 바로 쿨다운한다.** litellm 은 연결 오류로는 배포를 빼지 않아 꺼진 서버로 매번 먼저 가서 연결 타임아웃(5초)을 기다릴 수 있다. 폐쇄망에서 가장 흔한 장애라 뺀다.
- **잘못된 요청(400·422 등)은 폴백하지 않는다.** litellm 은 지원하지 않는 파라미터 오류만 빼고 폴백한다. 같은 요청이라 다른 모델도 같은 이유로 실패한다.
- 기다림에 무작위 흔들림을 넣지 않는다(litellm 은 최대 25%).
- `num_retries` 는 10 까지만 받는다(litellm 은 상한이 없다).
- 요청 본문의 `fallbacks: [...]`, 키·팀별 router_settings, Budget Fallbacks, 컨텍스트 초과 폴백, 예외별 재시도 정책, 헬스체크 결과로 고르기는 아직 없다.
