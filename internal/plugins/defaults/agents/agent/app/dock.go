package app

import (
	"context"
	"time"

	tea "charm.land/bubbletea/v2"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
)

// How often the docks of a chat are read while its session works or something docked counts by the second, and while all is idle
const (
	dockEvery     = 1500 * time.Millisecond
	dockIdleEvery = 10 * time.Second
	// Rows the docks list at most, each a row the transcript loses
	dockMaxRows = 5
)

var dockKeys = []keys.Action{
	{ID: "agent.dock", Context: keys.Session, Label: "fold", Doc: "Fold the list of background processes to one line, or unfold it", Default: []string{"f7"}},
}

// Reads the docks of the session while the chat watches it, for the profile the chat is on: often while a reply runs or something docked
// counts by the second, rarely otherwise, and at once when a reply starts or ends
func (c *chat) docking(ctx context.Context, id, profile string, epoch int) {
	docks := c.desk.docks
	if len(docks) == 0 || id == "" {
		return
	}
	// Whether the chat was handed something to dock at the last reading, so a reading that finds nothing again is never handed over: an
	// idle session docks nothing, and costs the UI loop nothing. The first reading is always handed over, as the chat may show older docks
	handed := true
	for {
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
			// The docks show above the prompt of this chat alone, so it alone is drawn again
			c.kit.ApplyTo(c, func() tea.Cmd {
				if epoch == c.epoch {
					c.docked = docked
				}
				return nil
			})
		}
		handed = len(docked) > 0
		every := dockIdleEvery
		if live || c.working.Load() {
			every = dockEvery
		}
		select {
		case <-ctx.Done():
			return
		case <-c.poke:
		case <-time.After(every):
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

// Rows the docks show above the prompt of a chat of the size, the rows they list split between them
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
