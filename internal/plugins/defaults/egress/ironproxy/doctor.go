package ironproxy

import (
	"context"
	"strconv"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	ironconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/terminal"
)

type checks struct {
	egress *terminal.Egress
}

func registerDoctor(registry *doctor.Registry, egress *terminal.Egress) {
	registry.Register(checks{egress: egress})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "egress.proxy", Title: "Key proxy", Area: doctor.AreaTools, Order: 25, Limit: time.Minute, Run: c.proxy}}
}

// Whether the key proxy the profile turned on is set up and runs, as Docker sandboxes need it to reach the providers: one that does not run
// is started on repair
func (c checks) proxy(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(ironconfig.Enabled) {
		return nil, nil
	}
	standing := c.egress.Status(ctx, cfg)
	switch {
	case !standing.Configured():
		return []doctor.Finding{{Status: doctor.Fail, Text: "The key proxy is turned on but not set up", Key: "unset",
			Fix: "Turn Hide off and on again in /proxy."}}, nil
	case standing.PID == 0 || !standing.Listening:
		return []doctor.Finding{{Status: doctor.Fail, Text: "The key proxy is turned on but does not run", Key: "stopped",
			Fix: "Start it in /proxy before you start Docker sandboxes, or let the doctor start it.",
			Repair: func(ctx context.Context) (string, error) {
				started, err := c.egress.Start(ctx, cfg, terminal.Start{Install: true})
				if err != nil {
					return "", err
				}
				return "Started the key proxy on port " + strconv.Itoa(started.Port), nil
			}}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "The key proxy runs", Detail: "port " + strconv.Itoa(standing.Port)}}, nil
}
