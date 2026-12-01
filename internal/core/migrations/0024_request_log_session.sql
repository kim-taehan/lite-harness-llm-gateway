-- 요청이 속한 대화(세션) id(limits 소유). litellm SpendLogs.session_id 와 같은 뜻이고 요청 헤더·본문에서 꺼낸다(inference/session.go).
-- litellm 은 세션이 없으면 요청마다 새 uuid 를 넣지만 우리는 NULL 로 두고, 조회할 때 request_id 를 세션 키로 쓴다(결과는 같다).
-- 로그 화면의 세션 서랍은 session_id 로 정확히 찾고 시간순으로 읽는다
ALTER TABLE request_log ADD COLUMN session_id text;

CREATE INDEX request_log_session_idx ON request_log (session_id, created_at) WHERE session_id IS NOT NULL;
