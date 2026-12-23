package security

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct {
	access *access.Access
}

// Register registers the open-access security check for enabled chat apps.
func Register(host *security.Security, engine *access.Access) {
	host.Register(checks{access: engine})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "access.open", Title: "Chat app access", Run: c.open}}
}

// open flags enabled chat apps that allow arbitrary senders, bots, or unrestricted commands.
func (c checks) open(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, o := range c.access.Open(cfg) {
		title := o.Key
		if _, setting, ok := cfg.Setting(o.Key); ok && setting.Title != "" {
			title = setting.Title
		}
		finding := security.Finding{Key: o.Key, Severity: security.High, Title: "Open access " + o.Where,
			About:   "Anyone who messages there can interact with the agent, which can read/write files and run commands with your profile tools.",
			Fix:     "Allow only specific users with /pairing add, and reset " + title + " with /settings " + o.Key + ".",
			Repairs: "Resets " + title + " so only listed or approved users have access.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(o.Key, o.Closed); err != nil {
					return "", err
				}
				return "Access " + o.Where + " is now restricted to listed or approved users.", nil
			}}
		switch {
		case o.Bots:
			finding.Severity = security.Medium
			finding.Title = "All bots allowed " + o.Where
			finding.About = "All messages from other bots in this chat are answered, so an untrusted or prompt-injected bot could drive the agent."
			finding.Fix = "In " + o.Title + " settings, respond to other bots only when mentioned or never."
			finding.Repairs = "Configures " + o.Title + " to answer other bots only when mentioned."
		case o.Direct:
			finding.Severity = security.Critical
		}
		if o.Commands && !o.Bots {
			finding.About += " Users can also run any chat command, including /yolo (disabling confirmation for risky commands), because command admins are unrestricted."
		}
		out = append(out, finding)
	}
	return out, nil
}
