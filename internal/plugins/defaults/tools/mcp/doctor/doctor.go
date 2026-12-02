package doctor

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/events"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	manager *tools.Manager
}

func Register(registry *doctor.Registry, manager *tools.Manager) {
	registry.Register(checks{manager: manager})
}

// The check of how the MCP servers of the profile stand, and a live check of each server turned on that connects it and lists its tools
func (c checks) Checks(cfg *config.Config) []doctor.Check {
	out := []doctor.Check{{Name: "mcp.servers", Title: "MCP servers", Area: doctor.AreaExtensions, Order: 10, Run: c.servers},
		{Name: "mcp.events", Title: "MCP event subscriptions", Area: doctor.AreaExtensions, Order: 12, Run: c.subscriptions}}
	for _, server := range c.manager.Status(cfg) {
		if !server.Enabled {
			continue
		}
		name := server.Name
		out = append(out, doctor.Check{Name: "mcp.answers." + name, Title: "MCP server " + name + " answers", Area: doctor.AreaExtensions,
			Order: 11, Reach: doctor.Live, Limit: time.Minute, Run: func(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
				return c.answers(ctx, cfg, name)
			}})
	}
	return out
}

// How each server turned on stands: values its settings read that are not set, a sign-in it waits for, a connection that failed, which
// is made again with every other on repair
func (c checks) servers(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	connected := 0
	for _, server := range c.manager.Status(cfg) {
		if !server.Enabled {
			continue
		}
		name := server.Name
		switch {
		case len(server.Missing) > 0:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "MCP server " + name + " reads values that are not set",
				Detail: strings.Join(server.Missing, ", "), Fix: "Set them on the page of " + name + " in /mcp.", Key: "missing:" + name})
		case server.OAuth && !server.SignedIn:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "MCP server " + name + " waits for a sign-in",
				Fix: "Sign it in on its page in /mcp.", Key: "sign-in:" + name})
		case server.State == "failed":
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "MCP server " + name + " failed to connect", Detail: strs.Line(server.Error),
				Fix: "Check the settings of " + name + " in /mcp, or connect it again with /reload-mcp.", Key: "failed:" + name,
				Repair: func(ctx context.Context) (string, error) {
					reload := c.manager.Reload(ctx, cfg)
					if len(reload.Failed) > 0 {
						return "", fmt.Errorf("These MCP servers still fail to connect: %s.", strs.And(reload.Failed))
					}
					return "Connected the MCP servers of the profile again", nil
				}})
		case server.State == "connected":
			connected++
		}
	}
	if connected > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(connected, "MCP server", "is", "are") + " connected"})
	}
	return out, nil
}

// Whether the server connects with its settings and lists its tools, connected once on its own and let go again
func (c checks) answers(ctx context.Context, cfg *config.Config, name string) ([]doctor.Finding, error) {
	settings := c.manager.Stored(cfg, name)
	if settings == nil {
		return nil, nil
	}
	probe, err := c.manager.Probe(ctx, cfg, name, settings, 0, nil)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "MCP server " + name + " does not answer", Detail: doctor.Said(err), Key: "silent",
			Fix: strs.Full(tools.NextStep(name, err))}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "MCP server " + name + " answers", Detail: "it lists " + strs.Count(len(probe.Tools), "tool")}}, nil
}

// The subscriptions to events of the servers of the profile: servers that can't deliver to icebath, a subscription whose server is gone,
// one paused after its runs kept failing, one whose refresh keeps failing
func (c checks) subscriptions(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	subs := c.manager.EventsOf(cfg)
	if len(subs) == 0 {
		return nil, nil
	}
	var out []doctor.Finding
	if why := c.manager.Unreachable(cfg); why != "" {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "MCP servers can't deliver the events subscribed to", Fix: why, Key: "unreachable"})
	}
	servers := map[string]bool{}
	for _, server := range c.manager.Status(cfg) {
		servers[server.Name] = true
	}
	fine := 0
	for _, sub := range subs {
		what := sub.Event + " of " + sub.Server
		route := sub.Route
		switch {
		case !servers[sub.Server]:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The subscription to " + what + " has no server", Key: "gone:" + route,
				Fix:    "The server is no longer set up, so its events never come. Remove the subscription in /mcp-events.",
				Repair: func(ctx context.Context) (string, error) { return c.manager.EventAction(ctx, cfg, route, "remove") }})
		case sub.Paused == events.ByFailures:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The subscription to " + what + " is paused after its runs kept failing",
				Key: "failing:" + route, Fix: "Find why its runs fail in /runs, then resume it in /mcp-events.",
				Repair: func(ctx context.Context) (string, error) { return c.manager.EventAction(ctx, cfg, route, "resume") }})
		case sub.Tries > 0:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Refreshing the subscription to " + what + " keeps failing",
				Detail: strs.Line(sub.Problem), Key: "refresh:" + route, Fix: "Check that the " + sub.Server + " server is connected in /mcp, and " +
					"that the webhook listener is reachable over HTTPS."})
		default:
			fine++
		}
	}
	if fine > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(fine, "event subscription", "is", "are") + " kept up"})
	}
	return out, nil
}
