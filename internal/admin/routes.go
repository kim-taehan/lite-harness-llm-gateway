package admin

import (
	"log/slog"
	"net/http"
	"slices"
	"time"

	"llm-gateway/internal/auth"
	"llm-gateway/internal/core"
	"llm-gateway/internal/inference"
	"llm-gateway/internal/limits"
)

// Handlers 는 관리 API 핸들러다
type Handlers struct {
	base
	teamAccess // teams·users 와 팀 권한 판정
	db         *core.DB
	keys       *auth.Keys
	limits     *limits.Policies
	projects   *auth.Projects // 키의 프로젝트가 팀과 맞는지 본다
	settings   *core.Settings
	audit      *auditLog
	denials    *deniedThrottle // 핸들러 안에서 거절한 요청을 같은 간격에 한 번만 남긴다
	platform   *platformHandlers
	directory  *directoryHandlers
	reports    *reportHandlers
}

// reportHandlers 는 사용량·요청 기록·비용 화면이다. 읽기만 하고, 팀 단위로 볼 수 있는지는 teamAccess 로 판정한다
type reportHandlers struct {
	base
	teamAccess
	usage       *limits.UsageQuery
	keys        *auth.Keys
	limits      *limits.Policies
	deployments *inference.Deployments
}

// directoryHandlers 는 조직·프로젝트·고객·태그 화면이다. 팀·사용자는 읽기만 한다
type directoryHandlers struct {
	base
	db     *core.DB
	teams  *auth.Teams
	users  *auth.Users
	limits *limits.Policies
	// customers 는 고객(end user) 저장소다. limits 모듈의 것이라 Deps 로 받지 않고 같은 DB 로 만든다
	customers *limits.Customers
	tags      *limits.Tags
	projects  *auth.Projects
	// organizations 는 조직 저장소다(관리자만 쓴다)
	organizations *auth.Organizations
}

// platformHandlers 는 모델·가드레일·설정·IP 허용 목록·프로바이더 예산 화면이다. 계정(팀·키·사용자)과 얽히지 않는다
type platformHandlers struct {
	base
	db *core.DB
	// deployments 는 모델 관리 API 가 inference 의 공개 API 로 다룬다
	deployments *inference.Deployments
	guardrails  *inference.Guardrails
	settings    *core.Settings
	ipAllow     *auth.IPAllowlist
	bodyLog     *limits.BodyLogging
	router      *inference.RouterConfig
	limits      *limits.Policies // 프로바이더 예산
}

// base 는 핸들러 묶음마다 함께 품는 시계·로거다
type base struct {
	now    func() time.Time
	logger *slog.Logger
}

// Deps 는 관리 API 가 쓰는 다른 모듈들이다. 인자가 많아 이름을 붙여 넘긴다
type Deps struct {
	DB            *core.DB
	Teams         *auth.Teams
	Users         *auth.Users
	Keys          *auth.Keys
	Projects      *auth.Projects
	Organizations *auth.Organizations
	Policies      *limits.Policies
	Deployments   *inference.Deployments
	Guardrails    *inference.Guardrails
	Usage         *limits.UsageQuery
	Settings      *core.Settings
	IPAllow       *auth.IPAllowlist
	// BodyLogging 은 요청·응답 본문 저장 스위치다(Logging Settings 화면)
	BodyLogging *limits.BodyLogging
	// Router 는 재시도·쿨다운·폴백 설정이다(Router Settings 화면)
	Router *inference.RouterConfig
	// AuditChainKey 는 감사 기록 해시 체인의 키다(MasterKey.AuditChainKey)
	AuditChainKey []byte
	Now           func() time.Time
	Logger        *slog.Logger
}

func NewHandlers(d Deps) *Handlers {
	b := base{now: d.Now, logger: d.Logger}
	access := teamAccess{teams: d.Teams, users: d.Users}
	return &Handlers{base: b, teamAccess: access,
		db: d.DB, keys: d.Keys, limits: d.Policies, projects: d.Projects,
		settings: d.Settings, audit: &auditLog{db: d.DB, now: d.Now, chainKey: d.AuditChainKey}, denials: newDeniedThrottle(d.Now),
		platform: &platformHandlers{base: b, db: d.DB, deployments: d.Deployments, guardrails: d.Guardrails, settings: d.Settings,
			ipAllow: d.IPAllow, bodyLog: d.BodyLogging, router: d.Router, limits: d.Policies},
		directory: &directoryHandlers{base: b, db: d.DB, teams: d.Teams, users: d.Users, limits: d.Policies,
			customers: limits.NewCustomers(d.DB), tags: limits.NewTags(d.DB), projects: d.Projects, organizations: d.Organizations},
		reports: &reportHandlers{base: b, teamAccess: access, usage: d.Usage, keys: d.Keys, limits: d.Policies, deployments: d.Deployments}}
}

// 라우트 단계 권한은 litellm 표(docs/litellm-inventory/J_key_contract.md 6.2)를 따른다.
// proxy_admin 은 모두 통과하고, proxy_admin_viewer 의 쓰기는 auth.Guard 가 403 으로 막는다.
// Authenticated 는 인증만 되면 라우트 단계를 통과하고 권한은 핸들러가 판정한다(litellm 의 info·self_managed 라우트)
var (
	adminOnly     = core.Roles(core.RoleProxyAdmin)
	keyManagement = core.Roles(core.RoleInternalUser)
	keyAliases    = core.Roles(core.RoleProxyAdminViewer, core.RoleInternalUser)
	auditViewer   = core.Roles(core.RoleProxyAdminViewer)
	handlerDecide = core.Authenticated()
	spendTracking = core.Roles(core.RoleInternalUser, core.RoleInternalUserViewer)
)

// Routes 는 관리 API 라우트 전부다. 새 엔드포인트는 여기에 한 줄을 더한다
func (h *Handlers) Routes() []core.Route {
	route := func(method, path string, access core.Access, handler http.HandlerFunc) core.Route {
		return core.Route{Method: method, Path: path, Access: access, Handler: handler}
	}
	return append(slices.Concat(webUIRoutes(), h.stubRoutes()),
		route(http.MethodPost, "/team/new", adminOnly, h.audited("created", auditTeamTable, idsFrom("team_id"), h.createTeam)),
		route(http.MethodPost, "/team/update", handlerDecide, h.audited("updated", auditTeamTable, idsFrom("team_id"), h.updateTeam)),
		route(http.MethodPost, "/team/delete", adminOnly, h.audited("deleted", auditTeamTable, idsFrom("team_ids"), h.deleteTeams)),
		route(http.MethodPost, "/team/block", adminOnly, h.audited("blocked", auditTeamTable, idsFrom("team_id"), h.blockTeam)),
		route(http.MethodPost, "/team/unblock", adminOnly, h.audited("unblocked", auditTeamTable, idsFrom("team_id"), h.unblockTeam)),
		route(http.MethodPost, "/team/member_add", handlerDecide, h.audited("updated", auditTeamTable, idsFrom("team_id"), h.addMember)),
		route(http.MethodPost, "/team/member_delete", handlerDecide, h.audited("updated", auditTeamTable, idsFrom("team_id"), h.deleteMember)),
		route(http.MethodPost, "/team/member_update", handlerDecide, h.audited("updated", auditTeamTable, idsFrom("team_id"), h.updateMember)),
		route(http.MethodGet, "/team/info", handlerDecide, h.teamInfo),
		route(http.MethodGet, "/team/list", handlerDecide, h.listTeamsV1),
		route(http.MethodGet, "/v2/team/list", handlerDecide, h.listTeamsV2),
		route(http.MethodGet, "/team/available", handlerDecide, h.availableTeams),
		route(http.MethodGet, "/team/metadata_schema", handlerDecide, h.teamMetadataSchema),
		route(http.MethodGet, "/team/permissions_list", handlerDecide, h.teamPermissionsList),
		route(http.MethodPost, "/team/permissions_update", handlerDecide, h.audited("updated", auditTeamTable, idsFrom("team_id"), h.teamPermissionsUpdate)),
		route(http.MethodGet, "/team/{team_id}/members/me", handlerDecide, h.myTeamMembership),
		route(http.MethodPost, "/team/{team_id}/member/{user_id}/reset_spend", handlerDecide, h.audited("updated", auditMembershipTable, pathID("team_id", "user_id"), h.resetTeamMemberSpend)),
		route(http.MethodPost, "/team/{team_id}/member/{user_id}/reset_budget", handlerDecide, h.audited("updated", auditMembershipTable, pathID("team_id", "user_id"), h.resetTeamMemberBudget)),
		route(http.MethodPost, "/management/v1/teams/{team_id}/members/bulk_update", handlerDecide, h.audited("updated", auditMembershipTable, pathID("team_id"), h.bulkUpdateMemberBudgets)),
		route(http.MethodPost, "/user/new", adminOnly, h.audited("created", auditUserTable, idsFrom("user_id"), h.createUser)),
		route(http.MethodPost, "/user/update", adminOnly, h.audited("updated", auditUserTable, idsFrom("user_id"), h.updateUser)),
		route(http.MethodPost, "/user/delete", adminOnly, h.audited("deleted", auditUserTable, idsFrom("user_ids"), h.deleteUsers)),
		route(http.MethodGet, "/user/info", handlerDecide, h.userInfo),
		route(http.MethodGet, "/v2/user/info", handlerDecide, h.userInfoV2),
		route(http.MethodGet, "/user/list", handlerDecide, h.listUsers),
		route(http.MethodGet, "/user/available_roles", handlerDecide, h.availableRoles),
		route(http.MethodGet, "/user/filter/ui", handlerDecide, h.filterUsers),
		route(http.MethodPost, "/user/bulk_update", adminOnly, h.audited("updated", auditUserTable, bulkUserTargets, h.bulkUpdateUsers)),
		route(http.MethodPost, "/team/bulk_member_add", adminOnly, h.audited("updated", auditTeamTable, idsFrom("team_id"), h.bulkAddTeamMembers)),
		route(http.MethodPost, "/invitation/new", handlerDecide, h.audited("created", auditInvitationTable, idsFrom("user_id"), h.createInvitation)),
		route(http.MethodPost, "/key/generate", keyManagement, h.audited("created", auditKeyTable, keyTargets, h.generateKey)),
		route(http.MethodPost, "/key/update", keyManagement, h.audited("updated", auditKeyTable, keyTargets, h.updateKey)),
		route(http.MethodPost, "/key/delete", keyManagement, h.audited("deleted", auditKeyTable, keyTargets, h.deleteKeys)),
		route(http.MethodGet, "/key/info", handlerDecide, h.keyInfo),
		route(http.MethodGet, "/key/list", handlerDecide, h.listKeys),
		route(http.MethodGet, "/key/aliases", keyAliases, h.keyAliases),
		route(http.MethodPost, "/key/block", keyManagement, h.audited("blocked", auditKeyTable, keyTargets, h.blockKey)),
		route(http.MethodPost, "/key/unblock", keyManagement, h.audited("unblocked", auditKeyTable, keyTargets, h.unblockKey)),
		// 키는 sk-… 나 sha256 hex 라 / 가 없다
		route(http.MethodPost, "/key/{key}/reset_spend", keyManagement, h.audited("updated", auditKeyTable, keyTargets, h.resetKeySpend)),
		route(http.MethodPost, "/key/{key}/regenerate", keyManagement, h.audited("rotated", auditKeyTable, keyTargets, h.regenerateKey)),
		route(http.MethodPost, "/key/regenerate", keyManagement, h.audited("rotated", auditKeyTable, keyTargets, h.regenerateKey)),
		route(http.MethodPost, "/key/service-account/generate", keyManagement, h.audited("created", auditKeyTable, keyTargets, h.generateServiceAccountKey)),
		route(http.MethodGet, "/audit", auditViewer, h.listAudit),
		// /audit/{id} 보다 구체적인 패턴이라 Go mux 가 이쪽을 고른다
		route(http.MethodGet, "/audit/verify", auditViewer, h.verifyAudit),
		route(http.MethodGet, "/audit/{id}", auditViewer, h.getAudit),
		route(http.MethodPost, "/model/new", adminOnly, h.audited("created", auditModelTable, nestedID("model_info", "id", "model_name"), h.platform.createModel)),
		route(http.MethodPost, "/model/delete", adminOnly, h.audited("deleted", auditModelTable, idsFrom("id"), h.platform.deleteModel)),
		route(http.MethodPatch, "/model/{model_id}/update", adminOnly, h.audited("updated", auditModelTable, pathID("model_id"), h.platform.updateModel)),
		route(http.MethodGet, "/v2/model/info", handlerDecide, h.platform.modelInfoV2),
		route(http.MethodGet, "/v1/model/info", handlerDecide, h.platform.modelInfoV1),
		route(http.MethodGet, "/model/info", handlerDecide, h.platform.modelInfoV1),
		route(http.MethodPost, "/model/update", adminOnly, h.audited("updated", auditModelTable, nestedID("model_info", "id", "model_name"), h.platform.replaceModelParams)),
		route(http.MethodPost, "/model_group/make_public", adminOnly, h.audited("updated", auditConfigTable, fixedID("model_hub"), h.platform.makeModelGroupsPublic)),
		route(http.MethodPost, "/model_hub/update_useful_links", adminOnly, h.audited("updated", auditConfigTable, fixedID("model_hub"), h.platform.updateUsefulLinks)),
		route(http.MethodGet, "/public/model_hub/info", core.Public(), h.platform.modelHubInfo),
		// 공개 모델 허브 목록은 litellm 처럼 로그인 없이 본다
		route(http.MethodGet, "/public/v1/model_hub", core.Public(), h.platform.publicModelHub),
		route(http.MethodGet, "/public/v1/model_hub/{facet}", core.Public(), h.platform.publicModelHubFacet),
		// 사용량(K 9장). /spend/logs 는 litellm spend_tracking_routes(internal_user·viewer), 일별 사용량은 self_managed
		route(http.MethodGet, "/user/daily/activity", handlerDecide, h.reports.dailyActivity),
		route(http.MethodGet, "/spend/logs", spendTracking, h.reports.spendLogs),
		// 대시보드 사용량·로그 화면(N 문서). 범위(자기 것·팀)는 핸들러가 정한다
		route(http.MethodGet, "/user/daily/activity/aggregated", handlerDecide, h.reports.activity(entityUser, "aggregated")),
		// 관리 화면 전용(litellm 에 없다). 볼 수 있는 범위는 핸들러가 역할로 정한다
		route(http.MethodGet, "/gateway/today", handlerDecide, h.reports.today),
		route(http.MethodGet, "/gateway/spend/monthly", handlerDecide, h.reports.monthlySpend),
		route(http.MethodPost, "/gateway/user/merge_sso", adminOnly, h.audited("updated", auditUserTable, mergeSSOTargets, h.mergeSSOUser)),
		route(http.MethodGet, "/user/daily/activity/aggregated/keys", handlerDecide, h.reports.activity(entityUser, "keys")),
		route(http.MethodGet, "/user/daily/activity/aggregated/search", handlerDecide, h.reports.activity(entityUser, "search")),
		route(http.MethodGet, "/user/daily/activity/aggregated/model_top_keys", handlerDecide, h.reports.activity(entityUser, "model_top_keys")),
		route(http.MethodGet, "/user/daily/activity/aggregated/users", handlerDecide, h.reports.activity(entityUser, "users")),
		route(http.MethodGet, "/user/daily/activity/export", handlerDecide, h.reports.activityExport(entityUser)),
		route(http.MethodGet, "/team/daily/activity", handlerDecide, h.reports.activity(entityTeam, "daily")),
		route(http.MethodGet, "/team/daily/activity/aggregated", handlerDecide, h.reports.activity(entityTeam, "aggregated")),
		route(http.MethodGet, "/team/daily/activity/aggregated/keys", handlerDecide, h.reports.activity(entityTeam, "keys")),
		route(http.MethodGet, "/team/daily/activity/aggregated/search", handlerDecide, h.reports.activity(entityTeam, "search")),
		route(http.MethodGet, "/team/daily/activity/aggregated/model_top_keys", handlerDecide, h.reports.activity(entityTeam, "model_top_keys")),
		route(http.MethodGet, "/team/daily/activity/export", handlerDecide, h.reports.activityExport(entityTeam)),
		route(http.MethodGet, "/team/spend/by_user", handlerDecide, h.reports.teamSpendByUser),
		route(http.MethodGet, "/model-insights", handlerDecide, h.reports.modelInsights),
		route(http.MethodGet, "/spend/logs/ui", spendTracking, h.reports.spendLogsUI),
		route(http.MethodGet, "/spend/logs/ui/{request_id}", spendTracking, h.reports.spendLogDetail),
		route(http.MethodGet, "/spend/logs/session/ui", spendTracking, h.reports.sessionLogs),
		route(http.MethodGet, "/management/v1/spend_logs/users", spendTracking, h.reports.spendLogFacet(false)),
		route(http.MethodGet, "/management/v1/spend_logs/end_users", spendTracking, h.reports.spendLogFacet(true)),
		// litellm 처럼 /guardrails/list 는 internal_user_viewer 에게 401 이다(K 9.1). 규칙은 읽기 전용 관리자부터 보인다(핸들러)
		route(http.MethodGet, "/guardrails/list", core.Roles(core.RoleInternalUser), h.platform.listGuardrails),
		route(http.MethodGet, "/v2/guardrails/list", handlerDecide, h.platform.listGuardrails),
		route(http.MethodGet, "/guardrails/{guardrail_id}/info", auditViewer, h.platform.guardrailInfo),
		route(http.MethodGet, "/guardrails/ui/add_guardrail_settings", auditViewer, h.platform.guardrailUISettings),
		route(http.MethodGet, "/guardrails/ui/provider_specific_params", auditViewer, h.platform.guardrailProviderParams),
		route(http.MethodPost, "/guardrails", adminOnly, h.audited("created", auditGuardrailTable, idsFrom("guardrail_id"), h.platform.newGuardrail)),
		route(http.MethodPut, "/guardrails/{guardrail_id}", adminOnly, h.audited("updated", auditGuardrailTable, pathID("guardrail_id"), h.platform.replaceGuardrail)),
		route(http.MethodPatch, "/guardrails/{guardrail_id}", adminOnly, h.audited("updated", auditGuardrailTable, pathID("guardrail_id"), h.platform.patchGuardrail)),
		route(http.MethodDelete, "/guardrails/{guardrail_id}", adminOnly, h.audited("deleted", auditGuardrailTable, pathID("guardrail_id"), h.platform.deleteGuardrail)),
		route(http.MethodGet, "/v1/mcp/server", handlerDecide, h.reports.emptyMCPServers),
		// 대시보드 설정. 화면 설정·테마·로고는 로그인 전에도 부른다(litellm 도 공개). 나머지는 litellm 처럼 관리자만(viewer 는 GET 만)
		route(http.MethodGet, "/get/ui_settings", core.Public(), h.platform.getSettings(uiSettingsForm)),
		route(http.MethodPatch, "/update/ui_settings", adminOnly, h.audited("updated", auditConfigTable, fixedID(uiSettingsForm.name), h.platform.updateSettings(uiSettingsForm))),
		route(http.MethodGet, "/get/ui_theme_settings", core.Public(), h.platform.getSettings(uiThemeForm)),
		route(http.MethodPatch, "/update/ui_theme_settings", adminOnly, h.audited("updated", auditConfigTable, fixedID(uiThemeForm.name), h.platform.updateSettings(uiThemeForm))),
		route(http.MethodGet, "/access_group/list", adminOnly, h.platform.listAccessGroups),
		route(http.MethodGet, "/access_group/{access_group}/info", adminOnly, h.platform.accessGroupInfo),
		route(http.MethodGet, "/organization/list", handlerDecide, h.directory.listOrganizations),
		route(http.MethodGet, "/organization/info", handlerDecide, h.directory.organizationInfo),
		route(http.MethodPost, "/organization/new", adminOnly, h.audited("created", auditOrganizationTable, idsFrom("organization_id"), h.directory.newOrganization)),
		route(http.MethodPatch, "/v2/organization/{organization_id}", adminOnly, h.audited("updated", auditOrganizationTable, pathID("organization_id"), h.directory.updateOrganization)),
		route(http.MethodDelete, "/organization/delete", adminOnly, h.audited("deleted", auditOrganizationTable, idsFrom("organization_ids"), h.directory.deleteOrganizations)),
		route(http.MethodPost, "/organization/member_add", adminOnly, h.audited("updated", auditOrgMemberTable, idsFrom("organization_id"), h.directory.addOrganizationMember)),
		route(http.MethodPatch, "/organization/member_update", adminOnly, h.audited("updated", auditOrgMemberTable, idsFrom("organization_id"), h.directory.updateOrganizationMember)),
		route(http.MethodDelete, "/organization/member_delete", adminOnly, h.audited("deleted", auditOrgMemberTable, idsFrom("organization_id"), h.directory.deleteOrganizationMember)),
		route(http.MethodGet, "/project/list", handlerDecide, h.directory.listProjects),
		route(http.MethodGet, "/project/info", handlerDecide, h.directory.projectInfo),
		route(http.MethodPost, "/project/new", adminOnly, h.audited("created", auditProjectTable, idsFrom("project_id"), h.directory.newProject)),
		route(http.MethodPost, "/project/update", adminOnly, h.audited("updated", auditProjectTable, idsFrom("project_id"), h.directory.updateProject)),
		route(http.MethodDelete, "/project/delete", adminOnly, h.audited("deleted", auditProjectTable, idsFrom("project_ids"), h.directory.deleteProjects)),
		route(http.MethodGet, "/provider/budgets", auditViewer, h.platform.listProviderBudgets),
		route(http.MethodPost, "/provider/budgets", adminOnly, h.audited("updated", auditConfigTable, idsFrom("provider"), h.platform.setProviderBudget)),
		route(http.MethodDelete, "/provider/budgets/{provider}", adminOnly, h.audited("deleted", auditConfigTable, pathID("provider"), h.platform.deleteProviderBudget)),
		route(http.MethodGet, "/tag/list", adminOnly, h.directory.listTags),
		route(http.MethodPost, "/tag/new", adminOnly, h.audited("created", auditTagTable, idsFrom("name"), h.directory.newTag)),
		route(http.MethodPost, "/tag/update", adminOnly, h.audited("updated", auditTagTable, idsFrom("name"), h.directory.updateTag)),
		route(http.MethodPost, "/tag/info", adminOnly, h.directory.tagInfo),
		route(http.MethodPost, "/tag/delete", adminOnly, h.audited("deleted", auditTagTable, idsFrom("name"), h.directory.deleteTag)),
		route(http.MethodPost, "/customer/new", adminOnly, h.audited("created", auditCustomerTable, idsFrom("user_id"), h.directory.newCustomer)),
		route(http.MethodPost, "/customer/update", adminOnly, h.audited("updated", auditCustomerTable, idsFrom("user_id"), h.directory.updateCustomer)),
		route(http.MethodPost, "/customer/delete", adminOnly, h.audited("deleted", auditCustomerTable, idsFrom("user_ids"), h.directory.deleteCustomers)),
		route(http.MethodPost, "/customer/block", adminOnly, h.audited("blocked", auditCustomerTable, idsFrom("user_ids"), h.directory.blockCustomers(true))),
		route(http.MethodPost, "/customer/unblock", adminOnly, h.audited("unblocked", auditCustomerTable, idsFrom("user_ids"), h.directory.blockCustomers(false))),
		route(http.MethodGet, "/customer/info", adminOnly, h.directory.customerInfo),
		route(http.MethodGet, "/customer/list", adminOnly, h.directory.listCustomers),
		route(http.MethodGet, "/get/allowed_ips", adminOnly, h.platform.getAllowedIPs),
		route(http.MethodPost, "/add/allowed_ip", adminOnly, h.audited("updated", auditConfigTable, configTarget, h.platform.addAllowedIP)),
		route(http.MethodPost, "/delete/allowed_ip", adminOnly, h.audited("deleted", auditConfigTable, configTarget, h.platform.deleteAllowedIP)),
		route(http.MethodGet, "/config/list", auditViewer, h.platform.configList),
		route(http.MethodPost, "/config/update", adminOnly, h.audited("updated", auditConfigTable, configUpdateTargets, h.platform.updateConfig)),
		route(http.MethodGet, "/get/config/callbacks", handlerDecide, h.platform.callbacksConfig),
		route(http.MethodGet, "/router/settings", handlerDecide, h.platform.routerSettings),
		route(http.MethodGet, "/get/default_team_settings", adminOnly, h.platform.getSettings(defaultTeamForm)),
		route(http.MethodPatch, "/update/default_team_settings", adminOnly, h.audited("updated", auditConfigTable, fixedID(defaultTeamForm.name), h.platform.updateSettings(defaultTeamForm))),
		route(http.MethodGet, "/get/internal_user_settings", adminOnly, h.platform.getSettings(internalUserForm)),
		route(http.MethodPatch, "/update/internal_user_settings", adminOnly, h.audited("updated", auditConfigTable, fixedID(internalUserForm.name), h.platform.updateSettings(internalUserForm))),
		route(http.MethodGet, "/get_image", core.Public(), serveEmbedded("logo.png", "image/png")),
		route(http.MethodGet, "/get_favicon", core.Public(), serveEmbedded("logo.png", "image/png")),
		// 모델 추가 폼(litellm 도 인증 없이 연다)
		route(http.MethodGet, "/public/providers/fields", core.Public(), serveEmbedded("provider_fields.json", "application/json")),
		route(http.MethodGet, "/public/litellm_model_cost_map", core.Public(), serveEmbedded("model_cost_map.json", "application/json")),
	)
}

// internalError 는 예상 밖의 오류다. 원인은 로그에만 남기고 응답에는 내부 내용을 싣지 않는다
func (b base) internalError(w http.ResponseWriter, r *http.Request, err error) {
	b.logger.Error("관리 API 처리 실패", "method", r.Method, "path", r.URL.Path, "err", err)
	proxyError(http.StatusInternalServerError, "Internal Server Error").Write(w)
}
