package terminal

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	ironconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/terminal/sandbox"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Secret store the proxy fetches its keys from when the settings say bitwarden, by the name it registers with the secrets host
const Bitwarden = ironconfig.FromBitwarden

// The proxy as the terminal host reads it: no backends of its own, the egress every sandbox of the profile goes through. And as the
// profiles read it, a daemon that stops with its profile
type registrant struct {
	egress *Egress
	config *config.Config
}

func Register(registry *terminal.Registry, profiles *profile.Registry, cfg *config.Config, pk *packages.Registry, sources *secrets.Registry) *Egress {
	e := newEgress(registry.Host(), pk, sources)
	r := registrant{egress: e, config: cfg}
	registry.Register(r)
	profiles.Register(r)
	return e
}

// The docker or podman program the profile's sandboxes run on, found on the search path of its environment. Empty when there is none
func (e *Egress) Docker(cfg *config.Config) string {
	return sandbox.Docker(cfg, e.terminal.ChildEnv(cfg, nil))
}

func (registrant) Backends() []terminal.Backend { return nil }

// Variables of every provider key the proxy swaps on the wire and the other names each key goes by, sorted and each once: whether the
// proxy is on or off, no command of the profile gets such a key as itself, and a sandbox the proxy covers gets the proxy's token under
// the name instead
func (registrant) Withholds(*config.Config) []string {
	var names []string
	for _, p := range slices.Concat(bearers, headered) {
		names = append(append(names, p.env), p.aliases...)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// Stops the daemon of the deleted profile, whose folder goes with it
func (r registrant) Delete(name string) error {
	_, err := r.egress.Stop(r.config.In(name))
	return err
}

// Stops the daemon of a profile before its folder moves to a new name, where it starts again as a sandbox next needs it
func (r registrant) Stop(name string) error {
	return r.Delete(name)
}

// The profile's proxy: whether it is on and enforced, set up, running and where, its authority and the keys it swaps
func (r registrant) Proxy(cfg *config.Config) terminal.Proxy {
	proxy := terminal.Proxy{Enabled: cfg.GetBool(ironconfig.Enabled), Enforce: cfg.GetBool(ironconfig.Enforce)}
	if !proxy.Enabled {
		return proxy
	}
	status := r.egress.Status(context.Background(), cfg)
	proxy.Configured, proxy.Running, proxy.Port, proxy.CA = status.Configured(), status.PID != 0 && status.Listening, status.Port, status.Authority
	for _, m := range r.egress.Mappings(cfg) {
		proxy.Tokens = append(proxy.Tokens, terminal.ProxyToken{Name: m.Env, Aliases: m.Aliases, Token: m.Token})
	}
	return proxy
}

// Status of the profile's proxy as plain lines, the tokens masked unless asked to show them: what /egress shows
func (e *Egress) Text(ctx context.Context, cfg *config.Config, showTokens bool) string {
	status := e.Status(ctx, cfg)
	yes := func(yes bool) string {
		if yes {
			return "Yes"
		}
		return "No"
	}
	process := "Not running"
	if status.PID != 0 {
		process = fmt.Sprintf("Running as process %d", status.PID)
	}
	source := "Environment"
	if cfg.GetString(ironconfig.Source) == ironconfig.FromBitwarden {
		source = "Bitwarden"
	}
	enabled := cfg.GetBool(ironconfig.Enabled)
	lines := []string{"Key proxy", "",
		"Hide: " + strs.OnOff(enabled),
		"Program: " + cmp.Or(status.Binary, "Not installed"),
		"Version: " + cmp.Or(strings.TrimPrefix(status.Version, "v"), "Not known"),
		"Settings: " + cmp.Or(status.Config, "Not written yet"),
		"Certificate: " + cmp.Or(status.Authority, "Not made yet"),
		fmt.Sprintf("Port: %d", status.Port),
		"Process: " + process,
		"Listening: " + yes(status.Listening),
		"Source: " + source,
		"Required: " + strs.OnOff(cfg.GetBool(ironconfig.Enforce)),
		"Covers: Docker sandboxes only, in this release",
	}
	if mappings := e.Mappings(cfg); len(mappings) > 0 {
		lines = append(lines, "", "Tokens:")
		for _, m := range mappings {
			token := m.Token
			if !showTokens {
				token = redact.Ends(m.Token)
			}
			lines = append(lines, fmt.Sprintf("  - %s: %s, for %s", m.Env, token, strings.Join(m.Hosts, ", ")))
		}
	}
	if uncovered := Uncovered(cfg, nil); len(uncovered) > 0 {
		lines = append(lines, "", "Providers the proxy does not cover. Their real keys are still visible inside the sandbox:")
		for _, name := range uncovered {
			lines = append(lines, "  - "+name)
		}
	}
	switch {
	case enabled && !status.Configured():
		lines = append(lines, "", "It is not set up yet. Turn Hide off and on again in /proxy.")
	case enabled && !(status.PID != 0 && status.Listening):
		lines = append(lines, "", "It is not running. Start it in /proxy before you start Docker sandboxes.")
	}
	return strings.Join(lines, "\n")
}
