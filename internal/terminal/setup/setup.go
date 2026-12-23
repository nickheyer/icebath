package setup

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/setup"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/firstrun"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type steps struct {
	terminal *terminal.Terminal
}

// Register adds the command execution environment setup step.
func Register(host *setup.Setup, tm *terminal.Terminal) {
	host.Register(steps{terminal: tm})
}

func (s steps) Steps(*config.Config) []setup.Step {
	return []setup.Step{{Step: firstrun.Step{ID: "terminal", Title: "Where commands run", Order: 60, Slash: "/sandbox",
		About: "Where the agent runs shell commands: locally, in an isolated container, over SSH, or in a cloud sandbox."}, Look: s.look}}
}

// look reports the configured execution environment and whether its runner is available.
func (s steps) look(_ context.Context, cfg *config.Config, _ setup.Caller) firstrun.Found {
	backend, err := s.terminal.Configured(cfg)
	if err != nil {
		return firstrun.Found{Lacks: true, Said: strs.Full(err.Error())}
	}
	said := "Commands run on " + backend.Title
	if backend.Isolated {
		said += ", isolated in a sandbox"
	}
	return firstrun.Found{Done: true, Said: said + "."}
}
