package provider

import "github.com/nickheyer/icebath/v2/internal/provider"

// shape returns the request's reasoning fields: the thinking switch with the effort at the top of the body for a model whose facts list an
// on and off switch, otherwise reasoning_effort, the OpenAI compatible chat field. It applies what an earlier refusal taught.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	if call.Facts.Reasoning.Toggle {
		return provider.ThinkingToggle(call.Facts, call.Ask, true)
	}
	return nil, provider.ChatReasoning(call.Facts, call.Ask)
}
