package botdesktop

import (
	"context"
	"errors"
	"strings"

	bdconfig "github.com/nickheyer/icebath/v2/internal/botdesktop/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
)

// Desktop placement targets.
const (
	// Runs on the local host.
	Gateway = "gateway"
	// Runs inside the terminal sandbox.
	Terminal = "terminal"
	// Cannot run because the sandbox does not support the desktop and local fallback is disabled.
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
	title := name
	if backend, ok := d.terminal.Named(cfg, name); ok {
		title = backend.Title
	}
	return Placement{Refused, name, "Agent commands run in " + title + ", which does not support the agent desktop yet. Running locally would " +
		"expose the screen and browser outside your chosen sandbox, so set Location in /desktop to Local to allow it."}
}

// InSandbox reports whether cfg's desktop runs inside the terminal sandbox.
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
