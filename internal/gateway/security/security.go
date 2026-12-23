package security

import (
	"context"
	"net"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct {
	gateway *gateway.Gateway
}

// Register registers security checks for chat app outbound URLs and exposed webhook listeners.
func Register(host *security.Security, apps *gateway.Gateway) {
	host.Register(checks{gateway: apps})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "gateway.connections", Title: "Chat app connections", Run: c.connections}}
}

// address reports whether setting configures an HTTP or WebSocket URL.
func address(setting config.Setting) bool {
	return slices.ContainsFunc(setting.Starts, func(start string) bool { return strings.HasPrefix(start, "http") || strings.HasPrefix(start, "ws") })
}

// listen reports whether setting configures a network bind address.
func listen(setting config.Setting) bool {
	name := setting.Key[strings.LastIndex(setting.Key, ".")+1:]
	return name == "listen" || strings.HasSuffix(name, "_listen")
}

// connections checks enabled chat apps for cleartext default URLs and publicly exposed HTTP listeners.
func (c checks) connections(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, app := range c.gateway.Access(cfg) {
		if !app.On {
			continue
		}
		section, ok := cfg.Section(gatewayconfig.Platform(app.Name))
		if !ok {
			continue
		}
		keyed := slices.ContainsFunc(section.Settings, func(s config.Setting) bool { return s.Secret && cfg.GetString(s.Key) != "" })
		for _, setting := range section.Settings {
			value := strings.TrimSpace(cfg.GetString(setting.Key))
			if value == "" {
				continue
			}
			source, _ := cfg.Source(setting)
			switch {
			// User-configured URLs are covered by the global URL check; inspect default URLs here for enabled apps.
			case address(setting) && source == config.FromDefault && security.Cleartext(value):
				finding := security.Finding{Key: setting.Key, Severity: security.Medium,
					Title: app.Title + " connects unencrypted at " + security.Shown(value),
					About: app.Title + " " + setting.Title + " defaults to plain HTTP or WebSocket to a remote host, sending chat traffic " +
						"unencrypted.",
					Fix: "Configure " + setting.Title + " with https:// or wss:// in " + app.Title + " settings, or forward " +
						"through an SSH tunnel to 127.0.0.1."}
				if keyed {
					finding.Severity = security.High
					finding.About = strings.Replace(finding.About, "sending chat traffic", "sending its credentials and chat traffic", 1)
				}
				out = append(out, finding)
			case listen(setting) && security.Listening(value):
				key, title := setting.Key, setting.Title
				_, port, err := net.SplitHostPort(value)
				if err != nil || port == "" {
					continue
				}
				local := "127.0.0.1:" + port
				written := strings.TrimSpace(cast.ToString(cfg.Written(setting.Key)))
				out = append(out, security.Finding{Key: setting.Key, Severity: security.Medium,
					Title: app.Title + " accepts remote HTTP webhooks unencrypted",
					About: app.Title + " " + title + " is set to " + written + ", exposing incoming requests on an unencrypted network port.",
					Fix: "Set " + title + " to " + local + " in " + app.Title + " settings and terminate HTTPS via a tunnel " +
						"or reverse proxy.",
					Repairs: "Sets " + title + " to " + local + ".",
					Repair: func(context.Context) (string, error) {
						if err := cfg.Set(key, local); err != nil {
							return "", err
						}
						return title + " set to " + local + "; takes effect on reconnect.", nil
					}})
			}
		}
	}
	return out, nil
}
