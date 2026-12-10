package provider

import "github.com/nickheyer/icebath/v2/internal/provider"

// DashScope parameters that retain reasoning tokens across multi-turn replays:
// preserve_thinking is used by DashScope models, and clear_thinking by third-party models.
const (
	preserveThinking = "preserve_thinking"
	clearThinking    = "clear_thinking"
)

// Shape enables DashScope reasoning retention for reasoning or unknown models,
// omitting any field previously rejected by the provider.
func Shape(call *provider.Call) (map[string]any, map[string]any) {
	if reasoning := call.Facts.Reasoning; reasoning.Known && !reasoning.Takes {
		return nil, nil
	}
	extra := map[string]any{}
	if call.Facts.Sends(preserveThinking) {
		extra[preserveThinking] = true
	}
	if call.Facts.Sends(clearThinking) {
		extra[clearThinking] = false
	}
	if len(extra) == 0 {
		return nil, nil
	}
	return extra, nil
}
