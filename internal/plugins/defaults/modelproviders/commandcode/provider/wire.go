package provider

import "github.com/lotekrelay/icebath/v2/internal/provider"

// shape returns top-level reasoning parameters using ThinkingToggle when supported, otherwise ChatReasoning.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	if call.Facts.Reasoning.Toggle {
		return provider.ThinkingToggle(call.Facts, call.Ask, true)
	}
	return nil, provider.ChatReasoning(call.Facts, call.Ask)
}
