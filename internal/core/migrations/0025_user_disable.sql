-- 계정 정지와 지운 사용자 기록(auth 소유, SEC-05).
-- disabled_at 이 있으면 정지한 계정이다. 가상 키·로그인 키·JWT 어느 길로 와도 요청마다 막는다(NULL 이면 정상)
ALTER TABLE app_user ADD COLUMN disabled_at timestamptz;

-- 관리자가 지운 사용자. 아직 유효한 SSO 토큰(JWT·SSO 콜백)이 계정을 다시 만들지 못하게 남긴다.
-- 관리자가 같은 user_id 로 다시 만들면(/user/new, 팀원 추가) 이 행을 지운다
CREATE TABLE deleted_user (
    user_id     text PRIMARY KEY,
    sso_user_id text,
    deleted_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX deleted_user_sso_idx ON deleted_user (sso_user_id) WHERE sso_user_id IS NOT NULL;
