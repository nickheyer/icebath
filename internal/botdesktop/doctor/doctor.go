package doctor

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/botdesktop"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	desktop *botdesktop.Desktop
}

// Register registers the agent desktop diagnostic check.
func Register(host *doctor.Doctor, bd *botdesktop.Desktop) {
	host.Register(checks{desktop: bd})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "botdesktop.desktop", Title: "Agent desktop", Area: doctor.AreaTools, Order: 55, Run: c.startable}}
}

// startable checks whether the configured desktop has all required dependencies installed.
func (c checks) startable(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if c.desktop.Resolve(cfg).Where == botdesktop.Refused {
		return nil, nil
	}
	standing, err := c.desktop.Status(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if !standing.Supported || standing.Installed {
		return nil, nil
	}
	fix := "Install the packages it needs with your distribution's package manager."
	if standing.Install != "" {
		fix = "Install them with /desktop install, or run: " + standing.Install
	}
	return []doctor.Finding{{Status: doctor.Note, Text: "Agent desktop is missing " + strs.And(standing.Missing), Key: "missing",
		Fix: fix}}, nil
}
