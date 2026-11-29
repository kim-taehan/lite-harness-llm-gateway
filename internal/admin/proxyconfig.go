package admin

import (
	"net/http"
	"slices"
	"strings"

	"llm-gateway/internal/core"
	"llm-gateway/internal/limits"
)

// 프록시 설정(general_settings) 가운데 우리가 지원하는 칸만 다룬다. 지금은 본문 저장 스위치(store_prompts_in_spend_logs) 하나다.
// 대시보드 관리 설정의 Logging Settings 카드가 GET /config/list?config_type=general_settings 로 읽고 POST /config/update 로 쓴다.
// litellm 은 general_settings 의 다른 칸(보관 기간 등)도 받지만 우리에게 없는 기능이라 501 로 거절한다(조용히 무시하면 저장된 줄 안다)

const bodyLoggingDescription = "If True, stores request messages and responses in spend logs. Default is False."

// configList 는 GET /config/list 다. litellm 은 관리자·읽기 전용 관리자만 부른다
func (h *Handlers) configList(w http.ResponseWriter, r *http.Request) {
	if configType := r.URL.Query().Get("config_type"); configType != "general_settings" {
		validationError{{Type: "literal_error", Loc: []any{"query", "config_type"}, Msg: "Input should be 'general_settings'", Input: configType}}.write(w)
		return
	}
	stored, err := h.bodyLog.Stored(r.Context())
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	field := row{"field_name": limits.BodyLoggingField, "field_type": "Boolean", "field_description": bodyLoggingDescription,
		"field_value": nil, "stored_in_db": nil, "field_default_value": nil, "premium_field": false, "nested_fields": nil,
		"field_options": nil, "field_tab": nil, "source": "unset", "editable": true}
	if stored != nil {
		field["field_value"], field["stored_in_db"], field["source"] = *stored, true, "db"
	}
	core.WriteJSON(w, http.StatusOK, []row{field})
}

// updateConfig 는 POST /config/update 다. general_settings.store_prompts_in_spend_logs 만 바꿀 수 있다.
// litellm 처럼 값이 null 인 칸은 보내지 않은 것으로 본다
func (h *Handlers) updateConfig(w http.ResponseWriter, r *http.Request) {
	var req map[string]any
	if _, ok := requestBody(w, r, &req); !ok {
		return
	}
	var unsupported []string
	for section, value := range req {
		if section != "general_settings" && !isEmptyConfigValue(value) {
			unsupported = append(unsupported, section)
		}
	}
	general, _ := req["general_settings"].(map[string]any)
	for field, value := range general {
		if field != limits.BodyLoggingField && value != nil {
			unsupported = append(unsupported, "general_settings."+field)
		}
	}
	if len(unsupported) > 0 {
		slices.Sort(unsupported)
		detailError(http.StatusNotImplemented, "Proxy config "+strings.Join(unsupported, ", ")+" is not supported by this gateway").Write(w)
		return
	}
	value, present := general[limits.BodyLoggingField]
	if !present || value == nil {
		detailError(http.StatusBadRequest, "Nothing to update. Only general_settings."+limits.BodyLoggingField+" can be changed").Write(w)
		return
	}
	enabled, ok := value.(bool)
	if !ok {
		validationError{{Type: "bool_type", Loc: []any{"body", "general_settings", limits.BodyLoggingField}, Msg: "Input should be a valid boolean", Input: value}}.write(w)
		return
	}
	if err := h.bodyLog.Set(r.Context(), enabled); err != nil {
		h.internalError(w, r, err)
		return
	}
	h.logger.Info("요청·응답 본문 저장 설정을 바꿨다", "enabled", enabled, "by", principal(r.Context()).UserID)
	core.WriteJSON(w, http.StatusOK, row{"message": "Config updated successfully"})
}

func isEmptyConfigValue(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case map[string]any:
		return len(t) == 0
	case []any:
		return len(t) == 0
	}
	return false
}
