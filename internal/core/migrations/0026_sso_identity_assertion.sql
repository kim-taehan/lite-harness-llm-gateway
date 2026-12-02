-- SSO 로그인 때 IdP 가 준 id_token·refresh_token(auth 소유). litellm LiteLLM_SSOIdentityAssertion 과 같은 모양이다.
-- 값은 마스터 키에서 파생한 키로 봉해 둔다. 사용자당 한 행이고 마지막 로그인이 덮어쓴다.
-- 앱이 POST /gateway/sso/idp_token 으로 IdP access token 을 받아 갈 때 refresh_token 을 쓴다(GATEWAY_SSO_KEEP_IDP_TOKEN)
CREATE TABLE sso_identity_assertion (
    user_id           text PRIMARY KEY REFERENCES app_user (user_id) ON DELETE CASCADE,
    assertion_sealed  bytea NOT NULL,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now()
);
