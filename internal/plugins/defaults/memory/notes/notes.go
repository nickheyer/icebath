// Package notes registers built-in memory tools, prompt sections, lifecycle hooks, background reviews, and /refine.
package notes

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/memory/notes/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/memory/notes/prompt"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/memory/notes/runner"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/memory/notes/slash"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/memory/notes/tools"
)

func Register(registries *plugins.Registries) {
	registerAuxiliary(registries.Auxiliary, registries.Tools)
	reviews := runner.Register(registries.Runner, registries.Tools, registries.Sessions, registries.Provider, registries.Models)
	// Connect the review tracker so the memory host can query per-turn review signals.
	registries.Memory.Host().Reviewing(reviews)
	tools.Register(registries.Tools, registries.Memory, reviews)
	prompt.Register(registries.Prompt, registries.Memory)
	hooks.Register(registries.Hooks, registries.Memory, registries.Sessions, reviews)
	slash.Register(registries.Slash, registries.Memory, reviews)
}
