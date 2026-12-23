package security

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	pauseconfig "github.com/lotekrelay/icebath/v2/internal/pause/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct {
	access *access.Access
}

// Register adds the chat pause permission check.
func Register(host *security.Security, engine *access.Access) {
	host.Register(checks{access: engine})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "pause.chats", Title: "Who can pause icebath from a chat", Run: c.chats}}
}

// chats warns when an open chat channel allows arbitrary users to run /pause and /unpause.
func (c checks) chats(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(pauseconfig.Chats) {
		return nil, nil
	}
	var out []security.Finding
	for _, opening := range c.access.Open(cfg) {
		if !opening.Commands {
			continue
		}
		app := opening.Title
		if app == "" {
			app = "Every chat app"
		}
		out = append(out, security.Finding{Key: opening.App + "/" + opening.Where, Severity: security.Medium,
			Title:   app + " allows anyone to pause icebath (" + opening.Where + ")",
			About:   "Any user in this chat can run /pause and /unpause to stop jobs, webhooks, and replies, or lift your stops.",
			Fix:     "Turn off From chat apps under Emergency stop in /settings, or restrict that chat's commands to approved users.",
			Repairs: "Turns off From chat apps under Emergency stop.",
			Repair: func(context.Context) (string, error) {
				return "Turned off From chat apps under Emergency stop.", cfg.Set(pauseconfig.Chats, false)
			}})
	}
	return out, nil
}
