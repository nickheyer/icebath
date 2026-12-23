package status

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	access *access.Access
}

func Register(host *status.Status, ga *access.Access) {
	host.Register(report{access: ga})
}

// Sections reports pending access requests in brief mode and full per-app access summaries otherwise.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	waiting, err := r.access.Pending(cfg)
	pending := status.Row{Label: "Access requests", Value: people(len(waiting)), Mark: status.Warn,
		Notes: []string{"Approve or deny them in /pairing."}}
	if err != nil {
		pending = status.Row{Label: "Access requests", Value: "Could not load", Mark: status.Bad, Notes: []string{strs.Full(err.Error())}}
	}
	if ask.Depth == status.Brief {
		if err == nil && len(waiting) == 0 {
			return nil
		}
		return []status.Section{{Name: status.Chats, Rows: []status.Row{pending}}}
	}
	row := status.Row{Label: "Chat access"}
	for _, app := range r.access.Apps(cfg) {
		if app.On {
			row.Rows = append(row.Rows, status.Row{Label: app.Title, Value: r.access.Summary(cfg, app.Name)})
		}
	}
	if len(row.Rows) == 0 {
		return nil
	}
	if approved, blocked, failed := r.access.People(cfg); failed == nil {
		row.Value = people(len(approved)) + " allowed, " + strs.Number(float64(len(blocked))) + " blocked"
	}
	for _, opening := range r.access.Open(cfg) {
		where := opening.Where
		if opening.Title != "" {
			where = opening.Title + " " + where
		}
		row.Rows = append(row.Rows, status.Row{Label: "Open", Value: "Anyone can message the bot " + where, Mark: status.Warn})
	}
	rows := []status.Row{row}
	if err != nil || len(waiting) > 0 {
		rows = append(rows, pending)
	}
	return []status.Section{{Name: status.Chats, Rows: rows}}
}

// people formats a user count with singular or plural agreement.
func people(n int) string {
	if n == 1 {
		return "1 person"
	}
	return strs.Number(float64(n)) + " people"
}
