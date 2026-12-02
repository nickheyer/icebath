package status

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	manager *tools.Manager
}

func Register(registry *status.Registry, manager *tools.Manager) {
	registry.Register(report{manager: manager})
}

// The MCP servers of the profile: how many are connected of those on at every depth; each server with how it stands in the words of
// /mcp, its tools, the values it lacks and why it failed in the full report. Nothing connects for the report
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	servers := r.manager.Status(ask.Config)
	if len(servers) == 0 {
		if ask.Depth == status.Brief {
			return nil
		}
		return []status.Section{{Name: status.Extensions, Rows: []status.Row{{Label: "MCP servers", Value: "None", Mark: status.Off}}}}
	}
	on, connected, failed := 0, 0, 0
	for _, server := range servers {
		if server.Enabled {
			on++
		}
		switch server.State {
		case "connected":
			connected++
		case "failed":
			failed++
		}
	}
	row := status.Row{Label: "MCP servers", Value: strs.Number(float64(connected)) + " connected of " + strs.Count(on, "server") + " on",
		Mark: status.Good}
	if failed > 0 {
		row.Value += ", " + strs.Number(float64(failed)) + " failed"
		row.Mark = status.Bad
	}
	rows := []status.Row{row}
	if subscribed, ok := r.events(ask); ok {
		rows = append(rows, subscribed)
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Extensions, Rows: rows}}
	}
	for _, server := range servers {
		item := status.Row{Label: server.Name, Value: server.Words(), Mark: status.Plain}
		switch {
		case server.State == "disabled":
			item.Mark = status.Off
		case server.State == "connected":
			item.Mark = status.Good
			item.Value += ", " + strs.Count(server.Tools, "tool")
		case server.State == "failed":
			item.Mark = status.Bad
		case len(server.Missing) > 0 || server.OAuth && !server.SignedIn:
			item.Mark = status.Warn
		}
		if server.Error != "" {
			item.Notes = append(item.Notes, strs.Full(server.Error))
		}
		if len(server.Missing) > 0 {
			item.Notes = append(item.Notes, "It lacks "+strs.And(server.Missing)+".")
		}
		if server.Extension != "" {
			item.Rows = append(item.Rows, status.Row{Label: "From the extension", Value: server.Extension})
		}
		if server.Transport != "" {
			item.Rows = append(item.Rows, status.Row{Label: "Transport", Value: server.Transport})
		}
		row.Rows = append(row.Rows, item)
	}
	rows[0] = row
	return []status.Section{{Name: status.Extensions, Rows: rows}}
}

// The subscriptions to events of the servers: how many there are and how many run, paused or failing, with why servers can't deliver; each
// with how it stands and its last delivery in the full report. False while there are none
func (r report) events(ask status.Ask) (status.Row, bool) {
	subs := r.manager.EventsOf(ask.Config)
	if len(subs) == 0 {
		return status.Row{}, false
	}
	row := status.Row{Label: "MCP events", Mark: status.Good}
	running, troubled := 0, 0
	for _, sub := range subs {
		state := tools.EventState(sub)
		if state == "Subscribed" {
			running++
		} else if sub.Paused != "" || sub.Tries > 0 {
			troubled++
		}
		if ask.Depth == status.Brief {
			continue
		}
		item := status.Row{Label: sub.Event + " of " + sub.Server, Value: state + ", results to " + sub.Deliver}
		if !sub.Delivered.IsZero() {
			item.Value += ", last delivered " + sub.Delivered.Local().Format(time.DateTime)
		}
		if sub.Problem != "" {
			item.Notes = append(item.Notes, strs.Full(sub.Problem))
		}
		row.Rows = append(row.Rows, item)
	}
	row.Value = strs.Count(len(subs), "subscription") + ", " + strs.Number(float64(running)) + " subscribed"
	if troubled > 0 {
		row.Value += ", " + strs.Number(float64(troubled)) + " paused or failing"
		row.Mark = status.Warn
	}
	if why := r.manager.Unreachable(ask.Config); why != "" {
		row.Mark = status.Bad
		row.Notes = append(row.Notes, why)
	}
	return row, true
}

// What the MCP servers of the profile said on their error stream, which the debug report carries the end of, while it has any
func (r report) Logs(cfg *config.Config) []status.Log {
	if len(r.manager.Status(cfg)) == 0 {
		return nil
	}
	return []status.Log{{Title: "MCP servers", Path: tools.LogPath(cfg)}}
}
