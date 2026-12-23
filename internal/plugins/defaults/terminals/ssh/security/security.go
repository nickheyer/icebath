package security

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	sshconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/ssh/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
)

type checks struct{}

// Register adds SSH security checks for key permissions and root login.
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "ssh.login", Title: "SSH authentication", Run: login}}
}

// login flags SSH private keys accessible by other users and SSH sessions configured as root.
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
				Title: "SSH key for " + host + " is readable by others",
				About: reach.Subject() + " can " + reach.Said() + " " + key + " and use it to access " + host + " as you.",
				Fix:   "Restrict " + key + " permissions to your user only.", Repairs: "Restricts " + key + " to owner read/write only.",
				Repair: func(context.Context) (string, error) {
					if err := security.Private(key); err != nil {
						return "", err
					}
					return "Restricted " + key + " to owner-only access.", nil
				}})
		}
	}
	if strings.EqualFold(strings.TrimSpace(cfg.GetString(sshconfig.User)), "root") {
		out = append(out, security.Finding{Key: "root", Severity: security.Medium, Title: "The agent's commands run as root on " + host,
			About: "Commands execute as root on " + host + ", giving any injected command full control of the host.",
			Fix:   "Configure an unprivileged account in the SSH terminal User setting for " + host + "."})
	}
	return out, nil
}
