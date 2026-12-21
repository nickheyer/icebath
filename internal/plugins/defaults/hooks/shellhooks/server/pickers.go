package server

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// Pickers lists the tools a hook can match.
func (s *service) Pickers() []config.Picker {
	return []config.Picker{{Kind: shellconfig.PickTools, Custom: true, Search: true, Choices: s.pickTools}}
}

// pickTools lists the pattern that matches every tool, then by group and name each registered tool a session of cfg's profile can
// call: the shared tools and the profile's own, never a tool only another profile has, such as one of that profile's MCP servers.
func (s *service) pickTools(_ context.Context, cfg *config.Config, _ config.PickerQuery) (config.PickerResult, error) {
	result := config.PickerResult{Options: []config.PickerOption{{Value: "*", Title: "All tools", About: "Match every tool"}}}
	if s.catalog == nil {
		return result, nil
	}
	defs := slices.DeleteFunc(s.catalog.Tools(), func(def tools.Def) bool { return def.Profile != "" && def.Profile != cfg.Profile() })
	groups := tools.Groups(defs)
	listed := make([]config.PickerOption, len(defs))
	for i, def := range defs {
		listed[i] = config.PickerOption{Value: def.Name, Title: cmp.Or(def.Title, def.Name), About: def.About,
			Group: cmp.Or(groups[def.Toolset], def.Group, def.Toolset, "Tools")}
	}
	slices.SortStableFunc(listed, func(a, b config.PickerOption) int {
		return cmp.Or(strings.Compare(strings.ToLower(a.Group), strings.ToLower(b.Group)), strings.Compare(a.Value, b.Value))
	})
	result.Options = append(result.Options, listed...)
	return result, nil
}
