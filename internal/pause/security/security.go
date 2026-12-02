package security

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	pauseconfig "github.com/nickheyer/icebath/v2/internal/pause/config"
	"github.com/nickheyer/icebath/v2/internal/security"
)

type checks struct {
	access *access.Access
}

// Registers the check of who may pause icebath from a chat app
func Register(host *security.Security, engine *access.Access) {
	host.Register(checks{access: engine})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "pause.chats", Title: "Who can pause icebath from a chat", Run: c.chats}}
}

// A chat app that lets in whoever writes with every command while the emergency stop may be used from chats: any stranger there can stop
// every job, webhook and reply of icebath, or lift a stop a person put in force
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
			Title: app + " lets anyone pause icebath, " + opening.Where,
			About: "Whoever writes there may run every command, /pause and /unpause among them, so a stranger can stop every job, " +
				"webhook and reply of icebath, or lift a stop you put in force.",
			Fix:     "Turn off From chat apps under Emergency stop in /settings, or keep the commands of that chat to the people you name.",
			Repairs: "Turns off From chat apps under Emergency stop.",
			Repair: func(context.Context) (string, error) {
				return "Turned off From chat apps under Emergency stop.", cfg.Set(pauseconfig.Chats, false)
			}})
	}
	return out, nil
}
