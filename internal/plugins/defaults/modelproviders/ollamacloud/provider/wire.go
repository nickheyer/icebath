package provider

import (
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// shape returns the request's effort at the top of the body for a model Ollama says thinks: none when thinking is off, nothing when the
// request asks for nothing, otherwise the effort moved onto the reasoning levels Ollama lists for the model.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	return nil, provider.ChatReasoning(call.Facts, call.Ask)
}
