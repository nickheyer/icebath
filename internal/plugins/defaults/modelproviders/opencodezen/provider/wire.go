package provider

import (
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// keyHeaders specifies x-api-key authentication for OpenCode's Anthropic Messages endpoint, built on first use.
var keyHeaders = sync.OnceValue(func() map[provider.APIMode]provider.KeyHeader {
	return map[provider.APIMode]provider.KeyHeader{provider.ModeAnthropicMessages: provider.KeyXAPIKey}
})

// shape builds reasoning parameters for a chat request using ThinkingToggle if supported, otherwise ChatReasoning.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	if call.Facts.Reasoning.Toggle {
		return provider.ThinkingToggle(call.Facts, call.Ask, false)
	}
	return provider.ChatReasoning(call.Facts, call.Ask), nil
}

// session returns the x-opencode-session header using the request affinity key or a generated oneshot ID.
func session(call *provider.Call) map[string]string {
	key := call.Affinity
	if key == "" {
		key = "oneshot-" + strs.Random(8)
	}
	return map[string]string{"x-opencode-session": key}
}

// reserved lists built-in tool names reserved by OpenCode backends.
var reserved = []string{"web_search", "search_files"}
