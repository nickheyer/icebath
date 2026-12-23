package provider

import "github.com/lotekrelay/icebath/v2/internal/provider"

// defaultReasoning defaults Upstage to medium reasoning effort unless the model does not support reasoning.
func defaultReasoning(call *provider.Call) provider.Ask {
	if call.Facts.Reasoning.Known && !call.Facts.Reasoning.Takes {
		return provider.Ask{}
	}
	return *provider.Effort("medium")
}

// shape maps the requested reasoning effort to the supported levels for the model.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	return nil, provider.ChatReasoning(call.Facts, call.Ask)
}
