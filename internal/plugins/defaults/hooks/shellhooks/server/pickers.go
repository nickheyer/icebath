package server

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	shellconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
)

// Pickers lists the tools a hook can match.
func (s *service) Pickers() []config.Picker {
	return []config.Picker{{Kind: shellconfig.PickTools, Custom: true, Search: true, Choices: s.verbs.pickTools}}
}

// pickTools lists the pattern that matches every tool, then by group and title each registered tool a session of cfg's profile can
// call: the shared tools and the profile's own, never a tool only another profile has, such as one of that profile's MCP servers.
func (v *Verbs) pickTools(_ context.Context, cfg *config.Config, _ config.PickerQuery) (config.PickerResult, error) {
	result := config.PickerResult{Options: []config.PickerOption{{Value: shellconfig.All, Title: "All tools", About: "Match every tool"}}}
	for _, t := range v.callable(cfg) {
		result.Options = append(result.Options, config.PickerOption{Value: t.name, Title: t.title, About: t.about, Group: t.group})
	}
	return result, nil
}
