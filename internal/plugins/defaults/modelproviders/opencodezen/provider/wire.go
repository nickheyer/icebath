package provider

import (
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// shape returns a chat request's reasoning fields for the ask, from the model's known facts: a thinking switch with the effort when a source
// lists a switch for the model, otherwise the reasoning_effort field. Efforts are moved onto those a source states, and a field the
// provider refused for the model is changed the way the refusal said.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	if call.Facts.Reasoning.Toggle {
		return provider.ThinkingToggle(call.Facts, call.Ask, false)
	}
	return provider.ChatReasoning(call.Facts, call.Ask), nil
}

// session returns the session OpenCode keeps a conversation's requests together under: the request's affinity key, or a one-off key for
// a request outside a session.
func session(call *provider.Call) map[string]string {
	key := call.Affinity
	if key == "" {
		key = "oneshot-" + strs.Random(8)
	}
	return map[string]string{"x-opencode-session": key}
}

// reserved lists the tool names OpenCode's backends keep for their own tools.
var reserved = []string{"web_search", "search_files"}
