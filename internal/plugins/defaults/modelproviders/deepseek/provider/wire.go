package provider

import "github.com/nickheyer/icebath/v2/internal/provider"

// shape returns DeepSeek's thinking switch with the effort at the top of the body, and thinking disabled when the request turns it off.
// It sends neither field for a model that a source describes as not reasoning, and the model's facts give the efforts it takes.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	return provider.ThinkingToggle(call.Facts, call.Ask, true)
}
