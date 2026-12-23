package provider

import (
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Vercel AI Gateway host, which accepts the nested reasoning object for all models.
const gatewayHost = "ai-gateway.vercel.sh"

// defaultReasoning returns medium reasoning effort on the Vercel gateway or for models known to support reasoning.
func defaultReasoning(call *provider.Call) provider.Ask {
	if httpx.BaseHostMatches(call.Route.BaseURL, gatewayHost) || call.Facts.Reasoning.Takes {
		return *provider.Effort("medium")
	}
	return provider.Ask{}
}

// shape returns the gateway's nested reasoning payload for the requested effort.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	return provider.NestedReasoning(call.Facts, call.Ask), nil
}
