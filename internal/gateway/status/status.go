package status

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	gateway *gateway.Gateway
}

func Register(host *status.Status, gw *gateway.Gateway) {
	host.Register(report{gateway: gw})
}

// Sections returns chat app status rows for brief or full status reports.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	statuses := r.gateway.Statuses(cfg.Profile())
	var connected, failing, rows []status.Row
	off, unset := 0, 0
	for _, app := range statuses {
		switch {
		case !app.Wanted && !cfg.GetBool(gatewayconfig.Enabled(app.Platform.Name)):
			off++
			continue
		case !app.Wanted && !gateway.Chosen(cfg, app.Platform):
			unset++
			continue
		}
		row := r.app(cfg, app)
		switch row.Mark {
		case status.Good:
			connected = append(connected, row)
		case status.Bad, status.Warn:
			failing = append(failing, row)
		}
		rows = append(rows, row)
	}
	if ask.Depth == status.Brief && r.gateway.ServesSessionsOnly() {
		return []status.Section{{Name: status.Chats, Rows: []status.Row{{Label: "Chat apps", Value: "Off, this server serves sessions only",
			Mark: status.Off}}}}
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Chats, Rows: []status.Row{brief(connected, failing, len(rows))}}}
	}
	if len(rows) == 0 {
		rows = append(rows, status.Row{Label: "Chat apps", Value: "None enabled", Mark: status.Off,
			Notes: []string{"Configure a chat app in /chatapps (e.g., Telegram or Slack) to message the agent there."}})
	}
	if chats, err := r.gateway.Untidied(ctx, cfg); err == nil && len(chats) > 0 {
		rows = append(rows, untidied(chats))
	}
	if off > 0 {
		rows = append(rows, status.Row{Label: "Disabled", Value: strs.Count(off, "app"), Mark: status.Off})
	}
	if unset > 0 {
		rows = append(rows, status.Row{Label: "Not configured", Value: strs.Count(unset, "app"), Mark: status.Off})
	}
	switch {
	case r.gateway.ServesSessionsOnly():
		rows = append(rows, status.Row{Label: "Sessions only", Value: "Chat apps and scheduled jobs off", Mark: status.Off,
			Notes: []string{"This server serves sessions only. Turn off Sessions only in /settings and restart it to connect chat apps " +
				"and run scheduled jobs."}})
	case len(statuses) > 0 && !statuses[0].Here:
		rows = append(rows, status.Row{Label: "Managed by", Value: "Another icebath process",
			Notes: []string{"Another icebath process (e.g., icebath server) runs schedules and chat connections for profile " + cfg.Profile() + "."}})
	}
	return []status.Section{{Name: status.Chats, Rows: rows}}
}

// Logs returns the chat app tool call log if it exists.
func (report) Logs(cfg *config.Config) []status.Log {
	path := gateway.CallsLog(cfg)
	if !fsx.Exists(path) {
		return nil
	}
	return []status.Log{{Title: "Chat app tool calls", Path: path}}
}

// untidied formats a warning row for chats with repeated pre-reply summarization failures.
func untidied(chats []gateway.Untidied) status.Row {
	row := status.Row{Label: "Long chats", Value: strs.Count(len(chats), "chat") + " failing summarization", Mark: status.Warn,
		Notes: []string{"Check the summary model with /settings summaries; run /doctor for details."}}
	for _, chat := range chats {
		value := "Failed " + strs.Count(chat.Failures, "time") + " consecutively"
		if !chat.Until.IsZero() {
			value += "; next retry at " + chat.Until.Local().Format(time.TimeOnly)
		}
		row.Rows = append(row.Rows, status.Row{Label: chat.App + ": " + chat.Chat, Value: value})
	}
	return row
}

// brief summarizes connected and failing apps in a single status row.
func brief(connected, failing []status.Row, on int) status.Row {
	if on == 0 {
		return status.Row{Label: "Chat apps", Value: "None enabled", Mark: status.Off}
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

// app formats a status row for an enabled or user-chosen chat app.
func (r report) app(cfg *config.Config, app gateway.Status) status.Row {
	name := app.Platform.Name
	row := status.Row{Label: app.Platform.Title}
	if !app.Wanted {
		row.Value, row.Mark = "Enabled, missing required settings", status.Warn
		row.Notes = append(row.Notes, "Configure required settings in /chatapps "+name+".")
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
		// The address may hold a secret path token, and status rows reach chats and shared debug reports, so only /platforms at an
		// icebath client and the chat app list show it.
		if app.Webhook != "" {
			row.Notes = append(row.Notes, "/platforms shows the webhook address to enter in the app's console.")
		}
	case app.State == gateway.Connecting:
		row.Value = "Connecting"
	case app.State == gateway.Failed:
		row.Value, row.Mark = "Failed", status.Bad
		if !app.Next.IsZero() {
			row.Value += "; next retry at " + app.Next.Local().Format(time.TimeOnly)
		}
	case r.gateway.ServesSessionsOnly():
		row.Value, row.Mark = "Off while this server serves sessions only", status.Off
	default:
		row.Value = "Connecting"
		if !app.Here {
			row.Value, row.Mark = "Connected in another icebath process", status.Good
		}
	}
	if app.Problem != "" {
		row.Notes = append(row.Notes, strs.Full(app.Problem))
	}
	if app.Attention {
		// Reconnecting failed for longer than the reconnect alert time, or stopped because another program keeps the account.
		row.Notes = append(row.Notes, "Needs attention: it has not connected since "+app.Failing.Local().Format(time.DateTime)+".")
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
