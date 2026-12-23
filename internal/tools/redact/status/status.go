package status

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	redaction *redact.Redaction
}

func Register(host *status.Status, r *redact.Redaction) {
	host.Register(report{redaction: r})
}

// Sections reports active and disabled redaction patterns for status output.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	carried, refused := 0, 0
	var added []status.Row
	for _, listed := range r.redaction.Listed() {
		switch {
		case listed.Builtin:
			carried++
		case listed.Declared:
			// A built-in shape the matcher could not take is a defect of the build, which /doctor explains.
			refused++
			added = append(added, status.Row{Label: listed.Title, Value: "Built in (disabled)", Mark: status.Warn, Notes: []string{listed.Refused}})
		case listed.Refused != "":
			refused++
			added = append(added, status.Row{Label: listed.Title, Value: "From " + listed.Source + " (disabled)", Mark: status.Warn,
				Notes: []string{listed.Refused}})
		default:
			added = append(added, status.Row{Label: listed.Title, Value: "From " + listed.Source})
		}
	}
	row := status.Row{Label: "Redaction patterns", Value: strs.Count(carried, "pattern") + " built-in"}
	if inForce := len(added) - refused; inForce > 0 {
		row.Value += ", " + strs.Count(inForce, "pattern") + " from extensions"
	}
	if refused > 0 {
		row.Mark = status.Warn
		row.Notes = append(row.Notes, strs.Capital(strs.Count(refused, "pattern"))+" disabled; run /doctor redaction for details.")
	}
	if ask.Depth != status.Brief {
		row.Rows = added
	}
	return []status.Section{{Name: status.Safety, Rows: []status.Row{row}}}
}
