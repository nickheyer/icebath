package provider

import "github.com/nickheyer/icebath/v2/internal/provider"

// defaultReasoning asks Upstage for medium reasoning when a request asks none and no source says the model takes none.
func defaultReasoning(call *provider.Call) provider.Ask {
	if call.Facts.Reasoning.Known && !call.Facts.Reasoning.Takes {
		return provider.Ask{}
	}
	return *provider.Effort("medium")
}

// shape returns the reasoning_effort field for the ask, moved onto the efforts a source states for the model.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	return nil, provider.ChatReasoning(call.Facts, call.Ask)
}
