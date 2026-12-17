package admin

import (
	"fmt"
	"net/http"
	"slices"

	"llm-gateway/internal/core"
	"llm-gateway/internal/inference"
)

// 대시보드 Router Settings 화면. 값은 GET /get/config/callbacks 의 router_settings 로, 칸 설명·출처는 GET /router/settings 로 읽고
// POST /config/update 의 router_settings 로 쓴다. 우리가 지원하는 칸은 라우팅 전략·재시도·쿨다운·폴백·keepalive 다(inference.RouterSettingKeys)

// routerFieldInfo 는 litellm ROUTER_SETTINGS_FIELDS 의 같은 칸이다(설명·기본값·화면 이름)
var routerFieldInfo = map[string]row{
	"routing_strategy": {"field_type": "String", "field_default": "simple-shuffle", "ui_field_name": "Routing Strategy",
		"field_description": "Routing strategy to use for load balancing across deployments", "options": []string{"simple-shuffle", "least-busy"}},
	"num_retries": {"field_type": "Integer", "field_default": 0, "ui_field_name": "Number of Retries",
		"field_description": "Number of retries for failed requests"},
	"retry_after": {"field_type": "Integer", "field_default": 0, "ui_field_name": "Retry After",
		"field_description": "Minimum time to wait before retrying a failed request in seconds"},
	"allowed_fails": {"field_type": "Integer", "field_default": nil, "ui_field_name": "Allowed Fails",
		"field_description": "Number of times a deployment can fail before being added to cooldown"},
	"cooldown_time": {"field_type": "Float", "field_default": nil, "ui_field_name": "Cooldown Time",
		"field_description": "Time in seconds to cooldown a deployment after failure"},
	"fallbacks": {"field_type": "List", "field_default": []any{}, "ui_field_name": "Fallbacks",
		"field_description": "List of fallback model mappings"},
	// litellm 은 litellm_settings 칸이라 ROUTER_SETTINGS_FIELDS 에 없다(설계 4.4)
	inference.KeepaliveSettingKey: {"field_type": "Float", "field_default": nil, "ui_field_name": "SSE Keepalive Interval",
		"field_description": "Seconds between SSE keepalive comments while a streaming request waits for the upstream's first response. Off when empty or 0"},
}

// callbacksConfig 는 GET /get/config/callbacks 다. 콜백·알림은 없어 빈 값이고, router_settings 는 지금 적용되는 값이다
func (h *platformHandlers) callbacksConfig(w http.ResponseWriter, r *http.Request) {
	effective, err := h.router.Effective(r.Context())
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	core.WriteJSON(w, http.StatusOK, row{"callbacks": []any{}, "available_callbacks": row{}, "alerts": []any{}, "router_settings": effective,
		"active_alerting_destinations": []any{}})
}

// routerSettings 는 GET /router/settings 다. 화면은 source 를 받아야 저장 단추가 동작한다(출처가 config 인 칸은 고치지 않는다)
func (h *platformHandlers) routerSettings(w http.ResponseWriter, r *http.Request) {
	effective, err := h.router.Effective(r.Context())
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	stored, err := h.router.Stored(r.Context())
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	fields := make([]row, 0, len(inference.RouterSettingKeys))
	source := row{}
	for _, name := range inference.RouterSettingKeys {
		field := row{"field_name": name, "field_value": effective[name], "link": nil, "options": nil}
		for k, v := range routerFieldInfo[name] {
			field[k] = v
		}
		fields = append(fields, field)
		source[name] = "default"
		if _, ok := stored[name]; ok {
			source[name] = "db"
		}
	}
	core.WriteJSON(w, http.StatusOK, row{"fields": fields, "current_values": effective,
		"routing_strategy_descriptions": inference.RoutingStrategies,
		"routing_group_strategies":      []string{"simple-shuffle"}, "source": source})
}

// routerChanges 는 router_settings 에서 저장할 칸과 지원하지 않는 칸이다. 화면은 받은 router_settings 전부와
// enable_tag_filtering 을 늘 함께 보내므로 빈 값은 바꾸려는 것이 아니라고 보고 넘긴다. 만들지 않은 litellm 전략(latency-based-routing 등)은 지원하지 않는 칸이다
func routerChanges(settings map[string]any) (changes map[string]any, unsupported []string) {
	changes = map[string]any{}
	for key, value := range settings {
		_, knownStrategy := inference.RoutingStrategies[fmt.Sprint(value)]
		switch {
		case key == "routing_strategy" && value == "":
		case key == "routing_strategy" && value != nil && !knownStrategy:
			unsupported = append(unsupported, "router_settings.routing_strategy="+fmt.Sprint(value))
		case slices.Contains(inference.RouterSettingKeys, key):
			changes[key] = value
		case isEmptyConfigValue(value), value == false, value == "":
		default:
			unsupported = append(unsupported, "router_settings."+key)
		}
	}
	return changes, unsupported
}
