package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

// Logout clears the saved OAuth sign-in of the named server, or of every configured server when all is set, keeping their settings. It
// returns the servers that had a sign-in to clear. Those servers are stopped and connected again, so a running connection stops using
// the cleared tokens and the server shows that it needs a new sign-in.
func (m *Manager) Logout(cfg *config.Config, name string, all bool) ([]string, error) {
	if refused := profile.RunsElsewhere(cfg); refused != "" {
		return nil, errors.New(refused)
	}
	p := m.pool(cfg)
	var names []string
	switch {
	case all:
		for _, status := range m.Status(cfg) {
			names = append(names, status.Name)
		}
	case m.base(cfg, name) == nil:
		return nil, fmt.Errorf("No MCP server named %q exists. Check your servers in /mcp.", name)
	default:
		names = []string{name}
	}
	var cleared []string
	var errs []error
	for _, server := range names {
		store := p.store(server)
		if !store.HasTokens() {
			p.forgetProvider(server)
			continue
		}
		if err := store.Remove(false); err != nil {
			errs = append(errs, fmt.Errorf("Could not clear the sign-in of %s: %w", server, err))
			continue
		}
		cleared = append(cleared, server)
	}
	if len(cleared) > 0 {
		p.drop(cleared...)
		for _, server := range cleared {
			p.forgetProvider(server)
		}
		p.discover("")
	}
	return cleared, errors.Join(errs...)
}

// SaveKey stores an API key for the named server in the profile variable variable (mcp.ExtensionKeyEnv when empty) and points the
// server's settings at it, so they hold only the ${NAME} reference: a remote server sends it as a bearer token in its Authorization
// header, and a local server gets it as an environment variable of the same name. It returns the variable used.
func (m *Manager) SaveKey(cfg *config.Config, name, value, variable string) (string, error) {
	raw := m.base(cfg, name)
	if raw == nil {
		return "", fmt.Errorf("No MCP server named %q exists. Check your servers in /mcp.", name)
	}
	variable = strings.TrimSpace(variable)
	if variable == "" {
		// A server an extension brings keeps its key under a name of its own, which no other server of that name reads.
		variable = mcp.ExtensionKeyEnv(name, m.pool(cfg).bundler(name))
	}
	if !envName().MatchString(variable) {
		return "", fmt.Errorf("“%s” is not a valid variable name. Use letters, digits, and underscores, and do not start with a digit.", variable)
	}
	reference := "${" + variable + "}"
	if link, _ := raw["url"].(string); strings.TrimSpace(link) != "" {
		key := StripBearer(value)
		if key == "" || strings.EqualFold(key, "bearer") {
			return "", errors.New("Enter the API key or token required by the server.")
		}
		if err := m.SetValue(cfg, variable, key); err != nil {
			return "", err
		}
		// A server whose headers already send the variable, such as a package that names its own header for the key, keeps them as
		// they are.
		if slices.ContainsFunc(stringValues(table(raw["headers"])), func(held string) bool { return strings.Contains(held, reference) }) {
			return variable, nil
		}
		// The server's other headers stay; any spelling of Authorization gives way to the reference.
		headers := map[string]any{"Authorization": "Bearer " + reference}
		for header, held := range table(raw["headers"]) {
			if !strings.EqualFold(header, "authorization") {
				headers[header] = held
			}
		}
		return variable, m.keepFields(cfg, name, map[string]any{"headers": headers})
	}
	if strings.TrimSpace(value) == "" {
		return "", errors.New("Enter the API key or token required by the server.")
	}
	if err := m.SetValue(cfg, variable, value); err != nil {
		return "", err
	}
	if slices.ContainsFunc(stringValues(envOf(raw["env"])), func(held string) bool { return strings.Contains(held, reference) }) {
		return variable, nil
	}
	env := map[string]any{}
	for key, held := range envOf(raw["env"]) {
		env[key] = held
	}
	env[variable] = reference
	return variable, m.keepFields(cfg, name, map[string]any{"env": env})
}

// Linked reports one server an extension brings, connected right after the extension went live.
type Linked struct {
	Name      string
	Connected bool
	// Tools counts the server's tools without its resource and prompt helpers, and Prefix starts the name of every tool of the server.
	Tools  int
	Prefix string
	// Why the server is not connected, empty when it is.
	Error string
}

// Link connects the named servers extension brings in cfg's profile now, in this process and without a reload, and reports each one. It
// runs one connection pass and never retries a server that fails: the failure is reported, and the server waits for the next reload or
// reconnect like any other that failed. A name that the profile's own server or another extension's holds is reported as taken, never
// with the state of that other server.
func (m *Manager) Link(ctx context.Context, cfg *config.Config, extension string, names []string) []Linked {
	select {
	case <-m.pool(cfg).discover("").done:
	case <-ctx.Done():
	}
	statuses := m.Status(cfg)
	out := make([]Linked, 0, len(names))
	for _, name := range names {
		linked := Linked{Name: name, Prefix: Prefix + sanitize(name) + "__"}
		switch at := slices.IndexFunc(statuses, func(status Status) bool { return status.Name == name }); {
		case at < 0:
			linked.Error = "The server is not set up in this profile, or its settings were refused. Check it in /mcp."
		case statuses[at].Extension == "":
			linked.Error = "This profile sets up its own MCP server named " + name + ", which runs in place of the extension's. Remove " +
				"or rename that server in /mcp to use the extension's."
		case statuses[at].Extension != extension:
			linked.Error = "Extension " + statuses[at].Extension + " already brings an MCP server named " + name + ", so this one is " +
				"left out. Remove one of the two extensions in /extensions."
		case statuses[at].State == "connected":
			linked.Connected, linked.Tools = true, len(m.Offers(cfg, name))
		case slices.Contains(statuses[at].Missing, mcp.ExtensionKeyEnv(name, statuses[at].Extension)):
			linked.Error = "The server needs an API key. Save it on the server's page in /mcp."
		case statuses[at].NeedsAuth || statuses[at].OAuth && !statuses[at].SignedIn:
			// A server that signs in waits for the person, which is the next step to name rather than a failure.
			linked.Error = "The server needs you to sign in. Run /mcp-servers sign-in " + name + " in icebath on this computer, or sign in " +
				"from /mcp."
		case statuses[at].Error != "":
			linked.Error = statuses[at].Error
		case ctx.Err() != nil:
			linked.Error = "The server was still connecting when icebath stopped waiting for it."
		default:
			linked.Error = statuses[at].Words() + "."
		}
		out = append(out, linked)
	}
	return out
}

// SignedIn reports whether OAuth tokens are saved for the named server.
func (m *Manager) SignedIn(cfg *config.Config, name string) bool {
	return m.pool(cfg).store(name).HasTokens()
}

// ReloadWarning is what a reconnect costs, shown before it runs when the profile asks first.
const ReloadWarning = "Reconnecting MCP servers applies config changes, but invalidates the prompt cache so your next message re-sends the " +
	"full session history."

// Live returns the tools of the named server's running connection, unfiltered like a probe, and reports false when the server is not
// connected.
func (m *Manager) Live(cfg *config.Config, name string) (Probe, bool) {
	p := m.pool(cfg)
	p.mu.Lock()
	srv := p.servers[name]
	p.mu.Unlock()
	if srv == nil {
		return Probe{}, false
	}
	if _, session, _ := srv.snapshot(); session == nil {
		return Probe{}, false
	}
	return summarize(srv), true
}

// Target turns one "<server>:<tool>" word on or off in that server's tool filter, for a tool that is not listed right now, such as one
// on a server that is not connected. It reports false when word is not of that form or names no configured server. A tool that a glob
// pattern covers cannot be singled out of it, so the user is told which pattern to change.
func (m *Manager) Target(cfg *config.Config, word string, on bool) (bool, error) {
	server, tool, ok := strings.Cut(strings.TrimSpace(word), ":")
	if !ok || server == "" || tool == "" {
		return false, nil
	}
	if m.base(cfg, server) == nil {
		folded := ""
		for _, status := range m.Status(cfg) {
			if strings.EqualFold(status.Name, server) {
				if folded != "" {
					return false, nil
				}
				folded = status.Name
			}
		}
		if folded == "" {
			return false, nil
		}
		server = folded
	}
	filter := table(m.base(cfg, server)["tools"])
	include, included := stringList(filter[mcpconfig.Include]), false
	switch listed := filter[mcpconfig.Include].(type) {
	case string:
		include, included = []string{listed}, true
	case []any:
		included = true
	}
	exclude := stringList(filter[mcpconfig.Exclude])
	covering := func(patterns []string) string {
		for _, pattern := range patterns {
			if pattern != tool && matches(tool, []string{pattern}) {
				return pattern
			}
		}
		return ""
	}
	mode, values := mcpconfig.Exclude, exclude
	switch {
	case included && on:
		mode, values = mcpconfig.Include, include
		if !matches(tool, include) {
			values = append(slices.Clone(include), tool)
		}
	case included:
		mode, values = mcpconfig.Include, slices.DeleteFunc(slices.Clone(include), func(name string) bool { return name == tool })
		if pattern := covering(values); pattern != "" {
			return true, fmt.Errorf("The tool filter of %s lets %s through with the pattern %q. Change that pattern in /mcp to turn %s off.",
				server, tool, pattern, tool)
		}
	case on:
		values = slices.DeleteFunc(slices.Clone(exclude), func(name string) bool { return name == tool })
		if pattern := covering(values); pattern != "" {
			return true, fmt.Errorf("The tool filter of %s leaves out %s with the pattern %q. Change that pattern in /mcp to turn %s on.",
				server, tool, pattern, tool)
		}
	case !matches(tool, exclude):
		values = append(slices.Clone(exclude), tool)
	}
	return true, m.keepFields(cfg, server, map[string]any{mcpconfig.Filter + "." + mode: anyList(values)})
}

// stringValues returns the text values of a settings map, leaving out any value that is not text.
func stringValues[V any](values map[string]V) []string {
	var out []string
	for _, value := range values {
		if text, ok := any(value).(string); ok {
			out = append(out, text)
		}
	}
	return out
}
