package status

import (
	"context"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	security *security.Security
}

func Register(host *status.Status, audit *security.Security) {
	host.Register(report{security: audit})
}

// Sections returns the security audit status: when the profile audit last ran and how many open findings it has at each severity. The full
// report also lists each open finding, the dismissed count and every check that could not run
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	row := status.Row{Label: "Security audit"}
	last, ok := r.security.Last(ask.Config)
	if !ok {
		row.Value, row.Mark = "Never audited", status.Off
		row.Notes = []string{"Type /security to audit this install."}
		return []status.Section{{Name: status.Safety, Rows: []status.Row{row}}}
	}
	counts := last.Counts()
	var tally []string
	for severity := security.Critical; severity >= security.Unknown; severity-- {
		if n := counts[severity]; n > 0 {
			tally = append(tally, fmt.Sprintf("%d %s", n, severity))
		}
	}
	at := "Audited " + strs.Relative(last.At)
	switch {
	case len(tally) == 0:
		row.Value, row.Mark = at+", nothing unsafe found", status.Good
	case counts[security.Critical]+counts[security.High] > 0:
		row.Value, row.Mark = at+", "+strings.Join(tally, ", "), status.Bad
	default:
		row.Value, row.Mark = at+", "+strings.Join(tally, ", "), status.Warn
	}
	if len(tally) > 0 {
		row.Notes = []string{"Type /security to see what to do about each."}
	}
	if ask.Depth != status.Brief {
		for _, found := range last.Standing() {
			row.Rows = append(row.Rows, status.Row{Label: found.Severity.Title(), Value: strings.TrimSuffix(found.Title, "."),
				Mark: mark(found.Severity)})
		}
		if dismissed := len(last.Findings) - len(last.Standing()); dismissed > 0 {
			row.Rows = append(row.Rows, status.Row{Label: "Dismissed", Value: strs.Count(dismissed, "finding")})
		}
		for _, ran := range last.Checks {
			if ran.Failure != "" {
				row.Rows = append(row.Rows, status.Row{Label: ran.Title, Value: "Could not check", Mark: status.Warn, Notes: []string{ran.Failure}})
			}
		}
	}
	return []status.Section{{Name: status.Safety, Rows: []status.Row{row}}}
}

// mark returns the status mark for a finding with the given severity
func mark(severity security.Severity) status.Mark {
	switch severity {
	case security.Critical, security.High:
		return status.Bad
	case security.Medium:
		return status.Warn
	}
	return status.Plain
}
