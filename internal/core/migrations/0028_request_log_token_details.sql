-- 입력·출력 토큰의 내역(limits 소유). 모두 prompt_tokens·completion_tokens 에 이미 들어 있는 수다.
-- 기본값이 상수라 표를 다시 쓰지 않는다. 이전 기록은 내역을 몰라 0 이다
ALTER TABLE request_log
    ADD COLUMN cache_read_tokens integer NOT NULL DEFAULT 0,
    ADD COLUMN cache_creation_tokens integer NOT NULL DEFAULT 0,
    ADD COLUMN reasoning_tokens integer NOT NULL DEFAULT 0;

-- 캐시에서 읽은 입력 토큰의 단가(inference 소유). NULL 이면 입력 단가를 쓴다
ALTER TABLE model_deployment ADD COLUMN cache_read_input_token_cost numeric;
