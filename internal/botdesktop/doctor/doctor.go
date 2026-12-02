package doctor

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/botdesktop"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	desktop *botdesktop.Desktop
}

// Registers the check of the agent desktop of the profile, which computer use and a browser with a window run on
func Register(host *doctor.Doctor, bd *botdesktop.Desktop) {
	host.Register(checks{desktop: bd})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "botdesktop.desktop", Title: "Agent desktop", Area: doctor.AreaTools, Order: 55, Run: c.startable}}
}

// Whether the agent desktop can start where the settings place it: the programs it lacks, with the command that installs them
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
	fix := "Install what it lacks in /desktop."
	if standing.Install != "" {
		fix = "Install what it lacks in /desktop, or with: " + standing.Install
	}
	return []doctor.Finding{{Status: doctor.Note, Text: "The agent desktop can't start, as it lacks " + strs.And(standing.Missing), Key: "missing",
		Fix: fix}}, nil
}
