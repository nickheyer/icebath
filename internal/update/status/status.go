package status

import (
	"context"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/internal/update"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	updater *update.Updater
}

func Register(host *status.Status, up *update.Updater) {
	host.Register(report{updater: up})
}

// Sections reports update channel, check status, active update, and (in full mode) recent update history.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	st := r.updater.Standing()
	rows := []status.Row{{Label: "Channel", Value: st.Channel + channelSaid(st.From)}}
	newest := status.Row{Label: "Newest", Value: "Not checked", Mark: status.Off}
	switch o := st.Offer; {
	case !st.Offered:
	case o.Failure != "":
		newest = status.Row{Label: "Newest", Value: "Last check failed " + strs.Relative(o.Checked), Mark: status.Warn,
			Notes: []string{o.Failure}}
	case o.Newer():
		newest = status.Row{Label: "Newest", Value: o.Version + " available", Mark: status.Warn, Notes: []string{o.Said()}}
	default:
		newest = status.Row{Label: "Newest", Value: "Up to date, checked " + strs.Relative(o.Checked), Mark: status.Good}
	}
	rows = append(rows, newest)
	if st.Refusal != "" {
		rows = append(rows, status.Row{Label: "Updated by", Value: updatedBy(st), Notes: []string{st.Refusal}})
	}
	if st.Going != "" {
		rows = append(rows, status.Row{Label: "Update", Value: "In progress", Mark: status.Warn, Notes: []string{st.Going}})
	}
	// A restart of this server that waits for work in progress, and what it waits for.
	if w, waiting := r.updater.Waiting(); waiting {
		row := status.Row{Label: "Restart", Value: "Restarting now", Mark: status.Warn}
		if w.For != "" {
			row.Value = "Waiting since " + strs.Relative(w.Since)
			row.Notes = []string{"Asked by " + w.By + ", it waits for the work in progress to finish. /restart now restarts at once.",
				strs.Full(w.For)}
		}
		rows = append(rows, row)
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Icebath, Rows: rows}}
	}
	if last := st.Last; last != nil {
		value := last.Outcome + " " + strs.Relative(last.Started)
		if last.To != nil {
			value = last.From.Shown() + " to " + last.To.Shown() + ", " + value
		}
		row := status.Row{Label: "Last update", Value: value, Mark: outcomeMark(last.Outcome)}
		if last.Reason != "" {
			row.Notes = append(row.Notes, last.Reason)
		}
		rows = append(rows, row)
		var restarts, others []string
		for _, action := range last.Actions {
			if action.Step == update.StepRestart {
				restarts = append(restarts, action.Reason)
			} else {
				others = append(others, action.Reason)
			}
		}
		if len(restarts) > 0 {
			rows = append(rows, status.Row{Label: "Restart required", Value: fmt.Sprint(len(restarts)), Mark: status.Warn, Notes: restarts})
		}
		if len(others) > 0 {
			rows = append(rows, status.Row{Label: "To do", Value: fmt.Sprint(len(others)), Mark: status.Warn, Notes: others})
		}
	}
	if len(st.Owed) > 0 {
		var notes []string
		for _, step := range st.Owed {
			if why := st.Failures[step]; why != "" {
				notes = append(notes, why)
			}
		}
		rows = append(rows, status.Row{Label: "Pending", Value: strings.Join(st.Owed, ", "), Mark: status.Warn, Notes: notes})
	}
	if st.Interrupted != "" {
		rows = append(rows, status.Row{Label: "Interrupted", Value: st.Interrupted, Mark: status.Bad})
	}
	rows = append(rows, status.Row{Label: "Releases checked", Value: checkedSaid(st), Mark: checkedMark(st)})
	return []status.Section{{Name: status.Icebath, Rows: rows}}
}

// Logs attaches the update log file to debug reports.
func (r report) Logs(*config.Config) []status.Log {
	return []status.Log{{Title: "Updates", Path: r.updater.Log(), Whole: true}}
}

// channelSaid formats the source of the active channel.
func channelSaid(from string) string {
	switch from {
	case "record":
		return " (configured)"
	case "stamp":
		return " (from installer)"
	}
	return " (default)"
}

// updatedBy returns the external manager for installs that do not self-update.
func updatedBy(st update.Standing) string {
	if st.Install.Steward != "" {
		return st.Install.Steward
	}
	return "External"
}

// outcomeMark maps an update outcome to a status mark.
func outcomeMark(outcome string) status.Mark {
	switch outcome {
	case update.Success, update.Current:
		return status.Good
	case update.Partial, update.Held, update.Going:
		return status.Warn
	case update.FailedOutcome, update.Interrupted, update.Refused:
		return status.Bad
	}
	return status.Plain
}

// checkedSaid describes how release authenticity is verified.
func checkedSaid(st update.Standing) string {
	if st.Install.Steward != "" {
		return "By " + st.Install.Steward
	}
	if install.Keyed() {
		return "Signature and digests"
	}
	return "Digests only (no signing key)"
}

// checkedMark returns a warning mark when release signatures cannot be verified.
func checkedMark(st update.Standing) status.Mark {
	if st.Install.Steward != "" || install.Keyed() {
		return status.Good
	}
	return status.Warn
}
