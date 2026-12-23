package terminal

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	ironconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/terminal/sandbox"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Bitwarden identifies the Bitwarden secret source.
const Bitwarden = ironconfig.FromBitwarden

// registrant connects the proxy to the terminal and profile registries.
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

// Docker returns the docker or podman executable path in the profile environment, or "" if unavailable.
func (e *Egress) Docker(cfg *config.Config) string {
	return sandbox.Docker(cfg, e.DockerEnv(cfg))
}

// DockerEnv returns the child environment used to invoke Docker or Podman.
func (e *Egress) DockerEnv(cfg *config.Config) map[string]string {
	return e.terminal.ChildEnv(cfg, nil)
}

func (registrant) Backends() []terminal.Backend { return nil }

// Withholds returns sorted provider API key variable names and aliases withheld from profile commands.
func (registrant) Withholds(*config.Config) []string {
	var names []string
	for _, p := range slices.Concat(bearers, headered) {
		names = append(append(names, p.env), p.aliases...)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// Delete stops the proxy daemon when a profile is deleted.
func (r registrant) Delete(name string) error {
	_, err := r.egress.Stop(r.config.In(name))
	return err
}

// Stop stops the proxy daemon before a profile directory is moved or renamed.
func (r registrant) Stop(name string) error {
	return r.Delete(name)
}

// Proxy returns the current proxy state and token mappings for cfg.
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

// Text formats key proxy status for /egress, masking tokens unless showTokens is true.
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
		lines = append(lines, "", "Uncovered providers. They sign requests or make short-lived tokens, so their real keys stay inside the sandbox:")
		for _, name := range uncovered {
			lines = append(lines, "  - "+name)
		}
	}
	switch {
	case enabled && !status.Configured():
		lines = append(lines, "", "Not configured yet. Run /egress setup.")
	case enabled && !(status.PID != 0 && status.Listening):
		lines = append(lines, "", "Not running. Run /egress start before launching Docker sandboxes.")
	}
	return strings.Join(lines, "\n")
}
