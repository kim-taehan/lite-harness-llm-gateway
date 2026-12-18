-- 비밀번호를 바꾼 시각(auth 소유). 이 시각보다 먼저 발급된 로그인 키(데스크탑 포함)는 거부한다.
-- 대시보드 로그아웃(ui_sessions_revoked_at)과 따로 둔다. 로그아웃이 데스크탑 키까지 끊으면 안 되기 때문이다
ALTER TABLE app_user ADD COLUMN password_changed_at timestamptz;
