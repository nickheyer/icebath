package setup

import (
	"cmp"
	"context"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/setup"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type steps struct {
	tools *tools.Tools
}

// Registers the step of the tools: which the agent may use, and the keys and programs those that are on still lack
func Register(host *setup.Setup, tl *tools.Tools) {
	host.Register(steps{tools: tl})
}

func (s steps) Steps(*config.Config) []setup.Step {
	return []setup.Step{{Step: firstrun.Step{ID: "tools", Title: "Tools", Order: 70, Slash: "/tools",
		About: "What the agent may use, such as the web, a browser, images and code, and the keys or programs those that are on need."},
		Look: s.look}}
}

// Which tools that are on lack something to run, by the heading the app lists them under: a tool turned off lacks nothing it needs
func (s steps) look(_ context.Context, cfg *config.Config) firstrun.Found {
	defs, lacks := s.tools.Lacks(cfg)
	titles := tools.Groups(defs)
	off := cfg.GetStringSlice(toolsconfig.Disabled)
	var lacking []string
	for i, def := range defs {
		if lacks[i] == "" || slices.Contains(off, def.Name) {
			continue
		}
		if heading := cmp.Or(titles[def.Toolset], def.Label()); !slices.Contains(lacking, heading) {
			lacking = append(lacking, heading)
		}
	}
	if len(lacking) == 0 {
		return firstrun.Found{Done: true, Said: "Every tool that is on has what it needs."}
	}
	return firstrun.Found{Lacks: true, Said: strs.Capital(strs.AndMore(lacking, 4)) + " are on but lack a key or a program to run.",
		Offers: lacking}
}
