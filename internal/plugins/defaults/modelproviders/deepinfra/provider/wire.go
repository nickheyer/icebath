package provider

import "github.com/nickheyer/icebath/v2/internal/provider"

// shape returns the request's effort as reasoning_effort at the top of the body. The value "none" is the only way to turn thinking off,
// and a request without a reasoning ask sends nothing.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	return nil, provider.ChatReasoning(call.Facts, call.Ask)
}
