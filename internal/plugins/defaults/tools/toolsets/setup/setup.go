package setup

import (
	"maps"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/setup"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// Toolsets the blank slate keeps on, alpha's basics
var kept = []string{"file", "terminal", "vision", "skills"}

type blank struct {
	tools *tools.Registry
}

// Registers what the blank slate does of the tools: every tool off but those of the basics, files, the terminal, vision and skills
func Register(registry *setup.Registry, tl *tools.Registry) {
	registry.Register(blank{tools: tl})
}

func (blank) Steps(*config.Config) []setup.Step { return nil }

// Every tool of the profile outside the basics turned off, in the order of their names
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
		Said: "off but those of files, the terminal, vision and skills"}}
}
