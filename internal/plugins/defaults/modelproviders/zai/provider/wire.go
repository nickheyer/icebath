package provider

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// classify maps Z.AI error code 1210 to "unsupported_parameter" so callers can retry without unsupported parameters such as max_tokens
// on vision models.
func classify(failure *provider.APIError) {
	if strings.TrimSpace(failure.Code) == "1210" {
		failure.Code = "unsupported_parameter"
	}
}

// shape builds Z.AI thinking and reasoning_effort request fields for call, respecting model capabilities and previously refused fields.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	reasoned := call.Facts.Reasoned(call.Ask, provider.ToggleFields)
	if !reasoned.Send {
		return nil, nil
	}
	if reasoned.Off {
		return call.Facts.ApplyRefused(map[string]any{provider.FieldThinking: map[string]any{"type": "disabled"}}), nil
	}
	extra := call.Facts.ApplyRefused(map[string]any{provider.FieldThinking: map[string]any{"type": "enabled", "clear_thinking": false}})
	if reasoned.Effort == "" || len(call.Facts.EffortsFor(provider.FieldReasoningEffort)) == 0 {
		return extra, nil
	}
	return extra, call.Facts.ApplyRefused(map[string]any{provider.FieldReasoningEffort: reasoned.Effort})
}
