package slash

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/events"
	mcptools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/slash/views"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct {
	config   *config.Config
	manager  *mcptools.Manager
	sessions *sessions.Registry
	// told is the plugin's own status, which /mcp and /connections answer with for a client that has no view of them.
	told status.Registrant
}

func Register(registry *slash.Registry, cfg *config.Config, manager *mcptools.Manager, stores *sessions.Registry, told status.Registrant) {
	registry.Register(commands{config: cfg, manager: manager, sessions: stores, told: told})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "reload-mcp", Aliases: []string{"reload_mcp"}, Usage: "[now]", Help: "Reconnect this session's MCP servers", Run: c.reload},
		{Name: "mcp-events", UiAction: slash.OpenView("mcp-events"), Usage: eventsUsage, Help: "List MCP server event subscriptions, or pause, resume, remove, or forget them", Run: c.events},
		{Name: "mcp-servers", Usage: serversUsage, Help: "List MCP servers, show or test one, turn one on or off, or sign in or out", Run: c.servers},
		views.Status("mcp", "[@profile] [add|<server>]", "Add MCP servers and choose their tools", "This profile has no MCP server.", c.told),
		views.Status("connections", "[@profile]", "See which MCP servers are connected", "This profile has no MCP server.", c.told)}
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
		return "", fmt.Errorf("Entry %d is a permanent approval with no active subscription; use /mcp-events forget %d to revoke it.",
			n, n)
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
	// Confirm before reloading when ReloadConfirm is enabled, matching the /mcp Reconnect prompt.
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
		them := "it"
		if len(r.Failed) > 1 {
			them = "them"
		}
		lines = append(lines, "⚠ Failed to connect to "+strs.And(r.Failed)+". Test "+them+" in /mcp for details.")
	}
	return strings.Join(lines, "\n"), nil
}
