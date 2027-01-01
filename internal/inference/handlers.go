package inference

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"llm-gateway/internal/auth"
	"llm-gateway/internal/core"
	"llm-gateway/internal/limits"
)

// Handlers 는 OpenAI 표준 추론 라우트다. 클라이언트는 주소와 키만 바꾼다(설계 1장)
type Handlers struct {
	deployments *Deployments
	upstream    *http.Client // 연결·응답 헤더 타임아웃을 정한 클라이언트(설계 4장: connect 5s, 응답 헤더 300s). 스트림 전체 시간은 막지 않는다
	usage       usageSink
	gate        *limits.Gate
	guardrails  *Guardrails
	bodyLog     *limits.BodyLogging // 요청·응답 본문을 저장할지
	router      *RouterConfig       // 재시도·쿨다운·폴백 설정
	cooldowns   *Cooldowns          // 이 인스턴스의 배포 쿨다운
	inflight    inflightCounter     // 배포마다 진행 중인 요청 수(least-busy). Redis 저장소면 인스턴스들이 함께 센다
	wait        func(context.Context, time.Duration) error
	now         func() time.Time
	logger      *slog.Logger
	// streamIdleLimit 은 스트림 도중 업스트림의 침묵을 기다리는 시간이다(streamend.go)
	streamIdleLimit time.Duration
	onDispatch      func(DispatchReport) // 지표용(diagnostics.go). 없으면 nil
}

func NewHandlers(deployments *Deployments, upstream *http.Client, usage usageSink, gate *limits.Gate, guardrails *Guardrails, bodyLog *limits.BodyLogging, router *RouterConfig,
	inflight inflightCounter, now func() time.Time, logger *slog.Logger) *Handlers {
	return &Handlers{deployments: deployments, upstream: upstream, usage: usage, gate: gate, guardrails: guardrails, bodyLog: bodyLog, router: router,
		cooldowns: NewCooldowns(now), inflight: inflight, wait: waitFor, now: now, logger: logger, streamIdleLimit: streamIdleLimit}
}

// Routes 는 추론 라우트다. litellm 은 LLM API 라우트를 역할과 무관하게 연다(키만 맞으면). 모델 권한은 핸들러가 본다
func (h *Handlers) Routes() []core.Route {
	any := core.Authenticated()
	return []core.Route{
		{Method: http.MethodPost, Path: "/v1/chat/completions", Access: any, Handler: h.proxy(apiChat)},
		{Method: http.MethodPost, Path: "/chat/completions", Access: any, Handler: h.proxy(apiChat)},
		{Method: http.MethodPost, Path: "/v1/responses", Access: any, Handler: h.proxy(apiResponses)},
		{Method: http.MethodPost, Path: "/responses", Access: any, Handler: h.proxy(apiResponses)},
		// Anthropic Messages 는 litellm 처럼 /v1 경로만 연다
		{Method: http.MethodPost, Path: "/v1/messages", Access: any, Handler: h.messages},
		{Method: http.MethodPost, Path: "/v1/messages/count_tokens", Access: any, Handler: h.countTokens},
		{Method: http.MethodPost, Path: "/v1/embeddings", Access: any, Handler: h.proxy(apiEmbeddings)},
		{Method: http.MethodPost, Path: "/embeddings", Access: any, Handler: h.proxy(apiEmbeddings)},
		{Method: http.MethodGet, Path: "/v1/models", Access: any, Handler: h.models},
		{Method: http.MethodGet, Path: "/models", Access: any, Handler: h.models},
		{Method: http.MethodGet, Path: "/v1/models/{model_id}", Access: any, Handler: h.model},
		{Method: http.MethodGet, Path: "/models/{model_id}", Access: any, Handler: h.model},
		{Method: http.MethodGet, Path: "/model_group/info", Access: any, Handler: h.modelGroupInfo},
		// 헬스 체크는 업스트림을 실제로 부르므로 관리자만(litellm 도 관리 라우트다)
		{Method: http.MethodGet, Path: "/health", Access: core.Roles(core.RoleProxyAdmin), Handler: h.health},
		{Method: http.MethodPost, Path: "/health/test_connection", Access: core.Roles(core.RoleProxyAdmin), Handler: h.testConnection},
		{Method: http.MethodPost, Path: "/gateway/models/{id}/check", Access: core.Roles(core.RoleProxyAdmin), Handler: h.checkModel},
	}
}

const maxRequestBody = 32 << 20 // 긴 대화 기록·이미지를 담은 요청도 받는다

// proxy 는 OpenAI API 하나를 중계하는 핸들러다. 모델 검사·배포 선택·한도·사용량 기록은 API 와 무관하게 같다
func (h *Handlers) proxy(api upstreamAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { h.handle(w, r, api) }
}

func (h *Handlers) handle(w http.ResponseWriter, r *http.Request, api upstreamAPI) {
	body, err := readJSONObject(w, r)
	if err != nil {
		core.ProxyError{Status: 400, Message: "Invalid JSON body: " + err.Error(), Type: "invalid_request_error", Param: nil}.Write(w)
		return
	}
	model, _ := body["model"].(string)
	if model == "" {
		core.ProxyError{Status: 400, Message: "model is required", Type: "invalid_request_error", Param: "model"}.Write(w)
		return
	}
	p, _ := auth.PrincipalFrom(r.Context())
	usable, rejection, err := h.usableDeployments(r.Context(), r.URL.Path, p, model)
	switch {
	case err != nil:
		h.internalError(w, r, err)
		return
	case rejection != nil:
		rejection.Write(w)
		return
	}
	// 한도는 부른 모델 기준으로 한 번만 본다. 폴백 모델로 넘어가도 다시 보지 않는다(관리자가 정한 폴백이다)
	permit, err := h.gate.Admit(r.Context(), limits.Subject{KeyToken: p.KeyToken, KeyAlias: p.KeyAlias, TeamID: p.TeamID, UserID: p.UserID, ProjectID: p.ProjectID, OrganizationID: p.OrganizationID,
		EndUserID: endUserID(r, body), Tags: requestTags(r, body), Model: model})
	var rejected core.ProxyError
	switch {
	case errors.As(err, &rejected):
		rejected.Write(w)
		return
	case err != nil:
		h.internalError(w, r, err)
		return
	}
	defer permit.Release()
	// 가드레일은 업스트림에 보내기 직전에 본다. 가릴 글은 body 에 바로 반영되고, 막힌 요청은 업스트림에 닿지 않는다
	chosen, err := h.guardrails.For(r.Context(), guardrailChoice(p, body))
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	if err := applyToRequest(chosen, body, api); err != nil {
		h.guardrailRejected(w, err)
		return
	}
	stream, _ := body["stream"].(bool)
	disableFallbacks, mockFallbacks := takeFlag(body, "disable_fallbacks"), takeFlag(body, "mock_testing_fallbacks")
	session := takeSessionID(r, body)
	h.relay(w, r, relayRequest{api: api, body: body, requested: model, stream: stream, permit: permit, active: usable,
		disableFallbacks: disableFallbacks, mockFallbacks: mockFallbacks, guardrails: chosen, sessionID: session})
}

// usableDeployments 는 이 요청이 쓸 수 있는 배포 전부다(폴백 모델의 배포도 여기서 고른다). 부른 모델을 쓸 수 없으면 거절 응답이다:
// 키가 그 모델을 쓸 수 없음(403), 없는 모델(400), 그 모델의 배포가 모두 예산을 다 쓴 프로바이더의 것(429)
func (h *Handlers) usableDeployments(ctx context.Context, path string, p auth.Principal, model string) ([]Deployment, *core.ProxyError, error) {
	active, err := h.deployments.Active(ctx)
	if err != nil {
		return nil, nil, err
	}
	if denial, denied := modelDenied(p, AccessGroupsOf(active), model); denied {
		return nil, &denial, nil
	}
	if len(deploymentsOf(active, model)) == 0 {
		// litellm 문구(proxy_server.py)
		return nil, &core.ProxyError{Status: 400, Type: "invalid_request_error", Param: "model",
			Message: path + ": Invalid model name passed in model=" + model + ". Call `/v1/models` to view available models for your key."}, nil
	}
	exhausted, err := h.gate.ExhaustedProviders(ctx)
	if err != nil {
		return nil, nil, err
	}
	usable := withoutProviders(active, exhausted)
	if len(deploymentsOf(usable, model)) == 0 {
		rejection := providerBudgetExceeded(path, model, active, exhausted, h.now())
		return nil, &rejection, nil
	}
	return usable, nil, nil
}

// takeFlag 는 본문의 게이트웨이용 참·거짓 칸을 읽고 지운다(업스트림에 보내지 않는다. litellm 도 꺼내 쓴다)
func takeFlag(body map[string]any, name string) bool {
	v, _ := body[name].(bool)
	delete(body, name)
	return v
}

// guardrailRejected 는 가드레일이 막은 요청에 litellm 과 같은 400 으로 답한다
func (h *Handlers) guardrailRejected(w http.ResponseWriter, err error) {
	var blocked *BlockedError
	if !errors.As(err, &blocked) {
		core.ProxyError{Status: 500, Message: "Internal Server Error", Type: "internal_server_error"}.Write(w)
		return
	}
	h.guardrails.blocked(blocked.Guardrail, blocked.Mode)
	blocked.ProxyError().Write(w)
}

func readJSONObject(w http.ResponseWriter, r *http.Request) (map[string]any, error) {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBody))
	decoder.UseNumber()
	var body map[string]any
	if err := decoder.Decode(&body); err != nil {
		return nil, err
	}
	if body == nil {
		return nil, errors.New("본문이 JSON 객체가 아니다")
	}
	return body, nil
}

// models 는 OpenAI /v1/models 다. litellm 처럼 이 키가 쓸 수 있는 모델 이름만 준다
func (h *Handlers) models(w http.ResponseWriter, r *http.Request) {
	names, byName, err := h.groups(r)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	// 대시보드는 include_model_access_groups=True 를 늘 보내 그룹 이름도 드롭다운에 받는다. 그룹의 모델을 하나라도 쓸 수 있으면 보인다
	if r.URL.Query().Get("include_model_access_groups") == "True" {
		active, err := h.deployments.Active(r.Context())
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		for group, members := range AccessGroupsOf(active) {
			if slices.ContainsFunc(members, func(m string) bool { return slices.Contains(names, m) }) && !slices.Contains(names, group) {
				names = append(names, group)
			}
		}
		slices.Sort(names)
	}
	data := make([]map[string]any, 0, len(names))
	for _, n := range names {
		// litellm 은 목록의 owned_by 를 프로바이더와 상관없이 "openai" 로 준다
		data = append(data, modelObject(n, byName[n], "openai"))
	}
	core.WriteJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// model 은 OpenAI /v1/models/{model_id} 다. litellm 처럼 목록에 보이는 모델만 주고(접근 그룹 이름은 아니다), owned_by 는 그 모델의 프로바이더다
func (h *Handlers) model(w http.ResponseWriter, r *http.Request) {
	names, byName, err := h.groups(r)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	id := r.PathValue("model_id")
	if !slices.Contains(names, id) {
		// litellm 문구(proxy/utils.py validate_model_access)
		core.DetailError{Status: http.StatusNotFound, Detail: "The model `" + id + "` does not exist or is not accessible"}.Write(w)
		return
	}
	core.WriteJSON(w, http.StatusOK, modelObject(id, byName[id], byName[id][0].Provider))
}

// modelObject 는 litellm create_model_info_response 의 모델 객체다. mode 는 첫 배포에 정한 값, 토큰 한도는 그룹에서 가장 넓은 값이고 모르면 칸을 뺀다.
// 접근 그룹 이름처럼 배포가 없는 이름은 기본 칸만 있다
func modelObject(name string, group []Deployment, ownedBy string) map[string]any {
	// created 는 litellm 고정값(DEFAULT_MODEL_CREATED_AT_TIME)
	m := map[string]any{"id": name, "object": "model", "created": 1677610602, "owned_by": ownedBy}
	if len(group) == 0 {
		return m
	}
	if mode, _ := group[0].ExtraInfo["mode"].(string); strings.TrimSpace(mode) != "" {
		m["mode"] = mode
	}
	if v := widest(group, func(d Deployment) *int64 { return d.MaxInputTokens }); v != nil {
		m["max_input_tokens"] = *v
	}
	if v := widest(group, func(d Deployment) *int64 { return d.MaxOutputTokens }); v != nil {
		m["max_output_tokens"] = *v
	}
	return m
}

// widest 는 배포들의 한도 가운데 가장 큰 값이다. 정한 배포가 없으면 nil
func widest(group []Deployment, limit func(Deployment) *int64) *int64 {
	var best *int64
	for _, d := range group {
		if v := limit(d); v != nil && (best == nil || *v > *best) {
			best = v
		}
	}
	return best
}

// modelGroupInfo 는 litellm /model_group/info 다. 데스크탑이 컨텍스트 길이·추론 지원을 여기서 읽는다
func (h *Handlers) modelGroupInfo(w http.ResponseWriter, r *http.Request) {
	names, byName, err := h.groups(r)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	data := make([]map[string]any, 0, len(names))
	for _, n := range names {
		data = append(data, ModelGroupRow(n, byName[n]))
	}
	core.WriteJSON(w, http.StatusOK, map[string]any{"data": data})
}

// ModelGroupRow 는 litellm ModelGroupInfo 한 행이다. 그룹의 첫 배포 값을 쓴다(/model_group/info 와 공개 모델 허브가 같이 쓴다)
func ModelGroupRow(name string, group []Deployment) map[string]any {
	first := group[0]
	providers := []string{}
	for _, d := range group {
		if !slices.Contains(providers, d.Provider) {
			providers = append(providers, d.Provider)
		}
	}
	mode, _ := first.ExtraInfo["mode"].(string)
	if mode == "" {
		mode = "chat"
	}
	return map[string]any{
		"model_group":                         name,
		"providers":                           providers,
		"max_input_tokens":                    first.MaxInputTokens,
		"max_output_tokens":                   first.MaxOutputTokens,
		"input_cost_per_token":                first.InputCostPerToken,
		"output_cost_per_token":               first.OutputCostPerToken,
		"cache_read_input_token_cost":         first.CacheReadCostPerToken,
		"mode":                                mode,
		"tpm":                                 nil,
		"rpm":                                 nil,
		"supports_parallel_function_calling":  anySupports(group, "supports_parallel_function_calling"),
		"supports_vision":                     anySupports(group, "supports_vision"),
		"supports_function_calling":           anySupports(group, "supports_function_calling"),
		"supports_reasoning":                  first.SupportsReasoning,
		"supported_reasoning_efforts":         supportedReasoningEfforts(group),
		"supported_openai_params":             []string{},
		"configurable_clientside_auth_params": nil,
	}
}

// anySupports 는 그룹의 배포 하나라도 model_info 에 그 기능을 참으로 적었다는 뜻이다(litellm router.py 와 같다)
func anySupports(group []Deployment, feature string) bool {
	return slices.ContainsFunc(group, func(d Deployment) bool { return d.ExtraInfo[feature] == true })
}

// groups 는 이 신원이 쓸 수 있는 모델 이름과 이름별 배포다
func (h *Handlers) groups(r *http.Request) ([]string, map[string][]Deployment, error) {
	all, err := h.deployments.Active(r.Context())
	if err != nil {
		return nil, nil, err
	}
	byName := map[string][]Deployment{}
	var names []string
	for _, d := range all {
		if _, seen := byName[d.ModelName]; !seen {
			names = append(names, d.ModelName)
		}
		byName[d.ModelName] = append(byName[d.ModelName], d)
	}
	p, _ := auth.PrincipalFrom(r.Context())
	return visible(p, AccessGroupsOf(all), names), byName, nil
}

func (h *Handlers) internalError(w http.ResponseWriter, r *http.Request, err error) {
	h.logger.Error("추론 처리 실패", "path", r.URL.Path, "err", err)
	core.ProxyError{Status: 500, Message: "Internal Server Error", Type: "internal_server_error"}.Write(w)
}
