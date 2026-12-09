package provider

import (
	"maps"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Host of Moonshot's coding endpoint, which takes requests from coding agents
const codingHost = "api.kimi.com"

// shape returns the request's thinking switch and effort. Thinking turned on asks the provider to keep every replayed reasoning block,
// and a provider that refuses the keep field learns to drop it.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	extra, top := provider.ThinkingToggle(call.Facts, call.Ask, false)
	if thinking, ok := extra[provider.FieldThinking].(map[string]any); ok && thinking["type"] == "enabled" {
		thinking = maps.Clone(thinking)
		thinking["keep"] = "all"
		extra[provider.FieldThinking] = thinking
		extra = call.Facts.ApplyRefused(extra)
	}
	return extra, top
}

// User agent the coding endpoint takes
func headers(call *provider.Call) map[string]string {
	if httpx.BaseHostMatches(call.Route.BaseURL, codingHost) {
		return map[string]string{"User-Agent": "claude-code/0.1.0"}
	}
	return nil
}

// Key prefix of Moonshot's coding plan. Only the coding endpoint accepts these keys
const codingKey = "sk-kimi-"

// Moonshot's coding endpoint, which speaks the Anthropic Messages API
const codingEndpoint = "https://api.kimi.com/coding"

// A coding plan key goes to the coding endpoint over the Anthropic Messages API, unless the provider is set to its own address
func codingRoute(r provider.Route, _ config.View) provider.Route {
	if !r.Address.Set && strings.HasPrefix(strings.TrimSpace(r.APIKey), codingKey) {
		r.BaseURL, r.Mode = codingEndpoint, provider.ModeAnthropicMessages
	}
	return r
}

// keyHeaders gives the header Moonshot's Anthropic Messages API, the coding endpoint's, reads a key from, x-api-key. Its chat completions
// API and its models listing read a bearer token
var keyHeaders = map[provider.APIMode]provider.KeyHeader{provider.ModeAnthropicMessages: provider.KeyXAPIKey}
