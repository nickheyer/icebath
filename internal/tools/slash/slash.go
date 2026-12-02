package slash

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// The command of the tools screen whose holes are filled here, and the words of its usage that turn tools on and off
const (
	command = "tools"
	enable  = "enable"
	disable = "disable"
)

type filler struct {
	tools *tools.Tools
}

// Registers what fills the holes of /tools as a person completes its line: the tools and toolsets it turns on or off, the groups of tools
// and the places a person sets the tools of
func Register(host *slash.Slash, t *tools.Tools) {
	host.Register(filler{tools: t})
}

func (filler) Commands(*config.Config) []slash.Command { return nil }

// After enable, the toolsets and the tools that are off, after disable those that are on, none named on the line yet; the groups of tools
// by their titles, which open the page of one; the places a person sets the tools of, by their names
func (f filler) Fill(_ context.Context, ask slash.Ask) ([]slash.Value, bool) {
	if ask.Command != command || ask.Config == nil {
		return nil, false
	}
	var out []slash.Value
	switch strings.ToLower(ask.Hole) {
	case "tool or group":
		on := slices.Contains(ask.Words, enable)
		if !on && !slices.Contains(ask.Words, disable) {
			return nil, true
		}
		off := map[string]bool{}
		for _, name := range ask.Config.GetStringSlice(toolsconfig.Disabled) {
			off[name] = true
		}
		defs := f.tools.Of(ask.Config)
		groups := tools.Groups(defs)
		named := func(name string) bool {
			return slices.ContainsFunc(ask.Words, func(word string) bool { return strings.EqualFold(word, name) })
		}
		var sets, each []slash.Value
		seen := map[string]bool{}
		for _, def := range defs {
			if def.Toolset != "" && !seen[def.Toolset] && !named(def.Toolset) {
				seen[def.Toolset] = true
				sets = append(sets, slash.Value{Text: def.Toolset, About: "every tool of " + cmp.Or(groups[def.Toolset], def.Toolset)})
			}
			// Enable offers the tools that are off, disable those that are on
			if off[def.Name] == on && !named(def.Name) {
				each = append(each, slash.Value{Text: def.Name, About: def.Label()})
			}
		}
		out = append(sets, each...)
	case "group":
		for _, standing := range f.tools.Standings(ask.Config) {
			if !standing.Group.Elsewhere {
				out = append(out, slash.Value{Text: standing.Group.Title, About: standing.State})
			}
		}
	case "place":
		for _, place := range f.tools.Places() {
			out = append(out, slash.Value{Text: place.Surface, About: place.Title})
		}
	default:
		return nil, false
	}
	return out, true
}
