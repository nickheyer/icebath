package status

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/msgraph"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	graph *msgraph.Graph
}

func Register(host *status.Status, graph *msgraph.Graph) {
	host.Register(report{graph: graph})
}

// Microsoft Graph of the profile: how many of the subscriptions its features keep are live at every depth; the app, where Microsoft posts,
// the sources it is taken from, each subscription and what the receiver took in the full one. Nothing for a profile that keeps none
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	if !r.graph.Used(cfg) {
		return nil
	}
	kept := r.graph.Kept(cfg, "")
	live := 0
	for _, s := range kept {
		if s.Live() {
			live++
		}
	}
	refusals, _ := r.graph.Refusals(cfg, "")
	creds, missing := r.graph.Credentials(cfg)
	row := status.Row{Label: "Microsoft Graph", Value: strs.Count(live, "subscription") + " live", Mark: status.Good}
	switch {
	case missing != "":
		row.Value, row.Mark, row.Notes = "No app to sign in with", status.Bad, []string{missing}
	case r.graph.Unaddressed(cfg) != "":
		row.Mark, row.Notes = status.Bad, []string{r.graph.Unaddressed(cfg)}
	case r.graph.Closed(cfg) != "":
		row.Mark, row.Notes = status.Bad, []string{r.graph.Closed(cfg)}
	case len(refusals) > 0 || live < len(kept):
		row.Mark = status.Warn
		for _, refusal := range refusals {
			row.Notes = append(row.Notes, "Microsoft refused the subscription of "+refusal.Title+": "+strs.Full(refusal.Problem))
		}
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Automation, Rows: []status.Row{row}}}
	}
	app := status.Row{Label: "App"}
	if creds.Client != "" {
		app.Value = creds.Client + ", from " + creds.From
	}
	if creds.Secret != "" {
		app.Rows = append(app.Rows, status.Row{Label: "Client secret", Secret: creds.Secret, Value: "from " + creds.From})
	}
	row.Rows = append(row.Rows, app, status.Row{Label: "Posts to", Value: strs.Filled(r.graph.Address(cfg), "No address")})
	if sources, _ := msgraph.Sources(cfg); len(sources) > 0 {
		var said []string
		for _, source := range sources {
			said = append(said, source.String())
		}
		row.Rows = append(row.Rows, status.Row{Label: "Taken from", Value: strings.Join(said, ", ")})
	}
	for _, s := range kept {
		mark := status.Good
		if !s.Live() {
			mark = status.Warn
		}
		value := s.Resource + ", " + strings.ReplaceAll(s.Change, ",", ", ") + ", ends " + s.Expires.Local().Format(time.DateTime)
		if !s.LastNotice.IsZero() {
			value += ", last news " + s.LastNotice.Local().Format(time.DateTime)
		}
		if s.Missed() {
			mark = status.Warn
			value += ", some notifications missed " + s.MissedAt.Local().Format(time.DateTime)
		}
		row.Rows = append(row.Rows, status.Row{Label: strs.Filled(s.Title, s.Owner), Value: value, Mark: mark})
	}
	if counts := r.graph.Counted()[cfg.Profile()]; counts.Accepted+counts.Duplicates+counts.Refused+counts.Other > 0 {
		said := strconv.FormatInt(counts.Accepted, 10) + " taken, " + strconv.FormatInt(counts.Duplicates, 10) + " known before, " +
			strconv.FormatInt(counts.Refused, 10) + " refused"
		if counts.Undecrypted > 0 {
			said += ", " + strconv.FormatInt(counts.Undecrypted, 10) + " whose resource data did not read"
		}
		row.Rows = append(row.Rows, status.Row{Label: "Notifications", Value: said + " since icebath started"})
	}
	return []status.Section{{Name: status.Automation, Rows: []status.Row{row}}}
}
