package provider

import (
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// shape returns the request's effort at the top of the body, where Meta's API takes it, moved onto the efforts known for the model.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	return nil, provider.ChatReasoning(call.Facts, call.Ask)
}
