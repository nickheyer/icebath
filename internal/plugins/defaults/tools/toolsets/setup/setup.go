package setup

import (
	"maps"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/setup"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

// kept lists the default toolsets enabled on a fresh setup.
var kept = []string{"file", "terminal", "vision", "skills"}

type blank struct {
	tools *tools.Registry
}

// Register registers the first-run toolset defaults.
func Register(registry *setup.Registry, tl *tools.Registry) {
	registry.Register(blank{tools: tl})
}

func (blank) Steps(*config.Config) []setup.Step { return nil }

// Blank returns the default disabled tool list, leaving only core toolsets enabled.
func (b blank) Blank(cfg *config.Config) []setup.Blank {
	sets := b.tools.Sets(cfg)
	keep := map[string]bool{}
	for _, name := range kept {
		if set, ok := sets.Find(name); ok {
			for tool := range set.Tools {
				keep[tool] = true
			}
		}
	}
	off := map[string]bool{}
	for _, set := range sets.List() {
		for tool := range set.Tools {
			if !keep[tool] {
				off[tool] = true
			}
		}
	}
	if len(off) == 0 {
		return nil
	}
	return []setup.Blank{{Key: toolsconfig.Disabled, To: slices.Sorted(maps.Keys(off)), Title: "Tools",
		Said: "disabled except file, terminal, vision, and skills"}}
}
