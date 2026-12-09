package app

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// A line the user ran in the window after a liner's mark, and what it printed so far
type lineRun struct {
	liner *toolsapp.Liner
	ran   toolsapp.Ran
	// Ends it while it runs
	stop func()
	// Fold id for its rows in the transcript
	id string
	// Count that moves whenever its output or how it ended changes, so its rows are drawn again only then
	version int
}

// The liner with a mark that starts the text, and the line after the mark. false for text no liner takes
func (d *desk) liner(text string) (*toolsapp.Liner, string, bool) {
	for i := range d.liners {
		liner := &d.liners[i]
		if line, ok := strings.CutPrefix(text, liner.Mark); ok && liner.Mark != "" && strings.TrimSpace(line) != "" {
			return liner, strings.TrimSpace(line), true
		}
	}
	return nil, "", false
}

// Line running now, nil when none is
func (c *chat) running() *lineRun {
	for _, run := range c.runs {
		if !run.ran.Done {
			return run
		}
	}
	return nil
}

// Runs the line in the window and shows its output under it while it prints. One line runs at a time. The user's shell is found off the
// UI loop, because finding it reads the disk, and the line starts once the shell is found
func (c *chat) runLine(liner *toolsapp.Liner, line string) tea.Cmd {
	c.follow = true
	if c.running() != nil {
		c.log.note("A line is still running. Press " + c.kit.WM.Keys().Display("session.stop") + " to stop it, then run another.")
		return nil
	}
	run := &lineRun{liner: liner, ran: toolsapp.Ran{Time: time.Now(), Line: line}, id: fmt.Sprintf("line:%d", len(c.runs))}
	c.runs = append(c.runs, run)
	c.painted.runsMoved = true
	epoch, still := c.epoch, c.kit.Still()
	request := toolsapp.Run{Session: c.id, Profile: c.on(), Folder: c.kit.Env.WorkDir(), Line: line}
	return tui.Async(func() func() tea.Cmd {
		request.Shell = still.Env.Shell().Path
		return func() tea.Cmd {
			// A line stopped before it started, or one of a session the window left meanwhile, never starts
			if epoch != c.epoch || run.ran.Done {
				return nil
			}
			run.stop = liner.Run(c.kit.Env.Ctx, request, c.printed(run, epoch))
			return nil
		}
	})
}

// Takes what the line printed and how it ended from the liner, which reports off the UI loop. Each report covers all output so far, so
// the newest one kept replaces those before it, and the window takes it in at most once a frame however fast the line prints
func (c *chat) printed(run *lineRun, epoch int) func(ran toolsapp.Ran) {
	var mu sync.Mutex
	var latest toolsapp.Ran
	queued := false
	take := func() tea.Cmd {
		mu.Lock()
		ran := latest
		queued = false
		mu.Unlock()
		if epoch != c.epoch {
			return nil
		}
		at := run.ran.Time
		run.ran = ran
		run.version++
		// The time the line started orders it among the messages, whatever time the server says it ran at
		if at.IsZero() || ran.Time.IsZero() {
			run.ran.Time = at
		}
		if !run.ran.Time.Equal(at) {
			c.painted.runsMoved = true
		}
		if ran.Done {
			run.stop = nil
		}
		return nil
	}
	return func(ran toolsapp.Ran) {
		mu.Lock()
		latest = ran
		queue := !queued
		queued = true
		mu.Unlock()
		if queue {
			time.AfterFunc(streamFrame, func() { c.kit.ApplyTo(c, take) })
		}
	}
}

// Stops the line running now, one that has not started yet before it does. Nothing when none runs
func (c *chat) stopLine() tea.Cmd {
	switch run := c.running(); {
	case run == nil:
	case run.stop != nil:
		run.stop()
	default:
		run.ran.Done, run.ran.Stopped = true, true
		run.version++
	}
	return nil
}

// Reads the lines run in the session before, placing them among its messages by the time each ran. The line running now stays
func (c *chat) keptLines(epoch int) tea.Cmd {
	id, profile := c.id, c.on()
	if id == "" || len(c.desk.liners) == 0 {
		return nil
	}
	liners := c.desk.liners
	return tui.Async(func() func() tea.Cmd {
		var found []*lineRun
		var failed error
		for i := range liners {
			liner := &liners[i]
			if liner.Kept == nil {
				continue
			}
			kept, err := liner.Kept(c.kit.Env.Ctx, id, profile)
			if err != nil {
				failed = err
				continue
			}
			for _, ran := range kept {
				found = append(found, &lineRun{liner: liner, ran: ran})
			}
		}
		return func() tea.Cmd {
			if epoch != c.epoch || c.id != id {
				return nil
			}
			if failed != nil {
				c.log.note("The lines you ran in this session could not be read. " + lang.Reason(failed))
			}
			var live []*lineRun
			for _, run := range c.runs {
				if !run.ran.Done || !slices.ContainsFunc(found, func(k *lineRun) bool { return k.ran.Line == run.ran.Line && near(k.ran.Time, run.ran.Time) }) {
					live = append(live, run)
				}
			}
			c.runs = append(found, live...)
			slices.SortStableFunc(c.runs, func(a, b *lineRun) int { return a.ran.Time.Compare(b.ran.Time) })
			for i, run := range c.runs {
				run.id = fmt.Sprintf("line:%d", i)
			}
			// Their places and their folds moved, so every line is drawn again where it now goes
			c.painted.runsMoved = true
			return nil
		}
	})
}

// Whether two times belong to one line, taken once by the app and once by the server
func near(a, b time.Time) bool {
	d := a.Sub(b)
	return d < 5*time.Second && d > -5*time.Second
}
