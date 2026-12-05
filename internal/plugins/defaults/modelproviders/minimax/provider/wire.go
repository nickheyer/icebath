package provider

import (
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Hosts of MiniMax's APIs, global and China
var hosts = []string{"minimax.io", "minimaxi.com"}

// openAI reports whether the address is MiniMax's OpenAI compatible surface, its /v1 path on one of MiniMax's hosts.
func openAI(base string) bool {
	if provider.BasePath(base) != "/v1" {
		return false
	}
	for _, host := range hosts {
		if provider.BaseHostMatches(base, host) {
			return true
		}
	}
	return false
}

// shape returns the reasoning fields for a request to MiniMax's OpenAI compatible surface: reasoning split out of the answer text, and
// thinking switched to adaptive or off when asked. Nothing is sent for a model that a source says does not reason, and a field the provider
// refused is sent as the refusal taught. Requests over the Anthropic compatible surface carry the transport's own thinking fields.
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
