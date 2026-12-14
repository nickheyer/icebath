package ironproxy

import (
	"context"
	"strconv"
	"strings"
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

// proxy verifies that the enabled key proxy is configured and listening for Docker sandboxes.
func (c checks) proxy(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(ironconfig.Enabled) {
		return nil, nil
	}
	standing := c.egress.Status(ctx, cfg)
	switch {
	case !standing.Configured():
		return []doctor.Finding{{Status: doctor.Fail, Text: "Key proxy is enabled but not configured", Key: "unset",
			Fix: "Toggle Hide off and back on in /proxy."}}, nil
	case standing.PID == 0 || !standing.Listening:
		return []doctor.Finding{{Status: doctor.Fail, Text: "Key proxy is enabled but not running", Key: "stopped",
			Fix: "Start it in /proxy before launching Docker sandboxes, or run doctor repair.",
			Repair: func(ctx context.Context) (string, error) {
				bitwarden := strings.EqualFold(strings.TrimSpace(cfg.GetString(ironconfig.Source)), ironconfig.FromBitwarden)
				started, err := c.egress.Start(ctx, cfg, terminal.Start{Install: true, Bitwarden: bitwarden, Fallback: cfg.GetBool(ironconfig.Fallback)})
				if err != nil {
					return "", err
				}
				return "Started key proxy on port " + strconv.Itoa(started.Port), nil
			}}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Key proxy is running", Detail: "port " + strconv.Itoa(standing.Port)}}, nil
}
