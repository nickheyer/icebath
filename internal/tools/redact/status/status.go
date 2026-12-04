package status

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	redaction *redact.Redaction
}

func Register(host *status.Status, r *redact.Redaction) {
	host.Register(report{redaction: r})
}

// What logs, debug reports and what leaves this computer are masked with, at every depth since what an extension adds changes what a
// person reads of them. Each added pattern with where it comes from in the full report
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	carried, refused := 0, 0
	var added []status.Row
	for _, listed := range r.redaction.Listed() {
		switch {
		case listed.Builtin:
			carried++
		case listed.Refused != "":
			refused++
			added = append(added, status.Row{Label: listed.Title, Value: "From " + listed.Source + ", not used", Mark: status.Warn,
				Notes: []string{listed.Refused}})
		default:
			added = append(added, status.Row{Label: listed.Title, Value: "From " + listed.Source})
		}
	}
	row := status.Row{Label: "Masked patterns", Value: strs.Count(carried, "pattern") + " icebath carries"}
	if inForce := len(added) - refused; inForce > 0 {
		row.Value += ", " + strs.Count(inForce, "pattern") + " extensions add"
	}
	if refused > 0 {
		row.Mark = status.Warn
		row.Notes = append(row.Notes, strs.Capital(strs.Count(refused, "added pattern"))+" not used, which /doctor redaction names.")
	}
	if ask.Depth != status.Brief {
		row.Rows = added
	}
	return []status.Section{{Name: status.Safety, Rows: []status.Row{row}}}
}
