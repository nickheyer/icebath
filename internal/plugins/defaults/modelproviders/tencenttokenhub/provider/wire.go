package provider

import "github.com/nickheyer/icebath/v2/internal/provider"

// defaultReasoning asks TokenHub for high reasoning when a request asks none.
func defaultReasoning(*provider.Call) provider.Ask {
	return *provider.Effort("high")
}

// shape returns the reasoning_effort field for the ask, moved onto the efforts a source states for the model.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	return nil, provider.ChatReasoning(call.Facts, call.Ask)
}
