# 월 지출 보고서(부서별 청구) 설계

> 2026-12-14 사용자 결정: 유료 망(OpenAI 호환 API, 사내 과금 LLM 플랫폼)을 붙일 수 있어 litellm 의 지출 보고서·예산 객체·캐시·콜백·알림을 차례로 만든다. 첫 단계가 이 문서의 지출 보고서다.
> 용도는 **부서별 월 청구**, 청구 단위는 **팀**, 통화는 **원화로 통일**, 월 경계는 **한국 시간**, 화면은 **활동 메뉴의 탭**이다.

## 1. 목표와 범위

관리자가 한 달 동안 팀(부서)마다 쓴 금액을 보고, 팀 → 사람 → 모델로 파고들고, CSV 로 내려받아 청구에 쓴다.

- 금액은 지금도 요청마다 `request_log.cost` 에 남는다(배포에 넣은 단가 × 토큰). 이 문서는 그것을 **보여 주는 일**만 한다. 비용 계산 규칙은 바꾸지 않는다.
- 하지 않는 것: 청구서 마감·잠금, 환율 환산, 조직·프로젝트별 청구, 일반 사용자용 내 비용 화면, litellm `/global/spend/*` 채우기.

### litellm 과 다른 점

litellm 의 `/global/spend/report` 는 유료 기능이고(`spend_management_endpoints.py`, premium 검사), **UTC 하루** 단위로 팀 → 키·모델 금액을 준다. 월 마감에 쓰려면 날짜 경계가 맞지 않고 사람별 세부가 없다. 그래서 litellm 모양 API 를 채우지 않고 관리 화면 전용 API 를 하나 더한다(`/gateway/today` 와 같은 성격, webui 설계 1장 "꼭 필요한 데이터가 API 에 없을 때만 더한다"). 데스크탑 앱·CLI 가 쓰는 API 는 바뀌지 않는다.

## 2. API: `GET /gateway/spend/monthly`

| 쿼리 | 뜻 |
|---|---|
| `month` | `YYYY-MM`. 없으면 이번 달(한국 시간). 형식이 틀리면 400 |
| `format` | `csv` 면 CSV, 없으면 JSON |

- **권한**: 라우트는 `handlerDecide`, 핸들러가 `CanViewAll()`(proxy_admin·proxy_admin_viewer)이 아니면 403. 읽기만 한다.
- **범위**: `request_log.created_at` 이 한국 시간(`Asia/Seoul`, 고정 +09:00) 그달 1일 00:00 이상, 다음 달 1일 00:00 미만. 실행 파일에 시간대 DB 가 없을 수 있으므로(scratch 이미지) 위치 이름이 아니라 고정 오프셋으로 자른다.
- **묶기**: 요청 당시 기록된 `team_id`·`user_id`·`model`. 사람이 다음 달에 팀을 옮겨도 지난달 청구는 바뀌지 않는다. `team_id` 가 없으면 "팀 없음" 한 묶음(`team_id: null`).
- **상태**: 성공·실패·끊김을 모두 센다. 실패·끊김도 비용이 남은 만큼 청구된다(지금 기록 규칙 그대로).
- **쿼리**: `GROUP BY team_id, user_id, model` 한 번. 팀 이름(`team_alias`)과 사람 이메일은 표를 붙여 읽는다. 지워진 팀·사람은 id 만 낸다.

JSON 응답:

```json
{
  "month": "2026-12",
  "start": "2026-11-30T15:00:00Z",
  "end": "2026-12-31T15:00:00Z",
  "total": {"spend": 0, "requests": 0, "prompt_tokens": 0, "completion_tokens": 0},
  "previous_total_spend": 0,
  "teams": [
    {"team_id": "t1", "team_alias": "개발1팀", "spend": 0, "requests": 0, "prompt_tokens": 0, "completion_tokens": 0,
     "users": [
       {"user_id": "u1", "user_email": "a@x", "spend": 0, "requests": 0, "prompt_tokens": 0, "completion_tokens": 0,
        "models": [{"model": "gpt-4o", "spend": 0, "requests": 0, "prompt_tokens": 0, "completion_tokens": 0}]}
     ]}
  ]
}
```

- 팀·사람·모델은 금액이 큰 순, 같으면 id 순.
- `previous_total_spend` 는 지난달 총액(증감 표시용). 쿼리 한 번 더.

CSV(`format=csv`): `Content-Disposition: attachment; filename="spend-2026-12.csv"`, UTF-8 BOM(엑셀 한글). 열은 `month,team_id,team_alias,user_id,user_email,model,requests,prompt_tokens,completion_tokens,spend`, 가장 잘게 나눈 줄(팀·사람·모델)만 낸다. 금액은 소수 6자리까지 그대로(반올림은 청구하는 쪽에서).

코드 위치: `internal/admin/spendreport.go`(핸들러), 집계 쿼리는 `request_log` 를 가진 `limits` 의 저장소에 함수 하나(`MonthlySpend(ctx, start, end)`). 팀 이름·이메일 붙이기는 `today.go` 의 방식을 따른다.

## 3. 화면: 활동 → 비용 탭

`activity.js` 의 탭에 `cost`(관리자만)를 더한다. 화면 파일은 `pages/spend.js`.

- 맨 위: 달 고르기(이전·다음 버튼과 `<input type="month">`), 그달 총액(큰 숫자), 지난달 대비 증감 %, "CSV 내려받기" 버튼.
- 아래: 팀 표(팀, 요청, 토큰, 금액, 총액 대비 %). 줄을 누르면 그 아래에 사람 표가 펼쳐지고, 사람 줄을 누르면 모델 표가 펼쳐진다. 새 API 호출 없이 받은 JSON 으로 그린다.
- 금액이 모두 0 이면 "단가를 넣은 모델이 없어 금액이 0 입니다. 모델 → 편집에서 단가를 넣으세요" 안내.

## 4. 통화 표시(원화)

저장하는 숫자와 API 는 단위 없는 숫자 그대로다. 단가·예산을 원화로 넣으면 원화가 된다. 화면이 붙이는 기호만 설정으로 바꾼다.

- **설정**: `ui_settings` 에 `currency`(`USD`·`KRW`, 기본 `USD`)를 더한다. `GET /get/ui_settings` 는 로그인 전에도 읽히므로 모든 화면이 쓸 수 있고, 바꾸기는 관리자만(`PATCH /update/ui_settings`, 감사 기록). litellm 의 `ui_settings` 스키마에 없는 칸이므로 문서에 적는다. 칸은 `dashboarddata/ui_settings.json` 스키마에 더하고, `USD`·`KRW` 가 아닌 값은 `updateSettings` 에서 `user_role` 처럼 422 로 거절한다.
- **화면**: 규칙 → 설정의 일반 설정에 "통화" 선택 칸.
- **표시**: `ui.js` 에 `formatMoney(n)` 하나. KRW 는 `₩` + 소수 0자리(1원 미만은 소수 2자리), USD 는 `$` + 지금처럼. 지금 `$` 를 직접 붙이는 곳(키 지출·예산, 모델 단가, 팀원 지출, 프로바이더 예산, 비용 탭)을 모두 이것으로 바꾼다.
- **알려 둘 것**: litellm 클라이언트(데스크탑 앱·CLI)는 같은 숫자를 계속 `$` 로 보인다. `docs/webui.md` 에 적는다.

## 5. 오류 처리

- `month` 형식 오류: 400 `{"detail": "month 는 YYYY-MM 이어야 한다"}`.
- 권한 없음: 403(다른 관리 화면 전용 API 와 같은 모양).
- DB 오류: 500, 요청 ctx 를 쿼리까지 넘겨 끊기면 취소된다.

## 6. 테스트

통합 테스트(`internal/app`, 실제 PostgreSQL):

1. 한국 시간 월 경계: 11-30 14:59Z(=12-01 이전)와 11-30 15:00Z(=12-01 00:00 KST) 요청을 넣고 12월에 뒤엣것만 들어간다.
2. 팀 → 사람 → 모델 합계가 맞고, 금액 큰 순이다.
3. 팀 없는 요청은 `team_id: null` 묶음.
4. 같은 사람이 두 팀으로 쓴 요청은 각 팀에 따로 잡힌다(요청 당시 팀).
5. `previous_total_spend` 가 지난달 총액이다.
6. CSV: BOM, 헤더 열, 줄 수, 파일 이름.
7. 권한: internal_user 403, proxy_admin_viewer 200. `month=2026-13` 400.
8. `ui_settings.currency` 저장·읽기, 허용하지 않는 값은 422.

화면은 브라우저로 띄워 비용 탭과 통화 표시를 확인한다.

## 7. 문서

- `docs/webui.md`: 활동 메뉴에 비용 탭, 통화 설정과 litellm 클라이언트의 `$` 표시.
- `GATEWAY_DESIGN.md` 9장 관리 화면 전용 API 목록에 `/gateway/spend/monthly`.
