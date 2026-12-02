package doctor

import (
	"context"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	terminal *terminal.Terminal
}

// Registers the checks of the place the agent's commands run: what it needs, and the machine of a place off this computer
func Register(host *doctor.Doctor, tm *terminal.Terminal) {
	host.Register(checks{terminal: tm})
}

func (c checks) Checks(cfg *config.Config) []doctor.Check {
	out := []doctor.Check{{Name: "terminal.place", Title: "Where commands run", Area: doctor.AreaTools, Order: 20, Limit: 45 * time.Second,
		Run: c.place}}
	if backend, err := c.terminal.Configured(cfg); err == nil && backend.Remote {
		out = append(out, doctor.Check{Name: "terminal.machine", Title: "Machine commands run on", Area: doctor.AreaTools, Order: 21,
			Reach: doctor.Online, Limit: time.Minute, Run: c.machine})
	}
	return out
}

// Whether the place the profile's commands run is known and ready, each of its own checks that failed with what to do: a place the
// settings name that is none is set back to this computer on repair
func (c checks) place(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	backend, err := c.terminal.Configured(cfg)
	if err != nil {
		finding := doctor.Finding{Status: doctor.Fail, Text: "The agent's commands run nowhere", Detail: doctor.Said(err),
			Fix: "Choose where commands run in /sandbox.", Key: "unknown"}
		if variable := c.terminal.Holder(cfg); variable != "" {
			finding.Fix = "Set " + variable + " to a place icebath has, or take it out of the environment."
		} else {
			finding.Repair = func(context.Context) (string, error) {
				return "Commands run on this computer again.", cfg.Set(terminalconfig.Backend, "local")
			}
		}
		return []doctor.Finding{finding}, nil
	}
	place := c.terminal.Place(cfg, backend, "", false)
	var out []doctor.Finding
	for _, check := range place.Checks {
		if check.OK {
			continue
		}
		fix := check.Fix
		if fix == "" && check.Setting != "" {
			fix = "Change " + check.Setting + " in /sandbox."
		}
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: backend.Title + ": " + check.Label + " " + strs.Lower(check.State),
			Detail: check.Detail, Fix: strs.Full(fix), Key: "check:" + check.Label})
	}
	if place.State != terminal.Ready && len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: backend.Title + " can't run the agent's commands", Detail: place.Why,
			Fix: "Set it up in /sandbox, or choose another place there.", Key: "unready"})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Commands run in " + strs.Filled(backend.Where, backend.Title)})
	}
	return out, nil
}

// Whether the machine of a place off this computer answers a command
func (c checks) machine(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	backend, err := c.terminal.Configured(cfg)
	if err != nil || c.terminal.Check(cfg) != nil {
		return nil, nil
	}
	if machine := strings.TrimSpace(c.terminal.Probe(ctx, cfg, backend)); machine != "" {
		return []doctor.Finding{{Status: doctor.Good, Text: backend.Title + " answers", Detail: machine}}, nil
	}
	return []doctor.Finding{{Status: doctor.Fail, Text: "The machine of " + backend.Title + " does not answer a command", Key: "silent",
		Fix: "Check the address and the credentials of " + backend.Title + " in /sandbox, and that the machine is up."}}, nil
}
