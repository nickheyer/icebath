package status

import (
	"context"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/internal/update"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

type report struct {
	updater *update.Updater
}

func Register(host *status.Status, up *update.Updater) {
	host.Register(report{updater: up})
}

// What the updates know of icebath, under the section of the program: the channel and what the last look found at every depth, the last
// update, what it owes and how releases are checked in the full one
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	st := r.updater.Standing()
	rows := []status.Row{{Label: "Channel", Value: st.Channel + channelSaid(st.From)}}
	newest := status.Row{Label: "Newest", Value: "Not checked", Mark: status.Off}
	switch o := st.Offer; {
	case !st.Offered:
	case o.Failure != "":
		newest = status.Row{Label: "Newest", Value: "The last look failed " + render.Relative(o.Checked), Mark: status.Warn,
			Notes: []string{o.Failure}}
	case o.Newer():
		newest = status.Row{Label: "Newest", Value: o.Version + " is out", Mark: status.Warn, Notes: []string{o.Said()}}
	default:
		newest = status.Row{Label: "Newest", Value: "This is the newest, looked " + render.Relative(o.Checked), Mark: status.Good}
	}
	rows = append(rows, newest)
	if st.Refusal != "" {
		rows = append(rows, status.Row{Label: "Updated by", Value: updatedBy(st), Notes: []string{st.Refusal}})
	}
	if st.Going != "" {
		rows = append(rows, status.Row{Label: "Update", Value: "In progress", Mark: status.Warn, Notes: []string{st.Going}})
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Icebath, Rows: rows}}
	}
	if last := st.Last; last != nil {
		value := last.Outcome + " " + render.Relative(last.Started)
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
		rows = append(rows, status.Row{Label: "Owed", Value: strings.Join(st.Owed, ", "), Mark: status.Warn, Notes: notes})
	}
	if st.Interrupted != "" {
		rows = append(rows, status.Row{Label: "Interrupted", Value: st.Interrupted, Mark: status.Bad})
	}
	rows = append(rows, status.Row{Label: "Releases checked", Value: checkedSaid(st), Mark: checkedMark(st)})
	return []status.Section{{Name: status.Icebath, Rows: rows}}
}

// The log of the updates of the settings folder, carried whole beside the debug report
func (r report) Logs(*config.Config) []status.Log {
	return []status.Log{{Title: "Updates", Path: r.updater.Log(), Whole: true}}
}

// Why the install follows its channel, in words after its name
func channelSaid(from string) string {
	switch from {
	case "record":
		return ", chosen"
	case "stamp":
		return ", given at install"
	}
	return ", the default"
}

// Who updates an install that does not update itself
func updatedBy(st update.Standing) string {
	if st.Install.Steward != "" {
		return st.Install.Steward
	}
	return "Not by icebath"
}

// Mark of an update by how it ended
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

// How a release is checked, in words
func checkedSaid(st update.Standing) string {
	if st.Install.Steward != "" {
		return "By " + st.Install.Steward
	}
	if install.Keyed() {
		return "Signature and digests"
	}
	return "Digests alone, no key to check signatures"
}

// Mark of how a release is checked: a check without a signature needs a look
func checkedMark(st update.Standing) status.Mark {
	if st.Install.Steward != "" || install.Keyed() {
		return status.Good
	}
	return status.Warn
}
