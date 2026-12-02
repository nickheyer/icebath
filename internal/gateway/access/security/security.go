package security

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	"github.com/nickheyer/icebath/v2/internal/security"
)

type checks struct {
	access *access.Access
}

// Who may write to the agent on the chat apps of a profile: every place an app that is on lets in whoever writes
func Register(host *security.Security, engine *access.Access) {
	host.Register(checks{access: engine})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "access.open", Title: "Who may write on chat apps", Run: c.open}}
}

// Every place a chat app of the profile lets in whoever writes: strangers who write directly drive the agent, so they are critical, those
// in a chat of several people that is open are a little less so, and other bots answered whatever they write less again
func (c checks) open(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, o := range c.access.Open(cfg) {
		title := o.Key
		if _, setting, ok := cfg.Setting(o.Key); ok && setting.Title != "" {
			title = setting.Title
		}
		finding := security.Finding{Key: o.Key, Severity: security.High, Title: "Anyone who writes is let in " + o.Where,
			About: "Whoever writes there talks to the agent, which reads and writes files and runs commands as you with the tools the " +
				"profile gives it.",
			Fix: "Let in only the people you mean, listed in the settings of the chat apps or approved with /pairing, and set " + title +
				" back.",
			Repairs: "Sets " + title + " back, so only people listed or approved get in there.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(o.Key, o.Closed); err != nil {
					return "", err
				}
				return "Only people listed or approved get in " + o.Where + " now.", nil
			}}
		switch {
		case o.Bots:
			finding.Severity = security.Medium
			finding.Title = "Every bot that writes is answered " + o.Where
			finding.About = "Other bots in a chat with this one are answered whatever they write, so one that a stranger runs, or one tricked " +
				"by a message, can drive the agent there."
			finding.Fix = "Answer other bots only when they name this one, or not at all, in the settings of " + o.Title + "."
			finding.Repairs = "Has " + o.Title + " answer other bots only when they name this one."
		case o.Direct:
			finding.Severity = security.Critical
		}
		if o.Commands && !o.Bots {
			finding.About += " They may run every command of the chat too, such as /yolo, which has the agent stop asking before risky " +
				"commands, since the settings name nobody who alone may."
		}
		out = append(out, finding)
	}
	return out, nil
}
