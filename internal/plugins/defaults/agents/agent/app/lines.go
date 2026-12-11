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

// lineRun tracks an executed liner command and its transcript output.
type lineRun struct {
	liner *toolsapp.Liner
	ran   toolsapp.Ran
	// Cancels the running command.
	stop func()
	// Fold ID for its transcript rows.
	id string
	// Increments on output or completion changes to trigger redraws.
	version int
}

// liner matches text against registered liner prefixes and returns the command and trimmed argument. A bare mark matches too, so the
// liner explains its usage instead of the mark reaching the model as a message.
func (d *desk) liner(text string) (*toolsapp.Liner, string, bool) {
	for i := range d.liners {
		liner := &d.liners[i]
		if line, ok := strings.CutPrefix(strings.TrimSpace(text), liner.Mark); ok && liner.Mark != "" {
			return liner, strings.TrimSpace(line), true
		}
	}
	return nil, "", false
}

// running returns the currently active lineRun, or nil if none.
func (c *chat) running() *lineRun {
	for _, run := range c.runs {
		if !run.ran.Done {
			return run
		}
	}
	return nil
}

// runLine resolves the user's shell off the UI thread and executes line.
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
			// Skip starting if stopped before launch or if the window switched sessions.
			if epoch != c.epoch || run.ran.Done {
				return nil
			}
			run.stop = liner.Run(c.kit.Env.Ctx, request, c.printed(run, epoch))
			return nil
		}
	})
}

// printed throttles async liner output snapshots to at most one UI update per frame.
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
		// Preserve the client start timestamp to order the line consistently in the transcript.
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

// stopLine cancels the currently running liner command, if any.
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

// keptLines loads persisted liner commands for the session and merges them chronologically.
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
				c.log.note("Could not load command history for this session. " + lang.Reason(failed))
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
			// Force full transcript re-layout after positions and fold IDs shift.
			c.painted.runsMoved = true
			return nil
		}
	})
}

// near reports whether two timestamps fall within 5 seconds of each other.
func near(a, b time.Time) bool {
	d := a.Sub(b)
	return d < 5*time.Second && d > -5*time.Second
}
