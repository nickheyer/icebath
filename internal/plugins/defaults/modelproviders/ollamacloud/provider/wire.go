package provider

import (
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// shape maps requested reasoning effort to top-level chat parameters when supported by the model.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	return nil, provider.ChatReasoning(call.Facts, call.Ask)
}
