package provider

import (
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// shape returns the request's reasoning: the generic nested reasoning object while LM Studio has not stated the model's reasoning,
// otherwise the effort at the top, moved onto the options LM Studio lists for the model. A model with an on and off switch and no
// effort options is sent medium for on, the word LM Studio takes for it.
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
