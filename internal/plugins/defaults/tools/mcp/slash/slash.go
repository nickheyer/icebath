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
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct {
	config   *config.Config
	manager  *mcptools.Manager
	sessions *sessions.Registry
}

func Register(registry *slash.Registry, cfg *config.Config, manager *mcptools.Manager, stores *sessions.Registry) {
	registry.Register(commands{config: cfg, manager: manager, sessions: stores})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "reload-mcp", Aliases: []string{"reload_mcp"}, Usage: "[now]", Help: "Connect this session's MCP servers again", Run: c.reload},
		{Name: "mcp-events", Usage: eventsUsage, Help: "List the subscriptions to events of MCP servers, or pause, resume or remove one", Run: c.events}}
}

// Words /mcp-events takes
const eventsUsage = "[pause|resume|remove|forget <number>]"

// Lists the event subscriptions of the session's profile, each numbered with how it stands and its last delivery; or pauses, resumes or
// removes the one of a number, or forgets that its event was allowed for good
func (c commands) events(ctx context.Context, call *slash.Call) (string, error) {
	cfg, err := c.sessions.Profile(ctx, c.config, call.SessionID)
	if err != nil {
		return "", err
	}
	words := strings.Fields(strings.ToLower(call.Argument))
	subs := c.manager.EventsOf(cfg)
	// What the person allowed for good that no subscription shows, such as an event whose subscription was removed since, numbered after the
	// subscriptions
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
			lines = []string{"No subscriptions to events of MCP servers. The agent makes one with the subscribe_event tool of a server whose " +
				"settings turn events on."}
		}
		for i, sub := range subs {
			last := "nothing delivered yet"
			if !sub.Delivered.IsZero() {
				last = "last delivered " + sub.Delivered.Local().Format("2006-01-02 15:04") + ", " + strs.Count(sub.Deliveries, "delivery") + " in all"
			}
			lines = append(lines, fmt.Sprintf("%d. %s of %s: %s, %s. Results go to %s.", i+1, sub.Event, sub.Server, mcptools.EventState(sub), last,
				sub.Deliver))
			if sub.Problem != "" {
				lines = append(lines, "   ⚠ "+strs.Full(sub.Problem))
			}
		}
		if len(lone) > 0 {
			lines = append(lines, "", "Allowed for good with no subscription now, so the agent subscribes to them again without asking you:")
			for i, grant := range lone {
				lines = append(lines, fmt.Sprintf("%d. %s of %s, results to %s, allowed %s.", len(subs)+i+1, grant.Event, grant.Server,
					grant.Deliver, grant.At.Local().Format("2006-01-02 15:04")))
			}
		}
		if why := c.manager.Unreachable(cfg); why != "" {
			lines = append(lines, "", "⚠ "+why)
		}
		if len(subs) > 0 {
			lines = append(lines, "", "Pause, resume or remove one with /mcp-events pause 1, and so on.")
		}
		if len(lone) > 0 {
			lines = append(lines, "", "Have the agent ask you again before it subscribes with /mcp-events forget and the number.")
		}
		return strings.Join(lines, "\n"), nil
	}
	if len(words) != 2 {
		return "", fmt.Errorf("Usage: /mcp-events %s", eventsUsage)
	}
	n, err := strconv.Atoi(words[1])
	if err != nil || n < 1 || n > len(subs)+len(lone) {
		return "", fmt.Errorf("Nothing is numbered %s. /mcp-events lists the subscriptions and the events allowed for good by number.", words[1])
	}
	if n <= len(subs) {
		return c.manager.EventAction(ctx, cfg, subs[n-1].Route, words[0])
	}
	grant := lone[n-len(subs)-1]
	if words[0] != "forget" {
		return "", fmt.Errorf("%d is an event you allowed for good with no subscription now, so it can only be forgotten: /mcp-events forget %d.",
			n, n)
	}
	return c.manager.Revoke(ctx, cfg, grant.Server, grant.Event)
}

// Stops the session's MCP servers and connects them again from the settings, asking first unless told now or the setting says not to
func (c commands) reload(ctx context.Context, call *slash.Call) (string, error) {
	cfg, err := c.sessions.Profile(ctx, c.config, call.SessionID)
	if err != nil {
		return "", err
	}
	argument := strings.ToLower(strings.TrimSpace(call.Argument))
	if argument != "" && argument != "now" {
		return "", fmt.Errorf("Usage: /reload-mcp [now]")
	}
	// The one rule of asking, which Reconnect on the page of MCP servers follows too: ask first while Confirm is on
	if argument != "now" && cfg.GetBool(mcpconfig.ReloadConfirm) {
		return "Connecting the MCP servers again gives this session your changes. Your next message then sends the whole session again, " +
			"which can cost a lot on a long session.\n\nType /reload-mcp now to connect them again.", nil
	}
	r := c.manager.Reload(ctx, cfg)
	lines := []string{"Connected the MCP servers again.", ""}
	for _, change := range []struct {
		label string
		names []string
	}{{"Connected again", r.Reconnected}, {"Added", r.Added}, {"Removed", r.Removed}} {
		if len(change.names) > 0 {
			lines = append(lines, change.label+": "+strings.Join(change.names, ", "))
		}
	}
	if r.Servers == 0 {
		lines = append(lines, "No MCP server is connected now.")
	} else {
		lines = append(lines, "", strs.Count(r.Tools, "tool")+" from "+strs.Count(r.Servers, "server")+" are ready.")
	}
	if len(r.Failed) > 0 {
		them := "it"
		if len(r.Failed) > 1 {
			them = "them"
		}
		lines = append(lines, "⚠ Could not connect to "+strs.And(r.Failed)+". Test "+them+" in /mcp to see why.")
	}
	return strings.Join(lines, "\n"), nil
}
