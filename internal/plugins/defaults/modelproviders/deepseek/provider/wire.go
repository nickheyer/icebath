package provider

import "github.com/nickheyer/icebath/v2/internal/provider"

// shape maps reasoning settings to DeepSeek's thinking toggle and effort fields.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	return provider.ThinkingToggle(call.Facts, call.Ask, true)
}
