package ironproxy

import (
	"context"
	"errors"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	ironterminal "github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/terminal"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/slash"
)

type commands struct {
	config   *config.Config
	egress   *ironterminal.Egress
	sessions *sessions.Registry
}

func registerSlash(registry *slash.Registry, cfg *config.Config, egress *ironterminal.Egress, stores *sessions.Registry) {
	registry.Register(commands{config: cfg, egress: egress, sessions: stores})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "egress", Aliases: []string{"proxy"}, Usage: "[status]", Help: "Show key proxy status", Run: c.status,
		UiAction: slash.OpenView("egress")}}
}

func (c commands) status(ctx context.Context, call *slash.Call) (string, error) {
	if argument := strings.ToLower(strings.TrimSpace(call.Argument)); argument != "" && argument != "status" {
		return "", errors.New("/egress accepts no arguments or \"status\".\nUsage: /egress [status]")
	}
	cfg, err := c.sessions.Profile(ctx, c.config, call.SessionID)
	if err != nil {
		return "", err
	}
	return c.egress.Text(ctx, cfg, false), nil
}
