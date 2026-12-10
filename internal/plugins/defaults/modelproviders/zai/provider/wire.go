package provider

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// classify reads the kind's code for a refused request parameter, 1210, which names no field, as the shared code of an unsupported
// parameter, so a helper call that sent an output cap sends it again without the cap, as a vision model of the kind refuses one
func classify(failure *provider.APIError) {
	if strings.TrimSpace(failure.Code) == "1210" {
		failure.Code = "unsupported_parameter"
	}
}

// shape returns Z.AI's thinking switch for the ask, keeping replayed reasoning, with reasoning_effort when a source states the efforts the
// model takes. Nothing is sent when the request asks nothing, when a source says the model does not reason, or when it can't turn reasoning
// off and the ask turns it off. A field the provider refused for the model is changed the way the refusal said.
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
