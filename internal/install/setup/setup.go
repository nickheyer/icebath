package setup

import (
	"context"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/setup"
	"github.com/lotekrelay/icebath/v2/pkg/firstrun"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type steps struct {
	serving *server.Server
	daemon  *install.Daemon
}

// Register registers the first-run setup step for the background service of the daemon's settings folder, which serving serves.
func Register(host *setup.Setup, serving *server.Server, d *install.Daemon) {
	host.Register(steps{serving: serving, daemon: d})
}

func (s steps) Steps(*config.Config) []setup.Step {
	return []setup.Step{{Step: firstrun.Step{ID: "background", Title: "Background service", Order: 85, Ways: []string{firstrun.Full},
		Slash: "/service",
		Scope: firstrun.ScopeHost,
		About: "Keeps the server, its chat apps and its scheduled jobs running in the background, and can start it when you sign in."},
		Look: s.look, Prove: s.prove}}
}

// look reports whether the background service is installed and running, or what to do where this computer has no service manager.
func (s steps) look(ctx context.Context, _ *config.Config, caller setup.Caller) firstrun.Found {
	if !caller.Here {
		return firstrun.Found{Absent: true}
	}
	standing := s.daemon.Look(ctx)
	switch {
	case standing.Refusal != nil:
		return firstrun.Found{Lacks: true, Said: standing.Refusal.Said}
	case !standing.Installed && standing.Managed != "":
		// A declarative configuration writes the service, so the person turns it on there rather than with /service.
		return firstrun.Found{Said: strings.Join(standing.Notes, " ")}
	case !standing.Installed && standing.Backend == "":
		return firstrun.Found{Said: standing.Unavailable}
	case !standing.Installed:
		return firstrun.Found{Said: "Not installed. Install and start it with /service install --start."}
	}
	unit := standing.Unit
	switch unit.State {
	case install.UnitRunning, install.UnitStarting:
		said := "Installed and running as " + unit.Said() + "."
		if len(standing.Notes) > 0 {
			said += " " + standing.Notes[0]
		}
		return firstrun.Found{Done: true, Said: said}
	case install.UnitFailed:
		return firstrun.Found{Lacks: true, Said: "Installed as " + unit.Said() + ", but its last run failed. Start it again with /service start " +
			"once the cause is fixed."}
	}
	return firstrun.Found{Lacks: true, Said: "Installed as " + unit.Said() + " but not running. Start it with /service start."}
}

// prove starts an installed service that is stopped and reports what the service manager said. A running service is proved by the
// server it runs answering, never by a restart, which would end the work under way and the windows attached to it. Chat apps follow
// settings changes in the running server, so nothing needs a restart to take effect. A refusal that needs another account or an
// administrator is reported as what to do, not as a failure of the check.
func (s steps) prove(ctx context.Context, _ *config.Config, caller setup.Caller) (setup.Proof, error) {
	if !caller.Here {
		return setup.Proof{}, setup.ErrHostOnly
	}
	standing := s.daemon.Look(ctx)
	if standing.Refusal != nil {
		return setup.Proof{Said: standing.Refusal.Said}, nil
	}
	if !standing.Installed {
		if standing.Managed != "" {
			return setup.Proof{Said: strings.Join(standing.Notes, " ")}, nil
		}
		if standing.Backend == "" {
			return setup.Proof{Said: standing.Unavailable}, nil
		}
		return setup.Proof{Said: "The background service is not installed. Install and start it with /service install --start."}, nil
	}
	if standing.Unit.State == install.UnitRunning || standing.Unit.State == install.UnitStarting {
		seen := s.serving.Identity()
		switch seen.State {
		case server.StateReady:
			return setup.Proof{Worked: true, Said: strs.Capital(standing.Unit.Said()) + " runs the icebath server, which answers at " +
				seen.Address + "."}, nil
		case server.StateStarting:
			return setup.Proof{Said: strs.Capital(standing.Unit.Said()) + " is starting the icebath server. Check again in a moment."}, nil
		}
		return setup.Proof{Said: strs.Capital(standing.Unit.Said()) + " runs, but the icebath server of this settings folder is " +
			seen.State + "."}, nil
	}
	// Starting the stopped service is held as DaemonService.Start holds it.
	if err := server.Demand(ctx, server.CanLower, "Starting the background service"); err != nil {
		return setup.Proof{}, err
	}
	unit, lines, err := s.daemon.Start(ctx)
	if refusal, ok := errors.AsType[*install.Refusal](err); ok {
		return setup.Proof{Said: refusal.Said}, nil
	}
	if err != nil {
		return setup.Proof{}, err
	}
	return setup.Proof{Worked: true, Said: strs.Capital(strings.Join(append(lines, "The service is "+unit.Said()+"."), " "))}, nil
}
