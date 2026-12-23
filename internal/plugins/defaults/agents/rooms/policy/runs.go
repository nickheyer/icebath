package policy

import (
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

// clarify names the tool that asks the user a question and waits for the answer. A room answers approvals only, so a member
// reply never offers it: the member asks its question in the reply instead of waiting out the clarify timeout unseen.
const clarify = "clarify"

// Overrides returns the profile settings a member reply runs under: the profile's disabled tools with the clarify tool added.
func Overrides(settings *config.Config) map[string]any {
	disabled := slices.Clone(settings.GetStringSlice(toolsconfig.Disabled))
	if !slices.Contains(disabled, clarify) {
		disabled = append(disabled, clarify)
	}
	return map[string]any{toolsconfig.Disabled: disabled}
}
