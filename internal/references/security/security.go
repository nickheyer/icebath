package security

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	referencesconfig "github.com/lotekrelay/icebath/v2/internal/references/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	// Gateway managing chat apps with @ reference support.
	chats *gateway.Gateway
}

// Register adds reference security checks.
func Register(host *security.Security, gw *gateway.Gateway) {
	host.Register(checks{chats: gw})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "references.outside", Title: "Files outside the session folder", Run: outside},
		{Name: "references.chats", Title: "Private URLs reachable from chat apps", Run: c.private},
	}
}

// outside flags configurations that read files outside the session folder without confirmation.
func outside(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(referencesconfig.Enabled) || cfg.GetString(referencesconfig.Outside) != referencesconfig.OutsideAllow {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "Files outside the session folder are attached without asking",
		About: "Any message in this app or a connected editor (including pasted text) can read any accessible file via @file, " +
			"such as keys and settings in your home directory.",
		Fix:     "Set Outside paths to Ask under References in /settings.",
		Repairs: "Sets Outside paths to Ask.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Change(referencesconfig.Outside, referencesconfig.OutsideAsk); err != nil {
				return "", err
			}
			return "Files outside the session folder now require confirmation before attaching.", nil
		}}}, nil
}

// private flags chat app access to private/internal network URLs via @url.
func (c checks) private(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(referencesconfig.Enabled) || !cfg.GetBool(referencesconfig.Chats) || !cfg.GetBool(webconfig.PrivateURLs) || c.chats == nil {
		return nil, nil
	}
	var apps []string
	c.chats.Apps(cfg, func(title string, set bool) {
		if set {
			apps = append(apps, title)
		}
	})
	if len(apps) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "Chat app users can fetch private network URLs",
		About: "Private addresses are enabled for web fetching, so anyone in " + strs.And(apps) + " can use @url to read local " +
			"services or internal network endpoints.",
		Fix:     "Disable Private under Web search in /settings, or disable In chat apps under References in /settings.",
		Repairs: "Disables In chat apps under References.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Change(referencesconfig.Chats, false); err != nil {
				return "", err
			}
			return "Chat app users can no longer attach @ references.", nil
		}}}, nil
}
