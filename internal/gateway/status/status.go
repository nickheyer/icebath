package status

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	gateway *gateway.Gateway
}

func Register(host *status.Status, gw *gateway.Gateway) {
	host.Register(report{gateway: gw})
}

// The chat apps of the profile: those connected and those failing in the brief report. Each app turned on with how its connection stands,
// the account it is signed in as and its home chat in the full one, the long chats that could not be shortened, and how many apps are
// turned off
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	statuses := r.gateway.Statuses(cfg.Profile())
	var connected, failing, rows []status.Row
	off := 0
	for _, app := range statuses {
		row := r.app(cfg, app)
		switch row.Mark {
		case status.Off:
			off++
			continue
		case status.Good:
			connected = append(connected, row)
		case status.Bad, status.Warn:
			failing = append(failing, row)
		}
		rows = append(rows, row)
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Chats, Rows: []status.Row{brief(connected, failing, len(rows))}}}
	}
	if len(rows) == 0 {
		rows = append(rows, status.Row{Label: "Chat apps", Value: "None turned on", Mark: status.Off,
			Notes: []string{"Set one up in /chatapps, such as Telegram or Slack, to write to the agent there."}})
	}
	if chats, err := r.gateway.Untidied(ctx, cfg); err == nil && len(chats) > 0 {
		rows = append(rows, untidied(chats))
	}
	if off > 0 {
		rows = append(rows, status.Row{Label: "Turned off", Value: strs.Count(off, "app"), Mark: status.Off})
	}
	if len(statuses) > 0 && !statuses[0].Here {
		rows = append(rows, status.Row{Label: "Kept by", Value: "Another icebath on this computer",
			Notes: []string{"Another icebath, such as icebath server, runs the " + cfg.Profile() + " profile's schedules and keeps its chat apps " +
				"connected."}})
	}
	return []status.Section{{Name: status.Chats, Rows: rows}}
}

// The log of the tool calls the chats of the profile saw, once there is one, which the debug report carries the end of
func (report) Logs(cfg *config.Config) []status.Log {
	path := gateway.CallsLog(cfg)
	if !fsx.Exists(path) {
		return nil
	}
	return []status.Log{{Title: "Chat app tool calls", Path: path}}
}

// Row of the chats whose cleanup before a reply failed, each with how many times in a row and when it is tried again
func untidied(chats []gateway.Untidied) status.Row {
	row := status.Row{Label: "Long chats", Value: strs.Count(len(chats), "chat") + " not shortened", Mark: status.Warn,
		Notes: []string{"Check the summary model with /settings summaries. /doctor says why each failed."}}
	for _, chat := range chats {
		value := "Failed " + strs.Count(chat.Failures, "time") + " in a row"
		if !chat.Until.IsZero() {
			value += ", tried again at " + chat.Until.Local().Format(time.TimeOnly)
		}
		row.Rows = append(row.Rows, status.Row{Label: chat.App + ": " + chat.Chat, Value: value})
	}
	return row
}

// Row of the brief report: the apps connected, then those failing
func brief(connected, failing []status.Row, on int) status.Row {
	if on == 0 {
		return status.Row{Label: "Chat apps", Value: "None turned on", Mark: status.Off}
	}
	var good, bad []string
	for _, row := range connected {
		good = append(good, row.Label)
	}
	for _, row := range failing {
		bad = append(bad, row.Label)
	}
	row := status.Row{Label: "Chat apps", Mark: status.Good}
	switch {
	case len(good) > 0 && len(bad) > 0:
		row.Value, row.Mark = strs.And(good)+" connected, "+strs.And(bad)+" not", status.Warn
	case len(bad) > 0:
		row.Value, row.Mark = strs.And(bad)+" not connected", status.Bad
	case len(good) > 0:
		row.Value = strs.And(good) + " connected"
	default:
		row.Value, row.Mark = "Connecting", status.Plain
	}
	return row
}

// Row of one app as its connection stands, by the same words its page in /chatapps uses
func (r report) app(cfg *config.Config, app gateway.Status) status.Row {
	name := app.Platform.Name
	row := status.Row{Label: app.Platform.Title}
	switch {
	case !app.Wanted && !cfg.GetBool(gatewayconfig.Enabled(name)):
		row.Value, row.Mark = "Turned off", status.Off
		return row
	case !app.Wanted:
		row.Value, row.Mark = "Turned on, lacks what it needs to connect", status.Warn
		row.Notes = append(row.Notes, "Fill in what it needs in /chatapps "+name+".")
		return row
	}
	switch {
	case app.Needs != "":
		row.Value, row.Mark = "Needs "+app.Needs, status.Warn
	case app.Remedy != nil:
		row.Value, row.Mark = app.Remedy.State, status.Warn
		row.Notes = append(row.Notes, "Fix it in /chatapps "+name+".")
	case app.State == gateway.Connected:
		row.Value, row.Mark = "Connected", status.Good
		if who := strs.Filled(app.Identity.Name, app.Identity.ID); who != "" {
			row.Value += " as " + who
		}
	case app.State == gateway.Connecting:
		row.Value = "Connecting"
	case app.State == gateway.Failed:
		row.Value, row.Mark = "Failed", status.Bad
		if !app.Next.IsZero() {
			row.Value += ", tried again at " + app.Next.Local().Format(time.TimeOnly)
		}
	default:
		row.Value = "Connecting"
		if !app.Here {
			row.Value, row.Mark = "Connected by another icebath on this computer", status.Good
		}
	}
	if app.Problem != "" {
		row.Notes = append(row.Notes, strs.Full(app.Problem))
	}
	if app.Note != "" {
		row.Notes = append(row.Notes, strs.Full(app.Note))
	}
	if !app.Since.IsZero() {
		row.Rows = append(row.Rows, status.Row{Label: "Since", Value: app.Since.Local().Format(time.DateTime)})
	}
	home := status.Row{Label: "Home chat", Mark: status.Off}
	if chat := cfg.GetString(gatewayconfig.Home(name)); chat != "" {
		home = status.Row{Label: "Home chat", Value: chat}
	}
	row.Rows = append(row.Rows, home)
	return row
}
