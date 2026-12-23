package slash

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/connections"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/events"
	mcpserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/server"
	mcptools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type commands struct {
	config   *config.Config
	manager  *mcptools.Servers
	sessions *sessions.Registry
	// What McpService does that /mcp does too.
	verbs *mcpserver.Verbs
}

func Register(registry *slash.Registry, cfg *config.Config, manager *mcptools.Servers, stores *sessions.Registry, verbs *mcpserver.Verbs) {
	registry.Register(commands{config: cfg, manager: manager, sessions: stores, verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "reload-mcp", Aliases: []string{"reload_mcp"}, Usage: "[now]", Help: "Reconnect this session's MCP servers", Run: c.reload},
		{Name: "mcp-events", UiAction: slash.OpenView("mcp-events"), Usage: eventsUsage, Help: "List MCP server event subscriptions, or pause, resume, remove, or forget them", Run: c.events},
		{Name: "mcp", Aliases: []string{"mcp-servers"}, UiAction: slash.OpenView("mcp"), Sessionless: true, Usage: serversUsage,
			Help: "List, add, change, test and sign in to MCP servers, and serve MCP to other programs", Run: c.servers, Who: []slash.Who{
				// A chat app may list, show and test servers, but only an icebath client turns servers on or off, adds, changes or
				// removes them, signs in or out, sets a value or serves MCP, and what lowers a protection holds the caller as McpService does.
				{Verbs: []string{"on", "sign-in", "sign-in-all", "add", "install", "connect", "value * *", "tools * ... on", "serve on"},
					Callers: slash.Clients, Grant: server.CanLower, Because: changing},
				{Verbs: []string{"off", "sign-out", "sign-out-all", "remove", "tools * *", "serve *"}, Callers: slash.Clients,
					Because: changing},
			}},
		{Name: "connections", UiAction: slash.OpenView("connections"), ReadOnly: true, Usage: "",
			Help: "See what the MCP connection prompt of this session waits for", Run: c.connections}}
}

// profileOf returns the configuration a command acts on: the profile an "@profile" prefix of the argument names when the connection
// may reach it, else the profile of the call, and the argument after the prefix.
func (c commands) profileOf(ctx context.Context, call *slash.Call) (*config.Config, string, error) {
	cfg := call.Config
	if cfg == nil {
		found, err := c.sessions.Profile(ctx, c.config, call.SessionID)
		if err != nil {
			return nil, "", err
		}
		cfg = found
	}
	named, rest := profile.Split(call.Argument)
	if named == "" {
		return cfg, strings.TrimSpace(call.Argument), nil
	}
	reached, err := views.Profile(ctx, cfg, named)
	if err != nil {
		return nil, "", err
	}
	return reached, strings.TrimSpace(rest), nil
}

// Usage syntax for /mcp-events.
const eventsUsage = "[pause|resume|remove|forget <number>]"

// events lists numbered MCP event subscriptions and permanent grants, or applies pause, resume, remove, or forget by number.
func (c commands) events(ctx context.Context, call *slash.Call) (string, error) {
	cfg, err := c.sessions.Profile(ctx, c.config, call.SessionID)
	if err != nil {
		return "", err
	}
	words := strings.Fields(strings.ToLower(call.Argument))
	subs := c.manager.EventsOf(cfg)
	// Collect permanent approvals without an active subscription so they can be listed and numbered after active subscriptions.
	var lone []events.Grant
	for _, grant := range c.manager.Subscriptions(cfg).Grants {
		if !slices.ContainsFunc(subs, func(sub *events.Subscription) bool {
			return sub.Server == grant.Server && sub.Event == grant.Event && sub.Deliver == grant.Deliver
		}) {
			lone = append(lone, grant)
		}
	}
	if len(words) == 0 || words[0] == "list" {
		lines := []string{strs.Count(len(subs), "event subscription") + ":", ""}
		if len(subs) == 0 {
			lines = []string{"No MCP server event subscriptions yet."}
		}
		for i, sub := range subs {
			last := "no deliveries yet"
			if !sub.Delivered.IsZero() {
				last = "last delivered " + sub.Delivered.Local().Format("2006-01-02 15:04") + ", " + strs.Count(sub.Deliveries, "delivery") + " total"
			}
			lines = append(lines, fmt.Sprintf("%d. %s on %s: %s, %s. Delivers to %s.", i+1, sub.Event, sub.Server, mcptools.EventState(sub), last,
				sub.Deliver))
			if sub.Problem != "" {
				lines = append(lines, "   ⚠ "+strs.Full(sub.Problem))
			}
		}
		if len(lone) > 0 {
			lines = append(lines, "", "Permanently approved without an active subscription (agent can resubscribe without asking):")
			for i, grant := range lone {
				lines = append(lines, fmt.Sprintf("%d. %s on %s, delivers to %s, approved %s.", len(subs)+i+1, grant.Event, grant.Server,
					grant.Deliver, grant.At.Local().Format("2006-01-02 15:04")))
			}
		}
		if why := c.manager.Unreachable(cfg); why != "" {
			lines = append(lines, "", "⚠ "+why)
		}
		if len(subs) > 0 {
			lines = append(lines, "", "Manage a subscription with: /mcp-events <pause|resume|remove> <number>.")
		}
		if len(lone) > 0 {
			lines = append(lines, "", "Revoke a permanent approval with: /mcp-events forget <number>.")
		}
		return strings.Join(lines, "\n"), nil
	}
	if len(words) != 2 {
		return "", fmt.Errorf("Usage: /mcp-events %s", eventsUsage)
	}
	n, err := strconv.Atoi(words[1])
	if err != nil || n < 1 || n > len(subs)+len(lone) {
		return "", fmt.Errorf("No entry numbered %s. Run /mcp-events to list numbered subscriptions and approvals.", words[1])
	}
	if n <= len(subs) {
		return c.manager.EventAction(ctx, cfg, subs[n-1].Route, words[0])
	}
	grant := lone[n-len(subs)-1]
	if words[0] != "forget" {
		return "", fmt.Errorf("Entry %d is a permanent approval with no active subscription. Revoke it with /mcp-events forget %d.", n, n)
	}
	return c.manager.Revoke(ctx, cfg, grant.Server, grant.Event)
}

// reload restarts and reconnects the session's MCP servers, prompting for confirmation unless "now" is passed or confirmation is disabled.
func (c commands) reload(ctx context.Context, call *slash.Call) (string, error) {
	cfg, err := c.sessions.Profile(ctx, c.config, call.SessionID)
	if err != nil {
		return "", err
	}
	argument := strings.ToLower(strings.TrimSpace(call.Argument))
	if argument != "" && argument != "now" {
		return "", fmt.Errorf("Usage: /reload-mcp [now]")
	}
	// Confirm before reloading when ReloadConfirm is on, as McpService.Reload does when ask is set.
	if argument != "now" && cfg.GetBool(mcpconfig.ReloadConfirm) {
		return mcptools.ReloadWarning + "\n\nRun /reload-mcp now to reconnect.", nil
	}
	r := c.manager.Reload(ctx, cfg, "")
	lines := []string{"Reconnected MCP servers.", ""}
	if r.Coalesced {
		lines = []string{"A reconnect that finished while this one waited already loaded the current settings, so the servers were not " +
			"reconnected again.", ""}
	}
	for _, change := range []struct {
		label string
		names []string
	}{{"Reconnected", r.Reconnected}, {"Added", r.Added}, {"Removed", r.Removed}} {
		if len(change.names) > 0 {
			lines = append(lines, change.label+": "+strings.Join(change.names, ", "))
		}
	}
	if r.Servers == 0 {
		lines = append(lines, "No MCP servers are connected.")
	} else {
		lines = append(lines, "", strs.Count(r.Tools, "tool")+" ready across "+strs.Count(r.Servers, "server")+".")
	}
	if len(r.Failed) > 0 {
		lines = append(lines, "⚠ Failed to connect to "+strs.And(r.Failed)+". Test each with /mcp test <server> for details.")
	}
	return strings.Join(lines, "\n"), nil
}

// connections says what the MCP connection prompt of the session waits for: each row, its state, and what the person does to finish it.
// A client that shows the prompt answers it through McpService.Respond.
func (c commands) connections(ctx context.Context, call *slash.Call) (string, error) {
	if call.SessionID == "" {
		return "Send /connections in a session: it shows the MCP connection prompt of that session.", nil
	}
	cfg, err := c.sessions.Profile(ctx, c.config, call.SessionID)
	if err != nil {
		return "", err
	}
	op := c.manager.Operations().Current(cfg.Profile(), call.SessionID)
	if op == nil {
		return "This session has no MCP connection prompt open.", nil
	}
	op = op.Snapshot()
	if op.Display != nil {
		lines := []string{"The agent offers MCP servers to connect."}
		if len(op.Display.Suggested) > 0 {
			lines = append(lines, "It suggests "+strs.And(op.Display.Suggested)+". Add one with /mcp add or /mcp install <entry>.")
		}
		return strings.Join(lines, "\n"), nil
	}
	lines := []string{"The agent asked to connect " + strs.Count(len(op.Targets), "server") + ". It goes on with what is connected at " +
		op.Deadline.Local().Format("15:04") + ".", ""}
	for _, target := range op.Targets {
		line := fmt.Sprintf("%s (%s): %s.", target.Name, target.Kind, strings.ReplaceAll(string(target.State), "_", " "))
		if target.Detail != "" {
			line += " " + strs.Full(target.Detail)
		}
		lines = append(lines, line)
		switch {
		case target.Resolved():
		case target.ConnectURL != "":
			lines = append(lines, "  Open "+target.ConnectURL+" to connect it.")
		case len(target.Required) > 0:
			var names []string
			for _, spec := range target.Required {
				names = append(names, spec.Name)
			}
			lines = append(lines, "  It needs "+strs.And(names)+". Set each with /mcp value <NAME> <value>.")
		case target.Instructions != "":
			lines = append(lines, "  "+strs.Full(target.Instructions))
		}
		if target.State == connections.Connected && len(target.Tools) > 0 {
			lines = append(lines, "  Offers "+strs.Count(len(target.Tools), "tool")+".")
		}
	}
	return strings.Join(lines, "\n"), nil
}
