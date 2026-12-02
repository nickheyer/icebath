package setup

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/setup"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type steps struct {
	terminal *terminal.Terminal
}

// Registers the step of where the agent's commands run: this computer, a container, a server over SSH or a sandbox in the cloud
func Register(host *setup.Setup, tm *terminal.Terminal) {
	host.Register(steps{terminal: tm})
}

func (s steps) Steps(*config.Config) []setup.Step {
	return []setup.Step{{Step: firstrun.Step{ID: "terminal", Title: "Where commands run", Order: 60, Slash: "/sandbox",
		About: "Where the agent runs the commands it writes: this computer, a container that keeps them away from it, a server over SSH " +
			"or a sandbox in the cloud."}, Look: s.look}}
}

// Where the profile's commands run and whether that place is one icebath has; a place it does not have lacks what the setting names
func (s steps) look(_ context.Context, cfg *config.Config) firstrun.Found {
	backend, err := s.terminal.Configured(cfg)
	if err != nil {
		return firstrun.Found{Lacks: true, Said: strs.Full(err.Error())}
	}
	said := "Commands run on " + backend.Title
	if backend.Isolated {
		said += ", away from this computer"
	}
	return firstrun.Found{Done: true, Said: said + "."}
}
