package provider

import (
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// MiniMax API hostnames for global and China regions.
var hosts = []string{"minimax.io", "minimaxi.com"}

// openAI reports whether base points to MiniMax's OpenAI-compatible /v1 endpoint.
func openAI(base string) bool {
	if httpx.BasePath(base) != "/v1" {
		return false
	}
	for _, host := range hosts {
		if httpx.BaseHostMatches(base, host) {
			return true
		}
	}
	return false
}

// shape sets reasoning_split and thinking parameters for MiniMax's OpenAI-compatible /v1 endpoint.
// Anthropic-compatible endpoints use native thinking fields directly.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	facts := call.Facts
	if !openAI(call.Route.BaseURL) || facts.Reasoning.Known && !facts.Reasoning.Takes {
		return nil, nil
	}
	extra := map[string]any{"reasoning_split": true}
	switch reasoned := facts.Reasoned(call.Ask, provider.ToggleFields); {
	case reasoned.Send && reasoned.Off:
		extra[provider.FieldThinking] = map[string]any{"type": "disabled"}
	case reasoned.Send:
		extra[provider.FieldThinking] = map[string]any{"type": "adaptive"}
	}
	extra = facts.ApplyRefused(extra)
	if len(extra) == 0 {
		return nil, nil
	}
	return extra, nil
}
