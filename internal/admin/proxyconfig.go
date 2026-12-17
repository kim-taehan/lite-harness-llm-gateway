package admin

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"

	"llm-gateway/internal/core"
	"llm-gateway/internal/inference"
	"llm-gateway/internal/limits"
)

// 프록시 설정(general_settings) 가운데 우리가 지원하는 칸만 다룬다. 지금은 본문 저장 스위치(store_prompts_in_spend_logs) 하나다.
// 대시보드 관리 설정의 Logging Settings 카드가 GET /config/list?config_type=general_settings 로 읽고 POST /config/update 로 쓴다.
// litellm 은 general_settings 의 다른 칸(보관 기간 등)도 받지만 우리에게 없는 기능이라 501 로 거절한다(조용히 무시하면 저장된 줄 안다)

const bodyLoggingDescription = "If True, stores request messages and responses in spend logs. Default is False."

// configList 는 GET /config/list 다. litellm 은 관리자·읽기 전용 관리자만 부른다
func (h *platformHandlers) configList(w http.ResponseWriter, r *http.Request) {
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

// updateConfig 는 POST /config/update 다. general_settings.store_prompts_in_spend_logs 와 router_settings 의 재시도·쿨다운·폴백 칸만 바꿀 수 있다.
// litellm 처럼 general_settings 의 값이 null 인 칸은 보내지 않은 것으로 본다(router_settings 의 null 은 기본값으로 되돌린다).
// 지원하지 않는 칸이 하나라도 있거나 값이 틀리면 아무것도 바꾸지 않는다
func (h *platformHandlers) updateConfig(w http.ResponseWriter, r *http.Request) {
	var req map[string]any
	if _, ok := requestBody(w, r, &req); !ok {
		return
	}
	var unsupported []string
	for section, value := range req {
		if section != "general_settings" && section != "router_settings" && !isEmptyConfigValue(value) {
			unsupported = append(unsupported, section)
		}
	}
	general, _ := req["general_settings"].(map[string]any)
	for field, value := range general {
		if field != limits.BodyLoggingField && value != nil {
			unsupported = append(unsupported, "general_settings."+field)
		}
	}
	router, _ := req["router_settings"].(map[string]any)
	routerUpdate, routerUnsupported := routerChanges(router)
	unsupported = append(unsupported, routerUnsupported...)
	if len(unsupported) > 0 {
		slices.Sort(unsupported)
		detailError(http.StatusNotImplemented, "Proxy config "+strings.Join(unsupported, ", ")+" is not supported by this gateway").Write(w)
		return
	}
	value, bodyLogging := general[limits.BodyLoggingField]
	bodyLogging = bodyLogging && value != nil
	if !bodyLogging && len(routerUpdate) == 0 {
		detailError(http.StatusBadRequest, "Nothing to update. Only general_settings."+limits.BodyLoggingField+" and router_settings "+
			strings.Join(inference.RouterSettingKeys, ", ")+" can be changed").Write(w)
		return
	}
	enabled, ok := value.(bool)
	if bodyLogging && !ok {
		validationError{{Type: "bool_type", Loc: []any{"body", "general_settings", limits.BodyLoggingField}, Msg: "Input should be a valid boolean", Input: value}}.write(w)
		return
	}
	// 두 설정을 한 트랜잭션으로 저장한다(라우터 설정의 값 검사도 이 안에서 일어난다). 실패하면 둘 다 바뀌지 않는다.
	// 저장 함수가 이 인스턴스의 캐시를 먼저 바꿔 두므로, 되돌려지면 캐시를 비워 DB 값을 다시 읽게 한다
	err := h.db.InTx(r.Context(), func(ctx context.Context) error {
		if len(routerUpdate) > 0 {
			if err := h.router.Update(ctx, routerUpdate); err != nil {
				return err
			}
		}
		if bodyLogging {
			return h.bodyLog.Set(ctx, enabled)
		}
		return nil
	})
	if err != nil {
		h.router.Invalidate()
		h.bodyLog.Invalidate()
		if errors.Is(err, inference.ErrRouterSettingInvalid) {
			detailError(http.StatusBadRequest, err.Error()).Write(w)
			return
		}
		h.internalError(w, r, err)
		return
	}
	by := principal(r.Context()).UserID
	if len(routerUpdate) > 0 {
		h.logger.Info("라우터 설정을 바꿨다", "fields", slices.Sorted(maps.Keys(routerUpdate)), "by", by)
	}
	if bodyLogging {
		h.logger.Info("요청·응답 본문 저장 설정을 바꿨다", "enabled", enabled, "by", by)
	}
	core.WriteJSON(w, http.StatusOK, row{"message": "Config updated successfully"})
}

// configUpdateTargets 는 /config/update 감사 기록의 대상이다. 바꾼 설정 묶음 이름(general_settings·router_settings)이다
func configUpdateTargets(_ *http.Request, req map[string]any, _ map[string]any) []string {
	var targets []string
	for _, section := range []string{"general_settings", "router_settings"} {
		if value, ok := req[section]; ok && !isEmptyConfigValue(value) {
			targets = append(targets, section)
		}
	}
	return targets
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
