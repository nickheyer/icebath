package provider

import (
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// shape returns reasoning request fields for LM Studio. It uses the generic nested
// object until model reasoning metadata is known, then clamps top-level reasoning_effort.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	facts := call.Facts
	if !facts.Reasoning.Known {
		return provider.NestedReasoning(facts, call.Ask), nil
	}
	reasoned := facts.Reasoned(call.Ask, provider.ChatFields)
	switch {
	case !reasoned.Send:
		return nil, nil
	case reasoned.Off:
		return nil, facts.ApplyRefused(map[string]any{provider.FieldReasoningEffort: "none"})
	case len(facts.EffortsFor(provider.FieldReasoningEffort)) == 0:
		return nil, facts.ApplyRefused(map[string]any{provider.FieldReasoningEffort: "medium"})
	case reasoned.Effort != "":
		return nil, facts.ApplyRefused(map[string]any{provider.FieldReasoningEffort: reasoned.Effort})
	}
	return nil, nil
}
