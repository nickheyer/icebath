package status

import (
	"context"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the report of the installation says of the bots: which profiles are bots and how their messages stand at every depth, each bot
// with its title and what waits for it in the full one, and the bots the peers of the profile tell of in the deep one
type report struct {
	store *mail.Store
	bots  *roster.Roster
}

func Register(registry *status.Registry, store *mail.Store, bots *roster.Roster) {
	registry.Register(report{store: store, bots: bots})
}

func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	local, err := r.bots.Local()
	if err != nil {
		return []status.Section{{Name: status.Chats, Rows: []status.Row{{Label: "Bots", Value: "Can't be read", Mark: status.Bad,
			Notes: []string{strs.Full(err.Error())}}}}}
	}
	handles := make([]string, len(local))
	for i, bot := range local {
		handles[i] = "@" + bot.Handle
	}
	bots := status.Row{Label: "Bots", Value: strs.Count(len(local), "bot") + ": " + strings.Join(handles, ", "), Mark: status.Good}
	if len(local) == 0 {
		bots = status.Row{Label: "Bots", Value: "No profile is a bot", Mark: status.Off}
	}
	rows := []status.Row{bots, r.messages(ctx)}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Chats, Rows: rows}}
	}
	for _, bot := range local {
		rows[0].Rows = append(rows[0].Rows, r.bot(ctx, bot))
	}
	if ask.Depth == status.Deep {
		rows = append(rows, r.abroad(ctx, ask))
	}
	return []status.Section{{Name: status.Chats, Rows: rows}}
}

// How the messages of the bots stand: on the way, being answered, and those that ended not knowing what came of them in the last day
func (r report) messages(ctx context.Context) status.Row {
	going, err := r.store.List(ctx, mail.Filter{Statuses: []string{mail.Queued, mail.Running, mail.Ambiguous}, Limit: 500})
	if err != nil {
		return status.Row{Label: "Messages of the bots", Value: "Can't be read", Mark: status.Bad, Notes: []string{strs.Full(err.Error())}}
	}
	counts := map[string]int{}
	for _, d := range going {
		if d.Status != mail.Ambiguous || time.Since(d.Ended) < 24*time.Hour {
			counts[d.Status]++
		}
	}
	var parts []string
	if n := counts[mail.Queued]; n > 0 {
		parts = append(parts, strs.Number(float64(n))+" waiting")
	}
	if n := counts[mail.Running]; n > 0 {
		parts = append(parts, strs.Number(float64(n))+" being answered")
	}
	row := status.Row{Label: "Messages of the bots", Value: "None on the way", Mark: status.Plain}
	if len(parts) > 0 {
		row.Value = strings.Join(parts, ", ")
	}
	if n := counts[mail.Ambiguous]; n > 0 {
		row.Mark = status.Warn
		row.Notes = append(row.Notes, strs.Count(n, "message")+" ended in the last day with what came of it not known. /bots messages "+
			"lists them.")
	}
	return row
}

// One bot of this icebath: its title, its teammate rules, and what waits for it
func (r report) bot(ctx context.Context, bot roster.Bot) status.Row {
	parts := []string{bot.Name}
	if !bot.Teammate {
		parts = append(parts, "teammate rules off")
	}
	row := status.Row{Label: "@" + bot.Handle, Mark: status.Good}
	standing, err := r.store.Standing(ctx, bot.Profile)
	switch {
	case err != nil:
		row.Mark, row.Notes = status.Bad, []string{strs.Full(err.Error())}
	default:
		if standing.Queued > 0 {
			parts = append(parts, strs.Number(float64(standing.Queued))+" waiting")
		}
		if standing.Running > 0 {
			parts = append(parts, "answering")
		}
		if !standing.Paused.IsZero() {
			row.Mark = status.Warn
			parts = append(parts, "loop guard holds until "+standing.Paused.Local().Format("15:04"))
		}
	}
	row.Value = strings.Join(parts, ", ")
	return row
}

// The bots the peers of the profile tell of, and the peers whose bots could not be read
func (r report) abroad(ctx context.Context, ask status.Ask) status.Row {
	abroad, unreached := r.bots.Abroad(ctx, ask.Config)
	row := status.Row{Label: "Bots of the peers", Value: strs.Count(len(abroad), "bot"), Mark: status.Good}
	if len(abroad) == 0 && len(unreached) == 0 {
		row.Value, row.Mark = "No peer", status.Off
	}
	for _, bot := range abroad {
		row.Rows = append(row.Rows, status.Row{Label: "@" + bot.Handle, Value: bot.Name})
	}
	for _, peer := range unreached {
		row.Mark = status.Warn
		row.Rows = append(row.Rows, status.Row{Label: "The peer " + peer.Peer, Value: "Can't be read", Mark: status.Bad,
			Notes: []string{strs.Line(peer.Why)}})
	}
	return row
}
