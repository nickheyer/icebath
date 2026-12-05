package provider

import "github.com/nickheyer/icebath/v2/internal/provider"

// DashScope compatible mode fields that ask the model to keep the reasoning in replayed turns: the field DashScope's own models read, and
// the inverse switch that models from some other makers read
const (
	preserveThinking = "preserve_thinking"
	clearThinking    = "clear_thinking"
)

// Shape asks DashScope to keep the reasoning in replayed turns, for a model that reasons or that no source describes. A field the
// provider refused for the model is left out, as the refusal taught.
func Shape(call *provider.Call) (map[string]any, map[string]any) {
	if reasoning := call.Facts.Reasoning; reasoning.Known && !reasoning.Takes {
		return nil, nil
	}
	extra := map[string]any{}
	if call.Facts.Sends(preserveThinking) {
		extra[preserveThinking] = true
	}
	if call.Facts.Sends(clearThinking) {
		extra[clearThinking] = false
	}
	if len(extra) == 0 {
		return nil, nil
	}
	return extra, nil
}
