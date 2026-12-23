package status

import (
	"context"
	"time"

	meetconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/words"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	calls *meet.Meet
}

func Register(registry *status.Registry, calls *meet.Meet) {
	registry.Register(report{calls: calls})
}

// Sections returns Google Meet status rows for profiles that have used the bot.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	if !meet.Used(cfg) {
		return nil
	}
	row := status.Row{Label: "Google Meet"}
	st, found := r.calls.Status(cfg)
	switch {
	case !found:
		row.Value, row.Mark = "No call yet", status.Off
	case st.State == meet.InCall:
		row.Value, row.Mark = "In "+st.URL, status.Good
	case st.State == meet.Left:
		row.Value, row.Mark = "Last call "+words.State(st), status.Off
		if st.Reason == meet.ReasonFailed || st.Reason == meet.ReasonPageLost {
			row.Mark = status.Warn
		}
	default:
		row.Value, row.Mark = strs.Capital(words.State(st))+": "+st.URL, status.Warn
	}
	if found && st.Error != "" {
		row.Notes = append(row.Notes, strs.Full(st.Error))
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Tools, Rows: []status.Row{row}}}
	}
	standing := r.calls.Standing(ctx, cfg)
	if found {
		written := strs.Count(st.Lines, "line")
		if !st.LastCaption.IsZero() {
			written += ", last at " + st.LastCaption.Local().Format(time.DateTime)
		}
		row.Rows = append(row.Rows, status.Row{Label: "Transcribed", Value: written})
		if st.Mode == meetconfig.Speak {
			row.Rows = append(row.Rows, status.Row{Label: "Spoken", Value: strs.Count(st.Spoken, "message")})
		}
		if st.SummaryOwed {
			row.Rows = append(row.Rows, status.Row{Label: "Summary", Value: "Generating"})
		} else if st.SummarySaid != "" {
			row.Rows = append(row.Rows, status.Row{Label: "Summary", Value: strs.Full(st.SummarySaid)})
		}
	}
	joins := "As a guest"
	if standing.Identity == meetconfig.SignedIn {
		joins = "Signed in to Google"
		if !standing.Signed {
			joins += ", but the browser is not signed in"
		}
	}
	row.Rows = append(row.Rows, status.Row{Label: "Joins", Value: joins})
	voice := status.Row{Label: "Speech route", Value: "Virtual microphone"}
	if standing.DeviceMissing != "" {
		voice.Value, voice.Notes = "Call page", []string{standing.DeviceMissing}
	}
	row.Rows = append(row.Rows, voice)
	if !standing.Launches {
		row.Rows = append(row.Rows, status.Row{Label: "Browser", Value: "Unavailable locally", Mark: status.Warn,
			Notes: []string{"Enable browser tools to run the bot locally."}})
	}
	if standing.Unserved != "" && found && st.State == meet.Waiting {
		row.Rows = append(row.Rows, status.Row{Label: "Service", Value: "Not running", Mark: status.Warn, Notes: []string{standing.Unserved}})
	}
	for _, followed := range standing.Followed {
		follow := status.Row{Label: "Tracked on " + followed.Peer, Value: followed.URL}
		if followed.Problem != "" {
			follow.Mark, follow.Notes = status.Warn, []string{followed.Problem}
		}
		row.Rows = append(row.Rows, follow)
	}
	row.Rows = append(row.Rows, status.Row{Label: "Saved calls", Value: strs.Count(len(r.calls.Calls(cfg)), "call")})
	return []status.Section{{Name: status.Tools, Rows: []status.Row{row}}}
}
