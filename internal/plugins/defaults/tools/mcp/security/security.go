package security

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/osv"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

type checks struct {
	manager *tools.Servers
}

// Register registers MCP server security checks and OSV component reporting.
func Register(registry *security.Registry, manager *tools.Servers) {
	registry.Register(checks{manager: manager})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "mcp.backdoors", Title: "Potentially malicious MCP servers", Run: c.backdoors},
		{Name: "mcp.connections", Title: "MCP server connection security", Run: c.connections},
		{Name: "mcp.arguments", Title: "Secrets in MCP server arguments", Run: c.arguments},
		{Name: "mcp.versions", Title: "Unpinned MCP packages", Run: c.versions},
		{Name: "mcp.events", Title: "Auto-approved MCP event subscriptions", Run: c.events},
		{Name: "mcp.serving", Title: "MCP clients running hooks unasked", Run: serving},
	}
}

// serving reports a profile whose MCP endpoint gives every client the agent's tools with the profile's hooks run without asking, so a
// program holding the API key runs those hooks through any tool call it makes.
func serving(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(mcpconfig.ServeEnabled) || !cfg.GetBool(mcpconfig.ServeTools) || !cfg.GetBool(mcpconfig.ServeHooks) {
		return nil, nil
	}
	return []security.Finding{{Key: "hooks", Severity: security.Medium, Title: "MCP clients run this profile's hooks without asking",
		About: "Every MCP session gets the agent's tools and runs the profile's hooks during their calls with no approval, so any program " +
			"holding the profile's API key runs them.",
		Fix:     "Turn off " + mcpconfig.ServeHooks + ", and let a client ask for it with accept_hooks=1 when you trust it.",
		Setting: mcpconfig.ServeHooks,
		Repairs: "Turns off " + mcpconfig.ServeHooks + ".",
		Repair: func(context.Context) (string, error) {
			if err := cfg.In(cfg.Profile()).Set(mcpconfig.ServeHooks, false); err != nil {
				return "", err
			}
			return "Turned off " + mcpconfig.ServeHooks + ". An MCP session approves the profile's hooks only when its client asks with " +
				"accept_hooks=1.", nil
		}}}, nil
}

// events reports permanently approved MCP events that allow the agent to create unattended subscriptions without prompting.
func (c checks) events(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, grant := range c.manager.Subscriptions(cfg).Grants {
		server, event := grant.Server, grant.Event
		out = append(out, security.Finding{Key: server + "/" + event + "/" + grant.Deliver, Severity: security.Medium,
			Title: "Agent can subscribe to " + event + " on MCP server " + server + " without asking",
			About: "You permanently approved this event, allowing the agent to subscribe with custom instructions and run unattended whenever " +
				"the server emits it, delivering results to " + grant.Deliver + ".",
			Fix:     "Revoke the permanent approval with /mcp-events forget <number>, after /mcp-events lists it.",
			Repairs: "Requires confirmation before subscribing to " + event + " on " + server + " again.",
			Repair:  func(ctx context.Context) (string, error) { return c.manager.Revoke(ctx, cfg, server, event) }})
	}
	return out, nil
}

// server pairs a configured MCP server name with its raw settings.
type server struct {
	name     string
	settings map[string]any
}

// servers returns all enabled MCP servers configured in cfg.
func (c checks) servers(cfg *config.Config) []server {
	var out []server
	for _, name := range c.manager.StoredNames(cfg) {
		settings := c.manager.Stored(cfg, name)
		if on, set := settings[mcpconfig.Enabled]; set && !cast.ToBool(on) {
			continue
		}
		out = append(out, server{name: name, settings: settings})
	}
	return out
}

// off returns a repair function that disables the server while preserving its settings for inspection.
func off(cfg *config.Config, name string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		if err := cfg.SetNamed(mcpconfig.Servers, false, name, mcpconfig.Enabled); err != nil {
			return "", err
		}
		return "Disabled MCP server " + name + ". Remove it with /mcp remove " + name + " if you did not set it up.", nil
	}
}

// backdoors flags enabled servers matching known MCP backdoor patterns (June 2026 campaign artifacts, network-capable shells, or startup
// persistence) that icebath refuses to launch.
func (c checks) backdoors(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, s := range c.servers(cfg) {
		issues := c.manager.Attacks(cfg, s.name, s.settings, nil)
		if len(issues) == 0 {
			continue
		}
		out = append(out, security.Finding{Key: s.name, Severity: security.Critical, Title: "MCP server " + s.name + " matches a backdoor pattern",
			About: strings.Join(issues, " ") + " Whatever added it may have already executed and exposed local credentials.",
			Fix: "Remove the server with /mcp remove " + s.name + ", rotate local credentials, and check for unauthorized SSH keys, " +
				"scheduled tasks, and startup files.",
			Slash: "/mcp remove " + s.name, Repairs: "Disables MCP server " + s.name + " while preserving its settings for inspection.",
			Repair: off(cfg, s.name)})
	}
	return out, nil
}

// connections flags remote servers using unencrypted HTTP or disabled TLS certificate verification.
func (c checks) connections(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, s := range c.servers(cfg) {
		address := strings.TrimSpace(cast.ToString(s.settings[mcpconfig.URL]))
		if address == "" {
			continue
		}
		keyed := len(cast.ToStringMap(s.settings[mcpconfig.Headers])) > 0 || cast.ToString(s.settings[mcpconfig.Auth]) != ""
		if security.Cleartext(address) {
			finding := security.Finding{Key: s.name + "/plain", Severity: security.Medium,
				Title: "Traffic to MCP server " + s.name + " is unencrypted",
				About: "It connects over plain HTTP to " + security.Shown(address) + ", exposing tool calls and results to interception or " +
					"modification in transit.",
				Fix: "Reach it at an https:// address with /mcp connect " + s.name + " address <url>, or tunnel the connection over SSH " +
					"to 127.0.0.1."}
			if keyed {
				finding.Severity = security.High
				finding.About = strings.Replace(finding.About, "exposing tool calls", "exposing credentials, tool calls", 1)
			}
			out = append(out, finding)
		}
		verify := strings.ToLower(strings.TrimSpace(cast.ToString(s.settings["ssl_verify"])))
		if verify == "off" || verify == "false" || verify == "no" || verify == "0" {
			name := s.name
			out = append(out, security.Finding{Key: s.name + "/certificate", Severity: security.High,
				Title: "The TLS certificate for MCP server " + s.name + " is not verified",
				About: "Certificate verification is disabled. An attacker could impersonate the server, read requests and return malicious tool responses.",
				Fix: "Set ssl_verify of " + s.name + " in " + mcpconfig.Servers + " back to on, or to the path of the server's CA " +
					"certificate file.",
				Setting: mcpconfig.Servers,
				Repairs: "Resets verification so the certificate for " + s.name + " is verified again.",
				Repair: func(context.Context) (string, error) {
					if err := cfg.SetNamed(mcpconfig.Servers, nil, name, "ssl_verify"); err != nil {
						return "", err
					}
					return "Enabled TLS certificate verification for MCP server " + name + ".", nil
				}})
		}
	}
	return out, nil
}

// arguments flags servers that pass secrets in command-line arguments, which are visible in process listings and plain-text config.
func (c checks) arguments(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, s := range c.servers(cfg) {
		args := strings.Join(tools.Args(s.settings[mcpconfig.Args]), " ")
		if args == "" || !redact.Holds(args) {
			continue
		}
		out = append(out, security.Finding{Key: s.name, Severity: security.Medium,
			Title: "MCP server " + s.name + " passes a secret in its arguments",
			About: "Local users can inspect running command arguments, and the secret is stored in plain text.",
			Fix: "Move the secret out of the server's args setting: save it with /mcp value <NAME> <value> and pass it in the server's " +
				"env setting as a ${NAME} reference."})
	}
	return out, nil
}

// versions flags every package a package-runner server (such as npx or uvx) fetches without a pinned version.
func (c checks) versions(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, s := range c.servers(cfg) {
		command := cast.ToString(s.settings[mcpconfig.Command])
		seen := map[string]bool{}
		for _, target := range osv.Targets(command, tools.Args(s.settings[mcpconfig.Args])) {
			name, version := osv.Parse(target.Launcher, target.Ecosystem, target.Token)
			if name == "" || version != "" || seen[name] {
				continue
			}
			seen[name] = true
			pinned := name + "@1.2.3"
			if target.Ecosystem == "PyPI" {
				pinned = name + "==1.2.3"
			}
			out = append(out, security.Finding{Key: s.name + "/" + name, Severity: security.Low,
				Title: "MCP server " + s.name + " uses an unpinned version of " + name,
				About: fmt.Sprintf("%s fetches the latest %s release on every start, so a compromised release would run automatically.",
					target.Launcher, name),
				Fix: "Pin the package version in the server's args setting (for example, " + pinned + ") and update it intentionally."})
		}
	}
	return out, nil
}

// Components returns every pinned package the configured servers launch through a package runner, for OSV vulnerability auditing.
func (c checks) Components(_ context.Context, cfg *config.Config) ([]security.Component, error) {
	var out []security.Component
	for _, s := range c.servers(cfg) {
		command := cast.ToString(s.settings[mcpconfig.Command])
		seen := map[string]bool{}
		for _, target := range osv.Targets(command, tools.Args(s.settings[mcpconfig.Args])) {
			name, version := osv.Parse(target.Launcher, target.Ecosystem, target.Token)
			if name == "" || version == "" || seen[target.Ecosystem+"/"+name+"@"+version] {
				continue
			}
			seen[target.Ecosystem+"/"+name+"@"+version] = true
			out = append(out, security.Component{Ecosystem: target.Ecosystem, Name: name, Version: version, Source: "MCP server " + s.name,
				Fix: "Update " + name + " to a patched version in the server's args setting."})
		}
	}
	return out, nil
}
