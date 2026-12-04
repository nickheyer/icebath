package security

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	ircconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/irc/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

type checks struct{}

// What makes the nick of a profile on IRC unsafe: a server reached unencrypted, and people let in by a nick anyone can take
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "irc.connection", Title: "How IRC is reached", Run: connection},
		{Name: "irc.nicks", Title: "People let in on IRC", Run: nicks},
	}
}

// Whether the profile has IRC turned on with a server
func on(cfg *config.Config) bool {
	return cfg.GetBool(gatewayconfig.Enabled(ircconfig.Name)) && strings.TrimSpace(cfg.GetString(ircconfig.Server)) != ""
}

// Whether the connection to the IRC server is unencrypted on another computer: the passwords of the server and of NickServ, and every
// message, cross the network where others read them
func connection(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	server := strings.TrimSpace(cfg.GetString(ircconfig.Server))
	if !on(cfg) || cfg.GetBool(ircconfig.TLS) || httpx.Loopback(server) {
		return nil, nil
	}
	finding := security.Finding{Severity: security.Medium, Title: "IRC traffic is unencrypted",
		About: "TLS is disabled. Chat messages are sent to " + server + " unencrypted and can be intercepted.",
		Fix:   "Enable TLS in IRC settings and use the server's TLS port, usually 6697."}
	if cfg.GetString(ircconfig.ServerPassword) != "" || cfg.GetString(ircconfig.NickServPassword) != "" {
		finding.Severity = security.High
		finding.About = "TLS is disabled. Server and NickServ passwords and chat messages are sent to " + server + " unencrypted and can be intercepted."
	}
	_, setting, _ := cfg.Setting(ircconfig.TLS)
	if source, _ := cfg.Source(setting); source != config.FromEnvironment {
		finding.Repairs = "Enables TLS. Set the server's TLS port if it differs from the current port."
		finding.Repair = func(context.Context) (string, error) {
			if err := cfg.Set(ircconfig.TLS, true); err != nil {
				return "", err
			}
			return "IRC connects encrypted from its next connection.", nil
		}
	}
	return []security.Finding{finding}, nil
}

// Whether people are let in on IRC by their nick: anyone who takes a nick the lists name, where the network does not guard it with
// NickServ, passes for that person and drives the agent
func nicks(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !on(cfg) {
		return nil, nil
	}
	listed := append(cfg.GetStringSlice(accessconfig.Of(ircconfig.Key, accessconfig.AllowFrom)),
		cfg.GetStringSlice(accessconfig.Of(ircconfig.Key, accessconfig.GroupAllowFrom))...)
	if len(listed) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "IRC lets people in by a nick anyone can take",
		About: "The lists of IRC name " + strings.Join(listed, ", ") + ", and on a network that does not guard nicks, whoever takes one of " +
			"them while its owner is away passes for that person and drives the agent.",
		Fix: "Use a network whose services keep nicks to their owners, and have the people you let in register theirs, or let them in on " +
			"another chat app."}}, nil
}
