package security

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	ircconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/irc/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

type checks struct{}

// Register adds IRC security checks to registry.
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "irc.connection", Title: "IRC connection security", Run: connection},
		{Name: "irc.nicks", Title: "IRC nickname allowlist", Run: nicks},
	}
}

// on reports whether IRC is enabled with a configured server.
func on(cfg *config.Config) bool {
	return cfg.GetBool(gatewayconfig.Enabled(ircconfig.Name)) && strings.TrimSpace(cfg.GetString(ircconfig.Server)) != ""
}

// connection warns when IRC connects to a non-loopback server without TLS.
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
			return "Enabled TLS for future IRC connections.", nil
		}
	}
	return []security.Finding{finding}, nil
}

// nicks warns when IRC access control relies on nicknames without network-level enforcement.
func nicks(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !on(cfg) {
		return nil, nil
	}
	listed := append(cfg.GetStringSlice(accessconfig.Of(ircconfig.Key, accessconfig.AllowFrom)),
		cfg.GetStringSlice(accessconfig.Of(ircconfig.Key, accessconfig.GroupAllowFrom))...)
	if len(listed) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "IRC allowlist relies on unauthenticated nicknames",
		About: "The IRC allowlist includes " + strings.Join(listed, ", ") + ". On a network without NickServ enforcement, anyone claiming " +
			"one of those nicknames can impersonate that user and control the agent.",
		Fix: "Use an IRC network with registered nickname enforcement (NickServ), require users to register their nicks, or use " +
			"another chat platform."}}, nil
}
