package provider

import (
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Efforts Meta's API takes in reasoning_effort, least first. It refuses none
var efforts = []string{"minimal", "low", "medium", "high", "xhigh"}

// shape puts reasoning_effort at the top of every body, where Meta's API takes it, whatever the facts say of the model's reasoning
func shape(call *provider.Call) (map[string]any, map[string]any) {
	return nil, call.Facts.ApplyRefused(map[string]any{provider.FieldReasoningEffort: effort(call.Facts, call.Ask)})
}

// effort returns the effort to send for the ask: minimal for reasoning turned off or asked none, the effort asked, or the model's stated
// default when none is asked, moved onto Meta's efforts, and medium for anything that lands off them. An effort the model's sources or a
// refusal rule out is moved onto the ones they name.
func effort(facts provider.Facts, ask provider.Ask) string {
	asked := strings.ToLower(strings.TrimSpace(ask.Effort))
	switch {
	case ask.Off || asked == "none":
		asked = "minimal"
	case asked == "":
		asked = strings.ToLower(strings.TrimSpace(facts.Reasoning.Default))
	}
	chosen := provider.ClampEffort(asked, efforts, nil)
	if !slices.Contains(efforts, chosen) {
		chosen = "medium"
	}
	if named := facts.EffortsFor(provider.FieldReasoningEffort); len(named) > 0 && !slices.Contains(named, chosen) {
		if moved := provider.ClampEffort(chosen, named, nil); slices.Contains(efforts, moved) {
			chosen = moved
		}
	}
	return chosen
}
