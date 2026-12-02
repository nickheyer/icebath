package status

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	access *access.Access
}

func Register(host *status.Status, ga *access.Access) {
	host.Register(report{access: ga})
}

// Who may write to the chat apps of the profile: the strangers waiting on a pairing code in the brief report; for each app that is on, who
// may write directly, the people let in and blocked, and every place that lets in whoever writes in the full one
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	waiting, err := r.access.Pending(cfg)
	pending := status.Row{Label: "Waiting to be let in", Value: people(len(waiting)), Mark: status.Warn,
		Notes: []string{"Approve or deny them in /pairing."}}
	if err != nil {
		pending = status.Row{Label: "Waiting to be let in", Value: "Can't be read", Mark: status.Bad, Notes: []string{strs.Full(err.Error())}}
	}
	if ask.Depth == status.Brief {
		if err == nil && len(waiting) == 0 {
			return nil
		}
		return []status.Section{{Name: status.Chats, Rows: []status.Row{pending}}}
	}
	row := status.Row{Label: "Who may write"}
	for _, app := range r.access.Apps(cfg) {
		if app.On {
			row.Rows = append(row.Rows, status.Row{Label: app.Title, Value: r.access.Summary(cfg, app.Name)})
		}
	}
	if len(row.Rows) == 0 {
		return nil
	}
	if approved, blocked, failed := r.access.People(cfg); failed == nil {
		row.Value = people(len(approved)) + " let in, " + strs.Number(float64(len(blocked))) + " blocked"
	}
	for _, opening := range r.access.Open(cfg) {
		where := opening.Where
		if opening.Title != "" {
			where = opening.Title + " " + where
		}
		row.Rows = append(row.Rows, status.Row{Label: "Open", Value: "Whoever writes is let in " + where, Mark: status.Warn})
	}
	rows := []status.Row{row}
	if err != nil || len(waiting) > 0 {
		rows = append(rows, pending)
	}
	return []status.Section{{Name: status.Chats, Rows: rows}}
}

// Count of people in words: 1 person, 3 people
func people(n int) string {
	if n == 1 {
		return "1 person"
	}
	return strs.Number(float64(n)) + " people"
}
