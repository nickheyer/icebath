package provider

import (
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Host of Vercel's gateway, which takes the reasoning object for every model it serves
const gatewayHost = "ai-gateway.vercel.sh"

// defaultReasoning returns the reasoning for a request without a reasoning ask: medium on Vercel's gateway, and medium at another address
// for a model that a source says reasons. Otherwise it returns an empty ask.
func defaultReasoning(call *provider.Call) provider.Ask {
	if httpx.BaseHostMatches(call.Route.BaseURL, gatewayHost) || call.Facts.Reasoning.Takes {
		return *provider.Effort("medium")
	}
	return provider.Ask{}
}

// shape returns the gateway's reasoning object for the ask: enabled with the effort, or enabled false to turn reasoning off. Nothing for
// a model that a source describes as not reasoning.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	return provider.NestedReasoning(call.Facts, call.Ask), nil
}
