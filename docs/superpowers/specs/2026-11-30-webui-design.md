# 자체 관리 화면(webui) 설계

> 2026-11-30 사용자 결정: "화면을 그냥 우리가 만들자 최대한 쉽게", "필요한 것만", "언어는 한글/영어, 디자인은 심플하게".
> 지금까지의 결정(litellm 대시보드를 고치지 않고 모든 화면을 쓴다, 설계 9장)을 대신한다.
> litellm 대시보드는 화면이 40개가 넘고, 그중 다수가 우리 게이트웨이에서 빈 응답이거나 오류를 내기 때문이다.

## 1. 목표와 범위

- 게이트웨이를 운영하고 쓰는 데 필요한 화면만 둔다.
- API 는 새로 만들지 않는다. 지금 있는 litellm 모양 API 만 부른다. 데스크탑 앱·CLI 와 같은 API 라서 권한·검증·감사 기록이 한 곳에만 있다.
- 꼭 필요한 데이터가 API 에 없을 때만 엔드포인트를 더하고, 그 이유를 설계 문서에 적는다.
- 하지 않는 것:
  - 에이전트, MCP, 정책, 벡터 스토어, 프롬프트, 캐시, 라우터 설정 화면
  - 조직·프로젝트·태그·고객 화면. API 는 남기고, 화면은 필요해지면 더한다.

## 2. 구조

```
internal/admin/webui/            go:embed 로 실행 파일에 포함
  index.html                     하나의 페이지. #/home, #/keys … 로 화면을 바꾼다
  app.css                        색·간격 CSS 변수. prefers-color-scheme 로 밝은/어두운 테마
  js/api.js                      fetch 래퍼(아래)
  js/i18n.js, ko.json, en.json   한/영 사전
  js/ui.js                       공통 부품: 표(정렬·검색·페이지), 폼, 모달, 확인창, 알림, 막대그래프(SVG)
  js/pages/*.js                  화면마다 파일 하나. render(root, params) 하나를 내놓는다
```

- **빌드 단계가 없다.** npm·번들러·외부 CDN 을 쓰지 않는다. 브라우저가 ES 모듈을 그대로 읽는다. 폐쇄망이라 모든 파일이 실행 파일 안에 있다.
- 외부 JS 라이브러리를 쓰지 않는다. 그래프는 일별 막대 하나라 SVG 로 직접 그린다.
- `api.js`
  - `token` 쿠키(JWT)의 `key` 를 `Authorization: Bearer` 로 붙인다. litellm 대시보드와 같은 방식이고, 서버 로그인 코드는 바꾸지 않는다.
  - 오류 본문(`error.message`·`detail`)을 꺼내 알림으로 보여 준다.
  - 401 이면 로그인 화면으로 보낸다.
- 서버: `internal/admin/dashboard.go` 의 정적 파일 서빙을 새 폴더에 맞춘다. 모르는 `/ui/*` 경로는 `index.html` 로 돌려준다.

### 옮겨 가는 순서

> 2026-11-30: 1·2 를 마쳤다. 화면은 `/ui` 에 있고 litellm 대시보드는 뺐다(운영 문서 `docs/webui.md`). 3 은 남았다.

1. 만드는 동안 새 화면은 `/ui-next/` 에 둔다. litellm 대시보드는 `/ui` 에 그대로 있다.
2. 모든 화면이 되면 새 화면을 `/ui` 로 옮기고 litellm 대시보드를 뺀다(`build.sh` 의 대시보드 복사, `uiassets`, `docs/dashboard.md` 를 정리한다). 실행 파일이 약 16MB 줄어든다.
3. 대시보드만 쓰던 빈 응답 엔드포인트(`stubs.go`)는 데스크탑 앱·CLI 가 쓰지 않는 것부터 별도 단계로 지운다.

## 3. 화면

역할은 지금 그대로다. 관리자(`proxy_admin`), 읽기 전용 관리자(`proxy_admin_viewer`), 일반 사용자(`internal_user`)로 나눈다. 일반 사용자는 자기 것과 자기 팀만 본다(API 가 이미 거른다). 메뉴는 역할에 따라 숨기고, 막는 일은 API 가 한다.

| 화면 | 보는 사람 | 내용 | 부르는 API |
|---|---|---|---|
| 로그인 | 모두 | 이메일·비밀번호, SSO 버튼(켜져 있을 때), 초대 링크(`#/invite?id=…`)로 비밀번호 정하기, 비밀번호 바꾸기(`password_reset_required` 이면 로그인 직후 강제) | `/v2/login`, `/sso/key/generate`, `/.well-known/litellm-ui-config`, `/onboarding/get_token`, `/onboarding/claim_token`, `/user/password/change` |
| 홈·사용량 | 모두 | 기간(7·30일) 토큰·요청·실패 수, 일별 막대, 모델·팀·사용자별 합계, 내 팀의 남은 한도(일일 토큰·예산) | `/user/daily/activity/aggregated`, `/team/daily/activity/aggregated`, `/user/info`, `/team/info` |
| 키 | 모두(일반은 자기 키) | 목록(별칭·팀·마지막 4자리·만료·차단), 만들기(팀·모델·만료·한도), 만든 직후 한 번만 키 보여 주기, 차단/해제, 다시 만들기, 삭제 | `/key/list`, `/key/generate`, `/key/update`, `/key/block`, `/key/unblock`, `/key/regenerate`, `/key/delete` |
| 팀 | 모두(일반은 자기 팀, 읽기만) | 목록, 만들기·고치기(모델·일일 토큰·RPM·TPM·예산·가드레일), 팀원 추가·역할·삭제, 차단 | `/team/list`, `/team/info`, `/team/new`, `/team/update`, `/team/member_add`, `/team/member_update`, `/team/member_delete`, `/team/block` |
| 사용자 | 관리자 | 목록·검색, 초대(초대 링크 복사), 역할·차단·한도, 삭제 | `/user/list`, `/user/new`, `/invitation/new`, `/user/update`, `/user/delete` |
| 모델 | 관리자(일반은 목록만) | 목록(이름·업스트림·상태·컨텍스트), 추가·고치기(api_base·키·최대 토큰·단가·추론·비전), 일시정지, 연결 시험, 삭제 | `/v2/model/info`, `/model/new`, `/model/{id}/update`, `/model/delete`, `/health/test_connection` |
| 로그 | 모두(일반은 자기 요청) | 시각·사용자·팀·모델·상태·토큰·지연 표, 기간·상태·모델로 거르기, 한 건 펼치면 오류 사유 | `/spend/logs/ui`, `/spend/logs/ui/{request_id}` |
| 가드레일 | 관리자 | 목록, 만들기·고치기(기본 패턴 고르기, 직접 쓴 정규식, 금지어, BLOCK/MASK, 기본 적용 여부), 삭제 | `/v2/guardrails/list`, `/guardrails`, `/guardrails/{id}` |
| 채팅 시험 | 모두 | 모델 고르기, 시스템 프롬프트, 스트리밍 답, 가드레일 지정, 한도·차단 오류를 그대로 보여 주기 | `/v1/models`, `/v1/chat/completions` |

- 이미 나간 litellm 모양 초대 링크(`/ui?invitation_id=…`)도 받는다. 이 링크는 초대 화면으로 넘긴다.
- 오른쪽 위: 언어(한/영), 계정(이메일·역할·로그아웃 `/session/logout`).
- 키 값처럼 다시 볼 수 없는 비밀은 만든 직후 모달에 한 번만 보여 주고 복사 버튼을 둔다. 화면에 다시 나오지 않는다.

## 4. 언어와 디자인

- **한/영**: 화면 문구는 모두 `ko.json`·`en.json` 의 키로 쓴다. 기본은 브라우저 언어(`ko*` 면 한국어, 아니면 영어)이고, 고른 언어는 `localStorage` 에 둔다. 두 사전의 키 목록이 같은지 시험한다.
  - API 오류 원문은 번역하지 않고 그대로 보여 준다. 예산 초과, 일일 토큰, 가드레일 차단처럼 자주 나오는 오류만 `error.type` 으로 문구를 고르고 원문을 함께 둔다. 데스크탑 앱과 같은 규칙이다.
- **디자인**: 왼쪽 메뉴와 본문 하나, 표 중심으로 간다. 색은 회색 계열 하나에 강조색 하나다. 시스템 글꼴을 쓰고 아이콘은 최소로 한다(인라인 SVG 몇 개). 어두운 테마는 CSS 변수만 바꾼다.
  - 폭이 좁으면 메뉴를 접는다. 휴대폰까지 맞추지는 않고, 노트북 화면 기준이다.

## 5. 오류·보안

- 토큰은 지금처럼 `token` 쿠키에 둔다. 대시보드가 JS 로 읽으므로 HttpOnly 가 아니다. 이 점은 litellm 과 같다.
- 사용자가 입력한 값은 `textContent` 로만 넣는다. `innerHTML` 에 사용자 데이터를 넣지 않는다(XSS). 이 규칙은 공통 부품이 지키게 한다.
- 지우기·차단·키 다시 만들기는 확인창을 거친다.
- 화면이 권한을 숨겨도 막는 일은 API 가 한다. 화면은 권한 검사를 하지 않는다.

## 6. 시험

- Go 시험:
  - `/ui/` 가 `index.html`·정적 파일을 내주는지, 모르는 경로가 `index.html` 로 가는지
  - `ko.json`·`en.json` 의 키 목록이 같은지
  - `js/` 안에 `innerHTML` 과 사용자 데이터 대입이 없는지(간단한 문자열 검사)
- 화면별로 쓰는 API 는 이미 Go 시험이 있다. 화면 쪽에는 브라우저 자동 시험을 두지 않고, 만들 때 로컬 게이트웨이에서 화면마다 직접 눌러 확인한다(체크리스트를 PR 에 적는다).

## 7. 만드는 순서

1. 뼈대: 서빙, `api.js`, `i18n`, `ui.js`, 로그인, 메뉴, 로그아웃
2. 키 → 팀 → 사용자
3. 모델 → 로그 → 가드레일 → 채팅 시험 → 홈·사용량
4. `/ui` 로 바꾸고 litellm 대시보드 빼기(개발 서버에 배포해 확인)
