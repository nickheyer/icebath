package provider

import "github.com/lotekrelay/icebath/v2/internal/provider"

// defaultReasoning defaults TokenHub to high reasoning effort when the request omits it.
func defaultReasoning(*provider.Call) provider.Ask {
	return *provider.Effort("high")
}

// shape maps the requested reasoning effort to the supported levels for the model.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	return nil, provider.ChatReasoning(call.Facts, call.Ask)
}
