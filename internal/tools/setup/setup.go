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

// Which tools are ready to run vs still unconfigured. Unconfigured optional tools do not block setup completion.
func (s steps) look(_ context.Context, cfg *config.Config) firstrun.Found {
	defs, lacks := s.tools.Lacks(cfg)
	titles := tools.Groups(defs)
	off := cfg.GetStringSlice(toolsconfig.Disabled)
	var ready, lacking []string
	for i, def := range defs {
		if slices.Contains(off, def.Name) {
			continue
		}
		heading := cmp.Or(titles[def.Toolset], def.Label())
		if lacks[i] == "" {
			if !slices.Contains(ready, heading) {
				ready = append(ready, heading)
			}
			continue
		}
		if !slices.Contains(lacking, heading) {
			lacking = append(lacking, heading)
		}
	}
	if len(lacking) == 0 {
		return firstrun.Found{Done: true, Offers: ready, Said: "All enabled tools are ready."}
	}
	return firstrun.Found{Offers: ready,
		Said: strs.Capital(strs.And(lacking)) + " can be enabled once configured."}
}
