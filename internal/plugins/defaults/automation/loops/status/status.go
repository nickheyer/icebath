package status

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/loops/server"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	loops *server.Loops
}

func Register(registry *status.Registry, loops *server.Loops) {
	registry.Register(report{loops: loops})
}

// Sections reports loop and heartbeat counts (brief) or per-session details (full) for the profile.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	entries, err := r.loops.List(ctx, ask.Config)
	if err != nil {
		return []status.Section{{Name: status.Automation, Rows: []status.Row{{Label: "Loops", Value: "Unavailable", Mark: status.Bad,
			Notes: []string{strs.Full(err.Error())}}}}}
	}
	if len(entries) == 0 {
		return nil
	}
	loops, beats := 0, 0
	for _, entry := range entries {
		if entry.Loop != nil {
			loops++
		} else {
			beats++
		}
	}
	row := status.Row{Label: "Loops", Value: strs.Count(loops, "loop") + ", " + strs.Count(beats, "heartbeat")}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Automation, Rows: []status.Row{row}}}
	}
	for _, entry := range entries {
		item := status.Row{Label: strs.Filled(entry.Title, entry.Session)}
		switch {
		case entry.Loop != nil:
			loop := entry.Loop
			item.Value = "Loop, " + strs.Filled(loop.Status, "running") + ", " + strs.Count(loop.Fired, "wakeup") + " so far"
			if loop.Interval > 0 {
				item.Value += ", every " + strs.Span(loop.Interval)
			}
			if next := entry.Next(); !next.IsZero() {
				item.Rows = append(item.Rows, status.Row{Label: "Next", Value: next.Local().Format(time.DateTime)})
			}
			if loop.Until != "" {
				item.Rows = append(item.Rows, status.Row{Label: "Until", Value: strs.Line(loop.Until)})
			}
		case entry.Heartbeat != nil:
			beat := entry.Heartbeat
			item.Value = "Heartbeat, " + strs.Filled(beat.Status, "running") + ", every " + strs.Span(beat.Interval) + ", " +
				strs.Count(beat.Count, "beat") + " so far"
			if !beat.Last.IsZero() {
				item.Rows = append(item.Rows, status.Row{Label: "Last", Value: beat.Last.Local().Format(time.DateTime)})
			}
			if next := entry.Next(); !next.IsZero() {
				item.Rows = append(item.Rows, status.Row{Label: "Next", Value: next.Local().Format(time.DateTime)})
			}
		}
		if entry.Deferred {
			item.Rows = append(item.Rows, status.Row{Label: "Waiting", Value: "The session's goal runs first."})
		}
		row.Rows = append(row.Rows, item)
	}
	return []status.Section{{Name: status.Automation, Rows: []status.Row{row}}}
}
