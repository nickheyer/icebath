package security

import (
	"context"
	"net"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/security"
)

type checks struct {
	gateway *gateway.Gateway
}

// How the chat apps of a profile that are on reach their services and take their posts: every address an app has by default that is plain
// HTTP or WebSocket on another computer, and every port of this computer an app takes posts on that other computers reach unencrypted
func Register(host *security.Security, apps *gateway.Gateway) {
	host.Register(checks{gateway: apps})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "gateway.connections", Title: "How chat apps connect", Run: c.connections}}
}

// Whether a setting of a chat app is an address of a service: one whose text starts with http or ws
func address(setting config.Setting) bool {
	return slices.ContainsFunc(setting.Starts, func(start string) bool { return strings.HasPrefix(start, "http") || strings.HasPrefix(start, "ws") })
}

// Whether a setting of a chat app is the address and port of this computer it takes the posts of its service on
func listen(setting config.Setting) bool {
	name := setting.Key[strings.LastIndex(setting.Key, ".")+1:]
	return name == "listen" || strings.HasSuffix(name, "_listen")
}

// Every chat app of the profile that is on, walked setting by setting: an address of its service it has by default that is plain on
// another computer sends what the app sends, its token or key with it where it keeps one, where others on the network read it; a port it
// takes posts on that other computers reach takes them unencrypted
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
			// An address the person wrote is told by the check of the addresses of every setting; one the app has by default only here,
			// where the app is known to be on
			case address(setting) && source == config.FromDefault && security.Cleartext(value):
				finding := security.Finding{Key: setting.Key, Severity: security.Medium,
					Title: app.Title + " is reached unencrypted at " + security.Shown(value),
					About: setting.Title + " of " + app.Title + " is plain HTTP or WebSocket on another computer, so the messages of its chats " +
						"cross the network where others on it read them.",
					Fix: "Give " + setting.Title + " an address that starts with https or wss in the settings of " + app.Title + ", or reach " +
						"the service through an SSH tunnel to its own 127.0.0.1."}
				if keyed {
					finding.Severity = security.High
					finding.About = strings.Replace(finding.About, "so the messages", "so the token or key it is reached with and the messages", 1)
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
					Title: app.Title + " takes posts from other computers over plain HTTP",
					About: title + " of " + app.Title + " is " + written + ", so the posts of its service, and whatever anyone else on the " +
						"network sends there, arrive unencrypted on a port others reach.",
					Fix: "Set " + title + " to " + local + " in the settings of " + app.Title + ", and forward the posts to it with a tunnel " +
						"or a proxy that adds HTTPS.",
					Repairs: "Sets " + title + " to " + local + ".",
					Repair: func(context.Context) (string, error) {
						if err := cfg.Set(key, local); err != nil {
							return "", err
						}
						return title + " is " + local + " now, taking hold as the app connects again.", nil
					}})
			}
		}
	}
	return out, nil
}
