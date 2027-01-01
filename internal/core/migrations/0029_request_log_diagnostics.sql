-- 실패·취소한 요청이 어디서 멈췄는지(limits 소유). 본문은 담지 않는다: 시각(ms)·이벤트 수·업스트림 요청 ID 뿐이다.
-- 성공한 요청은 NULL 이라 행이 커지지 않는다
ALTER TABLE request_log ADD COLUMN diagnostics jsonb;
