package status

import (
	"context"
	"time"

	meetconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/words"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	calls *meet.Meet
}

func Register(registry *status.Registry, calls *meet.Meet) {
	registry.Register(report{calls: calls})
}

// The bot of the profile among the tools: its call and how it stands at every depth; how much it wrote, how it joins, its voice, what
// follows calls on peers and the calls kept in the full report. Nothing for a profile that never used it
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
			written += ", the last at " + st.LastCaption.Local().Format(time.DateTime)
		}
		row.Rows = append(row.Rows, status.Row{Label: "Written down", Value: written})
		if st.Mode == meetconfig.Speak {
			row.Rows = append(row.Rows, status.Row{Label: "Said", Value: strs.Count(st.Spoken, "thing")})
		}
		if st.SummaryOwed {
			row.Rows = append(row.Rows, status.Row{Label: "Summary", Value: "Being written"})
		} else if st.SummarySaid != "" {
			row.Rows = append(row.Rows, status.Row{Label: "Summary", Value: strs.Full(st.SummarySaid)})
		}
	}
	joins := "As a guest"
	if standing.Identity == meetconfig.SignedIn {
		joins = "Signed in to Google"
		if !standing.Signed {
			joins += ", and the browser holds no sign-in"
		}
	}
	row.Rows = append(row.Rows, status.Row{Label: "Joins", Value: joins})
	voice := status.Row{Label: "Speaks through", Value: "A virtual microphone"}
	if standing.DeviceMissing != "" {
		voice.Value, voice.Notes = "The page of the call", []string{standing.DeviceMissing}
	}
	row.Rows = append(row.Rows, voice)
	if !standing.Launches {
		row.Rows = append(row.Rows, status.Row{Label: "Browser", Value: "None can be started here", Mark: status.Warn,
			Notes: []string{"Turn the browser tools on to run the bot here."}})
	}
	if standing.Unserved != "" && found && st.State == meet.Waiting {
		row.Rows = append(row.Rows, status.Row{Label: "Service", Value: "Not running", Mark: status.Warn, Notes: []string{standing.Unserved}})
	}
	for _, followed := range standing.Followed {
		follow := status.Row{Label: "Followed on " + followed.Peer, Value: followed.URL}
		if followed.Problem != "" {
			follow.Mark, follow.Notes = status.Warn, []string{followed.Problem}
		}
		row.Rows = append(row.Rows, follow)
	}
	row.Rows = append(row.Rows, status.Row{Label: "Calls kept", Value: strs.Count(len(r.calls.Calls(cfg)), "call")})
	return []status.Section{{Name: status.Tools, Rows: []status.Row{row}}}
}
