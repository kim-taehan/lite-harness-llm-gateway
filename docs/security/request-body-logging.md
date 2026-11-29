# 요청·응답 본문 저장

사고 조사·감사를 위해 추론 요청의 본문(질문)과 응답을 DB 에 남긴다. litellm 의 `general_settings.store_prompts_in_spend_logs` 와 같은 스위치이고 **기본은 꺼져 있다.** 켜기 전의 요청은 본문이 없다(나중에 켜도 되살릴 수 없다).

## 켜고 끄기

- 대시보드 **Settings → Admin Settings(관리 설정) → Logging Settings** 의 "Store Prompts in Spend Logs" 를 켜고 Save Settings 를 누른다. API 로는 `POST /config/update` `{"general_settings":{"store_prompts_in_spend_logs":true}}` 다.
- 관리자(`proxy_admin`)만 바꾼다. 읽기 전용 관리자는 값을 볼 수만 있다(`GET /config/list?config_type=general_settings`).
- 바꾸면 감사 기록(`LiteLLM_Config`, 대상 `general_settings`)에 이전 값과 함께 남고, 서버 로그에 누가 바꿨는지 남는다.
- 바꾼 인스턴스에는 바로, 다른 인스턴스에는 30초 안에 반영된다. 설정을 읽지 못하면 마지막 값을 쓰고, 기동 뒤 한 번도 읽지 못했으면 저장하지 않는다(모를 때는 남기지 않는 쪽으로 둔다). 요청 처리는 막지 않는다.
- 같은 카드의 보관 기간·정리 배치 칸(`maximum_spend_logs_*`)은 지원하지 않는다. 값을 넣고 저장하면 501 로 거절하고 아무것도 바꾸지 않는다. 요청 기록 보관 기간은 90일로 고정이다(설계 3.3).

## 남기는 것

대시보드 **Logs** 에서 요청을 열면(`GET /spend/logs/ui/{request_id}`) 세 칸이 보인다.

| 칸 | 내용 |
|---|---|
| `proxy_server_request` | 요청 본문. **가드레일이 가린 뒤 업스트림에 보낸 모습**이다(주민번호를 가리는 규칙이 있으면 가려진 채 남는다). 모델 이름은 클라이언트가 부른 이름이고, 게이트웨이가 넣는 칸(`stream_options.include_usage`)은 넣기 전 모습이다. 본문 맨 위의 `api_key`·`*_api_key`·`authorization`·`extra_headers`·이름에 `secret`·`password` 가 든 칸은 뺀다. 헤더(`Authorization` 등)는 남기지 않는다 |
| `messages` | 요청의 `messages`(Chat Completions), 없으면 `input`(Responses·Embeddings) |
| `response` | **클라이언트가 받은 응답.** 가드레일이 가렸으면 가려진 글, 막았으면 막았다는 오류만 남는다(막힌 내용은 남기지 않는다). 업스트림 오류는 그 오류 본문이다. 스트림은 조각을 이어 붙여 스트림이 아닌 응답 모양(`chat.completion`, 내용·생각 과정·도구 호출·usage)으로 남긴다. Responses 스트림은 마지막 `response.completed` 의 응답이고, 그 전에 끊기면 받은 글까지만 `status: incomplete` 로 남긴다. 임베딩 벡터는 개수만 남긴다 |

- **문자열은 2048자까지.** 더 긴 글은 litellm 과 같이 앞 35%·뒤 65% 를 남기고 가운데를 `… (litellm_truncated skipped N chars. …) …` 로 줄인다. 대시보드가 이 표시를 보고 "잘렸다"고 알린다. 스트림도 응답 길이와 상관없이 이만큼만 메모리에 든다.
- 남기는 요청은 사용량 기록(`request_log`)에 남는 요청과 같다: 성공·업스트림 오류·응답 검사에서 막힘·클라이언트가 끊음. 인증·한도·질문 검사에서 거절된 요청은 사용량 기록도 본문도 없다.
- 본문은 사용량 기록과 같은 배치·같은 트랜잭션으로 `request_body` 표에 쓴다. 사용량 기록이 보관 기간(90일)으로 지워지면 본문도 함께 지워진다.

## 볼 수 있는 사람

로그 목록과 같다. 관리자·읽기 전용 관리자는 모든 요청을, 사용자는 자기 키로 보낸 요청만 본다. 다른 사람의 요청을 열면 403 이다. 본문 조회 자체는 감사 기록에 남지 않는다(litellm 과 같다).

## 알고 쓸 것

- **본문에는 사내 문서·개인정보가 그대로 들어간다.** 켜기 전에 고객사의 보관 정책을 확인하고, 형식이 있는 개인정보는 가드레일(MASK)로 가린 뒤 저장되게 한다. 이름·주소처럼 형식이 없는 개인정보는 가려지지 않는다(`docs/security/guardrails.md`).
- DB 가 커진다. 요청마다 문자열 칸당 최대 2048자이지만 대화 기록이 긴 요청은 메시지 수만큼 늘어난다.
- 2048자를 넘는 부분은 어디에도 남지 않는다(litellm 은 외부 로깅으로 원문을 보내는 길이 있지만 우리는 외부 연동이 없다). 한도는 지금 바꿀 수 없다.
- 스트림 응답에는 응답 검사 가드레일이 걸리지 않으므로(`docs/security/guardrails.md`) 저장본도 가려지지 않은 글이다. 클라이언트가 받은 것과 같다.
