package provider

import (
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// shape returns the request's effort at the top of the body, moved onto the efforts known for the model. Nothing is sent when the
// request asks for nothing or a source says the model does not reason.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	return nil, provider.ChatReasoning(call.Facts, call.Ask)
}
