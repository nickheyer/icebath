package security

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	referencesconfig "github.com/nickheyer/icebath/v2/internal/references/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	// Chat apps of the profiles, whose people may attach with @
	chats *gateway.Gateway
}

// What the @ references of a message may reach: files outside a session's folder read without asking, and pages of private networks
// people in chat apps can have read
func Register(host *security.Security, gw *gateway.Gateway) {
	host.Register(checks{chats: gw})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "references.outside", Title: "Files outside a session's folder", Run: outside},
		{Name: "references.chats", Title: "Pages people in chat apps can have read", Run: c.private},
	}
}

// Whether a file outside the session's folder is attached without anyone asked
func outside(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(referencesconfig.Enabled) || cfg.GetString(referencesconfig.Outside) != referencesconfig.OutsideAllow {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "Files outside a session's folder are attached without asking",
		About: "Whatever writes a message in this app or a code editor, a pasted text among them, can have the agent read any file you can " +
			"read by naming it with @file, such as keys and settings elsewhere in your home.",
		Fix:     "Set Paths outside the folder to Ask first under References in /settings.",
		Repairs: "Sets Paths outside the folder to Ask first.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Change(referencesconfig.Outside, referencesconfig.OutsideAsk); err != nil {
				return "", err
			}
			return "A file outside a session's folder is attached once you allow it now.", nil
		}}}, nil
}

// Whether people who write in the chat apps set up can have pages of private and internal networks read with @url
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
	return []security.Finding{{Severity: security.Medium, Title: "People in chat apps can have pages of private networks read",
		About: "Private addresses are allowed for web pages, so whoever may write in " + strs.And(apps) + " can have icebath read pages " +
			"of this computer and of the networks it is on, such as a router or a service that trusts its own network, with @url.",
		Fix:     "Turn off Private under Web search in /settings, or turn off In chat apps under References in /settings.",
		Repairs: "Turns off In chat apps under References.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Change(referencesconfig.Chats, false); err != nil {
				return "", err
			}
			return "People in chat apps no longer attach with @.", nil
		}}}, nil
}
