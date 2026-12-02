package status

import (
	"context"
	"strconv"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	traces *traces.Traces
}

func Register(registry *status.Registry, traced *traces.Traces) {
	registry.Register(report{traces: traced})
}

// Where the traces of the profile go: whether they are sent and to where at every depth; the keys, what the traces carry and how sending
// went since icebath started in the full report; whether Langfuse takes the keys in the deep one
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	standing := r.traces.Standing(ask.Config)
	if !standing.Enabled && standing.Public == "" && standing.Secret == "" {
		if ask.Depth == status.Brief {
			return nil
		}
		return []status.Section{{Name: status.Extensions, Rows: []status.Row{{Label: "Langfuse", Value: "Off", Mark: status.Off}}}}
	}
	row := status.Row{Label: "Langfuse"}
	switch {
	case standing.On && standing.Keys:
		row.Value, row.Mark = "On, and Langfuse refused the keys", status.Bad
		row.Notes = append(row.Notes, strs.Full(standing.Failure))
	case standing.On && standing.Failure != "":
		row.Value, row.Mark = "On, and sending fails", status.Warn
		row.Notes = append(row.Notes, strs.Full(standing.Failure))
	case standing.On:
		row.Value, row.Mark = "On, sending to "+standing.Shown, status.Good
	case standing.Enabled:
		row.Value, row.Mark = "On, and nothing is sent", status.Warn
		row.Notes = append(row.Notes, strs.Full(standing.Off))
	default:
		row.Value, row.Mark = "Off", status.Off
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Extensions, Rows: []status.Row{row}}}
	}
	share := strconv.FormatFloat(standing.Sample*100, 'f', -1, 64) + "%"
	secret := status.Row{Label: "Secret key", Secret: standing.Secret}
	if standing.Secret == "" {
		secret.Value, secret.Mark = "Not set", status.Off
	}
	row.Rows = append(row.Rows,
		status.Row{Label: "Address", Value: standing.Shown},
		status.Row{Label: "Public key", Value: strs.Filled(standing.Public, "Not set")},
		secret,
		status.Row{Label: "Content", Value: strs.Full(traces.Carried(standing.Capture))},
		status.Row{Label: "Share traced", Value: share},
		status.Row{Label: "Sender named", Value: yes(standing.EndUser)},
		status.Row{Label: "Images", Value: yes(standing.Media)},
	)
	if standing.Environment != "" {
		row.Rows = append(row.Rows, status.Row{Label: "Environment", Value: standing.Environment})
	}
	if standing.Release != "" {
		row.Rows = append(row.Rows, status.Row{Label: "Release", Value: standing.Release})
	}
	for _, problem := range standing.Problems {
		row.Notes = append(row.Notes, problem)
	}
	for _, warning := range standing.Warnings {
		row.Notes = append(row.Notes, warning)
	}
	sent := strs.Count(int(standing.Sent), "observation") + " taken, " + strs.Number(float64(standing.Refused)) + " refused, " +
		strs.Number(float64(standing.Dropped)) + " dropped unsent"
	row.Rows = append(row.Rows, status.Row{Label: "Since icebath started", Value: sent})
	if !standing.Last.IsZero() {
		row.Rows = append(row.Rows, status.Row{Label: "Last taken", Value: standing.Last.Format(time.DateTime)})
	}
	if standing.Waiting+standing.Retrying > 0 {
		row.Rows = append(row.Rows, status.Row{Label: "Waiting", Value: strs.Count(standing.Waiting+standing.Retrying, "observation")})
	}
	if standing.Spooled > 0 {
		row.Rows = append(row.Rows, status.Row{Label: "Kept on disk", Value: strs.Count(standing.Spooled, "batch"), Mark: status.Warn})
	}
	if standing.Uploads+standing.UploadFails > 0 {
		row.Rows = append(row.Rows, status.Row{Label: "Images sent", Value: strs.Number(float64(standing.Uploads)) + " went up, " +
			strs.Number(float64(standing.UploadFails)) + " failed"})
	}
	if standing.On && !standing.Running {
		row.Rows = append(row.Rows, status.Row{Label: "Service", Value: "Not running in this icebath", Mark: status.Warn,
			Notes: []string{"Bring it up with /services up langfuse."}})
	}
	if ask.Depth == status.Deep && standing.Enabled && standing.Public != "" && standing.Secret != "" {
		reach := status.Row{Label: "Reached"}
		if took, err := r.traces.Reach(ctx, ask.Config); err != nil {
			reach.Value, reach.Mark, reach.Notes = "No", status.Bad, []string{strs.Full(err.Error())}
		} else {
			reach.Value, reach.Mark = "Takes the keys, in "+strs.Span(took), status.Good
		}
		row.Rows = append(row.Rows, reach)
	}
	return []status.Section{{Name: status.Extensions, Rows: []status.Row{row}}}
}

// Yes or no
func yes(on bool) string {
	if on {
		return "Yes"
	}
	return "No"
}
