package provider

import "github.com/nickheyer/icebath/v2/internal/provider"

// shape returns the relay's thinking switch and effort for the request. The relay treats effort none as its own level that also turns
// thinking off, so an ask for effort none sends both. The model's facts give the efforts it takes, and a refused effort teaches the
// rest.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	extra, top := provider.ThinkingToggle(call.Facts, call.Ask, true)
	if ask := call.Ask; ask.Set && !ask.Off && ask.Effort == "none" && extra != nil {
		if level := call.Facts.ApplyRefused(map[string]any{provider.FieldReasoningEffort: "none"}); len(level) > 0 {
			top = level
		}
	}
	return extra, top
}
