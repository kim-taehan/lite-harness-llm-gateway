-- 요청·응답 본문(limits 소유). 대시보드 Logging Settings 의 store_prompts_in_spend_logs 를 켰을 때만 쌓인다(기본 꺼짐).
-- litellm 은 SpendLogs 의 messages·response·proxy_server_request 칸에 두지만, 집계가 읽는 request_log 를 무겁게 하지 않으려고 표를 나눈다.
-- 같은 요청의 기록이므로 보관 기간 삭제로 request_log 행이 지워지면 함께 지워진다
CREATE TABLE request_body (
    request_id           text  PRIMARY KEY REFERENCES request_log (request_id) ON DELETE CASCADE,
    messages             jsonb NOT NULL,
    response             jsonb NOT NULL,
    proxy_server_request jsonb NOT NULL
);
