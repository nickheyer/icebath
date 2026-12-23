package provider

import (
	"maps"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// cloudHost is NVIDIA's hosted API domain that tracks application billing headers.
const cloudHost = "integrate.api.nvidia.com"

// messages strips name and tool_name from tool messages, which NIM's schema rejects.
func messages(_ *provider.Call, messages []map[string]any) []map[string]any {
	out := make([]map[string]any, len(messages))
	for i, m := range messages {
		out[i] = m
		_, name := m["name"]
		_, tool := m["tool_name"]
		if m["role"] == "tool" && (name || tool) {
			out[i] = maps.Clone(m)
			delete(out[i], "name")
			delete(out[i], "tool_name")
		}
	}
	return out
}

// headers adds the billing attribution header for requests to NVIDIA's hosted API.
func headers(call *provider.Call) map[string]string {
	if httpx.BaseHostMatches(call.Route.BaseURL, cloudHost) {
		return map[string]string{"X-BILLING-INVOKE-ORIGIN": "IcebathAgent"}
	}
	return nil
}
