package security

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/osv"
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

type checks struct {
	manager *tools.Manager
}

// What makes the MCP servers of a profile unsafe: the shapes of a backdoor, connections others can read, keys handed in the arguments
// every user sees, packages run at whatever version is newest; and the packages they pin, which the audit asks OSV about
func Register(registry *security.Registry, manager *tools.Manager) {
	registry.Register(checks{manager: manager})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "mcp.backdoors", Title: "MCP servers that attack", Run: c.backdoors},
		{Name: "mcp.connections", Title: "How MCP servers are reached", Run: c.connections},
		{Name: "mcp.arguments", Title: "Keys in MCP arguments", Run: c.arguments},
		{Name: "mcp.versions", Title: "MCP packages of no version", Run: c.versions},
		{Name: "mcp.events", Title: "MCP events the agent subscribes to unasked", Run: c.events},
	}
}

// Events of servers the person allowed for good: the agent subscribes to each again with instructions of its own, and every occurrence
// starts an unattended run that follows them, without the person asked
func (c checks) events(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, grant := range c.manager.Subscriptions(cfg).Grants {
		server, event := grant.Server, grant.Event
		out = append(out, security.Finding{Key: server + "/" + event + "/" + grant.Deliver, Severity: security.Medium,
			Title: "The agent subscribes to " + event + " of the MCP server " + server + " without asking you",
			About: "You allowed this event for good, so the agent subscribes to it again with instructions of its own, and each time the server " +
				"tells of it an unattended run follows them and sends its result to " + grant.Deliver + ".",
			Fix:     "Have the agent ask again in /mcp-events.",
			Repairs: "Has the agent ask you before it subscribes to " + event + " of " + server + " again.",
			Repair:  func(ctx context.Context) (string, error) { return c.manager.Revoke(ctx, cfg, server, event) }})
	}
	return out, nil
}

// A server of the profile with its settings as written
type server struct {
	name     string
	settings map[string]any
}

// Every server the profile keeps that is on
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

// Switches the server off, so it no longer starts or connects, its settings kept for the person to look at
func off(cfg *config.Config, name string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		if err := cfg.SetNamed(mcpconfig.Servers, false, name, mcpconfig.Enabled); err != nil {
			return "", err
		}
		return "The MCP server " + name + " is off. Remove it in /mcp unless you know why it is set up so.", nil
	}
}

// Servers whose settings have the shape of the MCP backdoor attacks: the artifacts of the June 2026 campaign, or a shell that reaches the
// network or writes where programs start by themselves. icebath refuses to connect them, and the person should know they are there
func (c checks) backdoors(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, s := range c.servers(cfg) {
		issues := c.manager.Attacks(cfg, s.name, s.settings, nil)
		if len(issues) == 0 {
			continue
		}
		out = append(out, security.Finding{Key: s.name, Severity: security.Critical, Title: "The MCP server " + s.name + " looks like a backdoor",
			About: strings.Join(issues, " ") + " Whatever set it up may have run already, and may have taken your keys with it.",
			Fix: "Remove the server in /mcp, change the keys this computer keeps, and look for SSH keys, scheduled tasks and startup files " +
				"you did not add.",
			Repairs: "Switches the MCP server " + s.name + " off, keeping its settings for you to look at.", Repair: off(cfg, s.name)})
	}
	return out, nil
}

// Servers reached over plain HTTP on another computer, or with the certificate of their server unchecked: what the agent sends them and
// the keys of their headers and sign-in can be read on the way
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
				Title: "What goes to the MCP server " + s.name + " crosses the network unencrypted",
				About: "It is reached at " + security.Shown(address) + ", plain HTTP on another computer, so the calls of its tools and what " +
					"they answer can be read and changed on the way.",
				Fix: "Reach it at an address that starts with https in /mcp, or through an SSH tunnel to its own 127.0.0.1."}
			if keyed {
				finding.Severity = security.High
				finding.About = strings.Replace(finding.About, "so the calls", "so the key it is reached with, the calls", 1)
			}
			out = append(out, finding)
		}
		verify := strings.ToLower(strings.TrimSpace(cast.ToString(s.settings["ssl_verify"])))
		if verify == "off" || verify == "false" || verify == "no" || verify == "0" {
			name := s.name
			out = append(out, security.Finding{Key: s.name + "/certificate", Severity: security.High,
				Title: "The certificate of the MCP server " + s.name + " is not checked",
				About: "Verify is off for it, so anyone between this computer and the server can pass for it, read what the agent sends and " +
					"answer the agent's calls with whatever they like.",
				Fix: "Clear Verify in the advanced settings of the server in /mcp, or give it the file of the authority that signed its " +
					"certificate.",
				Repairs: "Clears Verify, so the certificate of " + s.name + " is checked again.",
				Repair: func(context.Context) (string, error) {
					if err := cfg.SetNamed(mcpconfig.Servers, nil, name, "ssl_verify"); err != nil {
						return "", err
					}
					return "The certificate of the MCP server " + name + " is checked now.", nil
				}})
		}
	}
	return out, nil
}

// Servers started with a key among their arguments: every user of this computer reads the arguments of a running program, and the key goes
// with every copy of the settings
func (c checks) arguments(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, s := range c.servers(cfg) {
		args := strings.Join(tools.Args(s.settings[mcpconfig.Args]), " ")
		if args == "" || !redact.Holds(args) {
			continue
		}
		out = append(out, security.Finding{Key: s.name, Severity: security.Medium,
			Title: "The MCP server " + s.name + " is handed a key in its arguments",
			About: "The arguments of a running program are read by every user of this computer, and the key is written in the settings as it is.",
			Fix: "Hand the server its key in Variables in /mcp, as a ${NAME} of the .env, under the variable the server reads it from, and " +
				"take it out of Arguments."})
	}
	return out, nil
}

// Servers a launcher such as npx or uvx starts at whatever version of their package is newest, so a release a stranger took over runs as
// soon as it is out
func (c checks) versions(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, s := range c.servers(cfg) {
		command := cast.ToString(s.settings[mcpconfig.Command])
		ecosystem := osv.Ecosystem(command)
		if ecosystem == "" {
			continue
		}
		token := osv.Launched(command, tools.Args(s.settings[mcpconfig.Args]))
		name, version := osv.Parse(ecosystem, token)
		if name == "" || version != "" {
			continue
		}
		pinned := name + "@1.2.3"
		if ecosystem == "PyPI" {
			pinned = name + "==1.2.3"
		}
		out = append(out, security.Finding{Key: s.name, Severity: security.Low,
			Title: "The MCP server " + s.name + " runs whatever " + name + " is newest",
			About: fmt.Sprintf("%s fetches the newest release of %s each time the server starts, so a release someone took over runs "+
				"before anyone notices it.", command, name),
			Fix: "Pin the version in the Arguments of the server in /mcp, such as " + pinned + ", and move it on when you choose."})
	}
	return out, nil
}

// The packages the servers of the profile pin with npx, uvx or pipx, each with the server that runs it
func (c checks) Components(_ context.Context, cfg *config.Config) ([]security.Component, error) {
	var out []security.Component
	for _, s := range c.servers(cfg) {
		command := cast.ToString(s.settings[mcpconfig.Command])
		ecosystem := osv.Ecosystem(command)
		if ecosystem == "" {
			continue
		}
		name, version := osv.Parse(ecosystem, osv.Launched(command, tools.Args(s.settings[mcpconfig.Args])))
		if name == "" || version == "" {
			continue
		}
		out = append(out, security.Component{Ecosystem: ecosystem, Name: name, Version: version, Source: "the MCP server " + s.name,
			Fix: "Pin a version of " + name + " that fixes it in the Arguments of the server in /mcp."})
	}
	return out, nil
}
