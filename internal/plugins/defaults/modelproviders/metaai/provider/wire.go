package provider

import (
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// efforts lists supported reasoning_effort values in ascending order; "none" is rejected.
var efforts = []string{"minimal", "low", "medium", "high", "xhigh"}

// shape sets top-level reasoning_effort on all requests to Meta's API.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	return nil, call.Facts.ApplyRefused(map[string]any{provider.FieldReasoningEffort: effort(call.Facts, call.Ask)})
}

// effort maps the requested or default reasoning effort onto Meta's supported values, falling back to "medium".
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
