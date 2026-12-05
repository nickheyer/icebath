package provider

import "github.com/nickheyer/icebath/v2/internal/provider"

// shape returns the request's effort as reasoning_effort, the OpenAI compatible chat field. The value "none" turns reasoning off. It
// returns nothing when the request asks nothing or a source says the model does not reason, and it applies what an earlier refusal
// taught.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	return nil, provider.ChatReasoning(call.Facts, call.Ask)
}
