package app

import (
	"context"
	"time"

	tea "charm.land/bubbletea/v2"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
)

const (
	// dockEvery is how often a window reads its docks while a reply runs or a dock counts seconds.
	dockEvery = 1500 * time.Millisecond
	// Rows the docks list at most, each a row the transcript loses
	dockMaxRows = 5
)

var dockKeys = []keys.Action{
	{ID: "agent.dock", Context: keys.Session, Label: "fold", Doc: "Fold the list of background processes to one line, or unfold it"},
}

// docking reads the session's docks while the window watches it.
// It reads often while a reply runs or a dock counts seconds.
// It reads at once when a reply starts or ends, or when an idle session sends an event.
// It does not read an idle session with nothing docked.
func (c *chat) docking(ctx context.Context, id, profile string, epoch int) {
	docks := c.desk.docks
	if len(docks) == 0 || id == "" {
		return
	}
	// Whether the window was handed something to dock at the last reading, so a reading that finds nothing again is never handed over: an
	// idle session docks nothing, and costs the UI loop nothing. The first reading is always handed over, as the window may show older docks
	handed := true
	for {
		// The session a compression continued the conversation in is read from then on, as the window follows it
		if next, ok := c.docksOf.Load().(string); ok && next != "" {
			id = next
		}
		var docked []toolsapp.Docked
		live := false
		for _, dock := range docks {
			if shown, err := dock.Load(ctx, profile, id); err == nil && shown != nil {
				docked = append(docked, shown)
				live = live || shown.Live(time.Now())
			}
		}
		if ctx.Err() != nil {
			return
		}
		if handed || len(docked) > 0 {
			// The docks show above the prompt of this window alone, so it alone is drawn again
			c.kit.ApplyTo(c, func() tea.Cmd {
				if epoch == c.epoch {
					c.docked = docked
				}
				return nil
			})
		}
		handed = len(docked) > 0
		// Nothing is due while nothing counts and no reply runs: the loop sleeps until the window wakes it
		var due <-chan time.Time
		if live || c.working.Load() {
			due = time.After(dockEvery)
		}
		select {
		case <-ctx.Done():
			return
		case <-c.poke:
		case <-due:
		}
	}
}

// Has the docks read again at once
func (c *chat) nudge() {
	select {
	case c.poke <- struct{}{}:
	default:
	}
}

// docked returns the head of a dock and as many of its items as fit whole in the limit of rows, in order. When not all of them fit, the
// rows saying how many more there are take the last place, unless no item fits at all, when the head shows alone.
func docked(head []string, items [][]string, limit int, more func(n int) []string) []string {
	rows, shown := head, 0
	for i, item := range items {
		need := len(item)
		if i < len(items)-1 {
			need += len(more(len(items) - i - 1))
		}
		if len(rows)+need > limit {
			break
		}
		rows = append(rows, item...)
		shown++
	}
	if left := len(items) - shown; shown > 0 && left > 0 {
		rows = append(rows, more(left)...)
	}
	return rows
}

// Rows the docks show above the prompt of a window of the size, the rows they list split between them
func (c *chat) dock(w, h int) []string {
	limit := max(1, min(dockMaxRows, (h-10)/6))
	// The session's goal and the messages that wait come first, out of the same rows, then the subagents working now, then what the plugins
	// dock in what is left
	rows := c.goalRow(w)
	rows = append(rows, c.queueDock(w, limit-len(rows))...)
	left := max(1, limit-len(rows))
	// The subagents leave a row for each of the plugins' docks
	working := c.agentDock(w, max(1, left-len(c.docked)))
	rows = append(rows, working...)
	if len(c.docked) == 0 {
		return rows
	}
	// The plugins' docks share what the subagents left, a row each at least
	share := max(1, (left-len(working))/len(c.docked))
	now := time.Now()
	for _, docked := range c.docked {
		rows = append(rows, docked.Rows(w, share, now, c.kit.Env.Theme, c.folded)...)
	}
	return rows
}
