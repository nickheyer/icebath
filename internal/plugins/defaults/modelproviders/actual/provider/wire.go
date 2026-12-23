package provider

import "github.com/lotekrelay/icebath/v2/internal/provider"

// shape returns the relay's thinking toggle and reasoning effort. Because the relay treats effort "none" as turning thinking off,
// requesting "none" sends both, respecting any refused effort parameters.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	extra, top := provider.ThinkingToggle(call.Facts, call.Ask, true)
	if ask := call.Ask; ask.Set && !ask.Off && ask.Effort == "none" && extra != nil {
		if level := call.Facts.ApplyRefused(map[string]any{provider.FieldReasoningEffort: "none"}); len(level) > 0 {
			top = level
		}
	}
	return extra, top
}
