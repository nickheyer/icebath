package provider

import (
	"maps"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Hostname for Moonshot's coding endpoint.
const codingHost = "api.kimi.com"

// coding declares the coding host as a Messages address wherever /coding appears in the address.
var coding = provider.Endpoint{Hosts: []string{codingHost}, Match: codingPath, Mode: provider.ModeAnthropicMessages}

// codingPath reports whether address names the coding path, lowercasing like Python's str.lower so a dotted capital I never matches i.
func codingPath(address string) bool {
	lowered := strings.ToLower(strings.ReplaceAll(jsonx.PyStrip(address), "\u0130", "i\u0307"))
	return strings.Contains(strings.TrimRight(lowered, "/"), "/coding")
}

// shape configures thinking mode parameters, requesting keep="all" when enabled unless previously refused by the model.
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

// headers sets the User-Agent expected by Moonshot's coding endpoint.
func headers(call *provider.Call) map[string]string {
	if httpx.BaseHostMatches(call.Route.BaseURL, codingHost) {
		return map[string]string{"User-Agent": "claude-code/0.1.0"}
	}
	return nil
}

// Key prefix of Moonshot's coding plan. Only the coding endpoint accepts these keys
const codingKey = "sk-kimi-"

// Moonshot's coding endpoint, which uses the Anthropic Messages API.
const codingEndpoint = "https://api.kimi.com/coding"

// codingRoute routes coding-plan keys (sk-kimi-) to the Anthropic-compatible coding endpoint unless a custom base URL is set.
func codingRoute(r provider.Route, _ config.View) provider.Route {
	if !r.Address.Set && strings.HasPrefix(strings.TrimSpace(r.APIKey), codingKey) {
		r.BaseURL, r.Mode = codingEndpoint, provider.ModeAnthropicMessages
	}
	return r
}

// keyHeaders configures x-api-key authentication for Moonshot's Anthropic Messages endpoint, built on first use.
var keyHeaders = sync.OnceValue(func() map[provider.APIMode]provider.KeyHeader {
	return map[provider.APIMode]provider.KeyHeader{provider.ModeAnthropicMessages: provider.KeyXAPIKey}
})
