package botdesktop

import (
	"context"
	"errors"
	"strings"

	bdconfig "github.com/lotekrelay/icebath/v2/internal/botdesktop/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
)

// Desktop placement targets.
const (
	// Runs on the server's computer.
	Gateway = "gateway"
	// Runs inside the agent's command sandbox.
	Terminal = "terminal"
	// Cannot run because the sandbox does not support the desktop and bot_desktop.placement keeps it off the server's computer.
	Refused = "refused"
)

// Placement describes where a profile's desktop runs and why if refused.
type Placement struct {
	Where, Backend, Reason string
}

// placement returns the normalized placement setting (defaulting to Auto).
func placement(cfg *config.Config) string {
	switch value := strings.ToLower(strings.TrimSpace(cfg.GetString(bdconfig.Placement))); value {
	case bdconfig.Terminal, bdconfig.Gateway:
		return value
	}
	return bdconfig.Auto
}

// Resolve determines where cfg's desktop should run without starting a sandbox.
func (d *Desktop) Resolve(cfg *config.Config) Placement {
	name := strings.ToLower(strings.TrimSpace(cfg.GetString(terminalconfig.Backend)))
	if name == "" || name == "local" {
		return Placement{Gateway, "local", "Agent commands run locally, so the agent desktop runs locally too."}
	}
	if placement(cfg) == bdconfig.Gateway {
		return Placement{Where: Gateway, Backend: name}
	}
	if backend, ok := d.terminal.Named(cfg, name); ok && backend.Streams {
		return Placement{Where: Terminal, Backend: name}
	}
	return Placement{Refused, name, "Agent commands run in " + d.title(cfg, name) + ", which has no desktop support. Running the desktop " +
		"on the server's computer would expose its screen and browser outside that sandbox, so set " + bdconfig.Placement + " to " +
		bdconfig.Gateway + " to allow it."}
}

// InSandbox reports whether cfg's desktop runs inside the agent's command sandbox.
func (d *Desktop) InSandbox(cfg *config.Config) bool {
	return d.Resolve(cfg).Where == Terminal
}

// sandbox acquires an active (or new, if create is true) terminal environment and runs work on it.
func (d *Desktop) sandbox(ctx context.Context, cfg *config.Config, create bool, work func(env terminal.Environment) error) error {
	lease := d.terminal.Held(cfg, "", "")
	if lease == nil && create {
		var err error
		if lease, err = d.terminal.Acquire(ctx, cfg, "", ""); err != nil {
			return err
		}
	}
	if lease == nil {
		return work(nil)
	}
	defer lease.Release()
	return work(lease.Env)
}

// errNoSandbox is returned when the sandbox backend fails to create an environment.
var errNoSandbox = errors.New("Could not start the command sandbox, so the agent desktop cannot run.")
