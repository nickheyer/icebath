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

func Register(registry *status.Registry, manager *tools.Manager) status.Registrant {
	told := report{manager: manager}
	registry.Register(told)
	return told
}

// Sections reports MCP server and event subscription status without opening new connections.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	servers := r.manager.Status(ask.Config)
	if len(servers) == 0 {
		if ask.Depth == status.Brief {
			return nil
		}
		return []status.Section{{Name: status.Extensions, Rows: []status.Row{{Label: "MCP servers", Mark: status.Off}}}}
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
	row := status.Row{Label: "MCP servers", Value: strs.Number(float64(connected)) + " connected out of " + strs.Count(on, "enabled server"),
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
			item.Notes = append(item.Notes, "Missing required values: "+strs.And(server.Missing)+".")
		}
		if server.Extension != "" {
			item.Rows = append(item.Rows, status.Row{Label: "Extension", Value: server.Extension})
		}
		if server.Transport != "" {
			item.Rows = append(item.Rows, status.Row{Label: "Transport", Value: server.Transport})
		}
		row.Rows = append(row.Rows, item)
	}
	rows[0] = row
	return []status.Section{{Name: status.Extensions, Rows: rows}}
}

// events builds the MCP event subscription summary and per-subscription detail rows, returning false if none exist.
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
		item := status.Row{Label: sub.Event + " on " + sub.Server, Value: state + ", delivers to " + sub.Deliver}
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

// Logs returns the MCP server stderr log entry for the debug report when servers are configured.
func (r report) Logs(cfg *config.Config) []status.Log {
	if len(r.manager.Status(cfg)) == 0 {
		return nil
	}
	return []status.Log{{Title: "MCP servers", Path: tools.LogPath(cfg)}}
}
