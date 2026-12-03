package security

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	sshconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/ssh/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
)

type checks struct{}

// What makes the machine the agent's commands run on over SSH unsafe to hand them: a key others can read, and commands that run as root
// there
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "ssh.login", Title: "How commands sign in by SSH", Run: login}}
}

// Whether the key the commands sign in with is readable by others, who then sign in to that machine as the person, and whether they sign
// in as root, so a tricked command takes that whole machine
func login(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	host := strings.TrimSpace(cfg.GetString(sshconfig.Host))
	if !strings.EqualFold(strings.TrimSpace(cfg.GetString(terminalconfig.Backend)), "ssh") || host == "" {
		return nil, nil
	}
	var out []security.Finding
	if key := cfg.GetPath(sshconfig.KeyFile); key != "" {
		reach, err := security.Others(key)
		if err != nil {
			return nil, err
		}
		if reach.Read || reach.Write {
			out = append(out, security.Finding{Key: "key", Severity: security.High,
				Title: "Others can read the key commands sign in to " + host + " with",
				About: reach.Subject() + " may " + reach.Said() + " " + key + ", and with it sign in to " + host + " as you.",
				Fix:   "Let only you read " + key + ".", Repairs: "Lets only you read and change " + key + ".",
				Repair: func(context.Context) (string, error) {
					if err := security.Private(key); err != nil {
						return "", err
					}
					return "Only you may read " + key + " now.", nil
				}})
		}
	}
	if strings.EqualFold(strings.TrimSpace(cfg.GetString(sshconfig.User)), "root") {
		out = append(out, security.Finding{Key: "root", Severity: security.Medium, Title: "The agent's commands run as root on " + host,
			About: "They sign in to " + host + " as root, so a command the agent was tricked into changes anything of that machine.",
			Fix:   "Sign in to " + host + " as an ordinary user, set in User of the settings of the SSH terminal."})
	}
	return out, nil
}
