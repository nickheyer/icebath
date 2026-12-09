package app

import (
	"context"
	"slices"
	"strconv"
	"time"

	tea "charm.land/bubbletea/v2"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
)

const (
	// dockEvery is how often a window reads its docks while a reply runs or a dock counts seconds.
	dockEvery = 1500 * time.Millisecond
	// dockMaxRows is the number of rows the docks list at most, each a row the transcript loses.
	dockMaxRows = 5
	// dockLeaves is the number of window rows the docks leave to the rest of the window before they list any, and dockShare the number of
	// window rows past those for each row they list.
	dockLeaves = 10
	dockShare  = 6
)

var dockKeys = []keys.Action{
	{ID: "agent.dock", Context: keys.Session, Label: "fold", Doc: "Fold the list of background processes to one line, or unfold it"},
}

// dockedNow is one dock's last reading for the session, with the screen that a click on the dock's head opens. The window keeps one
// reading per dock, in the docks' order, and shown is nil when the dock has nothing to show.
type dockedNow struct {
	shown  toolsapp.Docked
	screen string
}

// followed notes that the window now shows the session, the newest in its conversation, for the docks read off the UI loop.
func (c *chat) followed(id string) {
	if id == "" || len(c.lineage) > 0 && c.lineage[len(c.lineage)-1] == id {
		return
	}
	c.lineage = append(slices.DeleteFunc(c.lineage, func(was string) bool { return was == id }), id)
	c.docksOf.Store(slices.Clone(c.lineage))
}

// lineageMost limits how far back docking looks for the sessions that a conversation went through before the window followed it.
const lineageMost = 256

// earlier returns the sessions that the conversation went through before the session given, oldest first: each session is the parent that
// a compression continued in the next session. It reads them off the UI loop, and it stops at a session that does not continue another
// or can't be read.
func (c *chat) earlier(ctx context.Context, profile, id string) []string {
	var chain []string
	for range lineageMost {
		response, err := c.desk.sessions.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Ids: []string{id}, Profile: profile, Limit: 1,
			IncludeArchived: true, IncludeHidden: true, IncludeChildren: true, IncludeEmpty: true}})
		if err != nil || len(response.GetSessions()) == 0 {
			break
		}
		session := response.GetSessions()[0]
		parent := session.GetParentId()
		if session.GetRelation() != "continuation" || parent == "" || slices.Contains(chain, parent) {
			break
		}
		chain = append([]string{parent}, chain...)
		id = parent
	}
	return chain
}

// docking reads the docks for the window's conversation while the window watches it, for every session that the conversation went
// through, so a session's leftovers, such as its background processes, stay after a compression continued the conversation in a new one.
// It reads often while a reply runs or a dock counts seconds, and again after a while when a dock's reading failed.
// It reads immediately when a reply starts or ends, or when an idle session sends an event.
// It does not read an idle session with nothing docked.
// A dock with a failed reading keeps its last reading, so a server that is away for a moment, restarts or answers late never empties a
// dock (I3).
func (c *chat) docking(ctx context.Context, profile string, epoch int) {
	docks := c.desk.docks
	known, _ := c.docksOf.Load().([]string)
	if len(docks) == 0 || len(known) == 0 {
		return
	}
	// before lists the sessions earlier than the first session that the window followed, for example when a window opens again on a
	// continued conversation
	before := c.earlier(ctx, profile, known[0])
	// A reading must reach the window even when it finds nothing while the window may still show docks from the previous reading. That is
	// the case for the first reading and for each reading after a reading that found docks or failed. An idle session therefore costs the
	// UI loop nothing.
	handed := true
	for {
		// Each new session that continues the conversation after a compression joins the list, because the window follows that session
		if next, ok := c.docksOf.Load().([]string); ok && len(next) > 0 {
			known = next
		}
		sessions := slices.Concat(before, known)
		docked := make([]dockedNow, len(docks))
		failed := make([]bool, len(docks))
		live, found, missed := false, false, false
		for i, dock := range docks {
			shown, err := dock.Load(ctx, profile, sessions)
			switch {
			case err != nil:
				failed[i], missed = true, true
			case shown != nil:
				docked[i] = dockedNow{shown: shown, screen: dock.Screen}
				live, found = live || shown.Live(time.Now()), true
			}
		}
		if ctx.Err() != nil {
			return
		}
		if handed || found {
			// The docks show only above the prompt in this window, so only this window is drawn again
			c.kit.ApplyTo(c, func() tea.Cmd {
				if epoch != c.epoch {
					return nil
				}
				for i := range docked {
					if failed[i] && i < len(c.docked) {
						docked[i] = c.docked[i]
					}
				}
				c.docked = docked
				return nil
			})
		}
		handed = found || missed
		// Nothing is due while nothing counts, no reply runs and every dock was read: the loop sleeps until the window wakes it
		var due <-chan time.Time
		if live || missed || c.working.Load() {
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

// nudge makes the docking loop read the docks again at once
func (c *chat) nudge() {
	select {
	case c.poke <- struct{}{}:
	default:
	}
}

// dockPane is one dock above the prompt as last laid: its head, which always shows, and the rows it lists under the head, scrolled beside
// a scrollbar in the rail when they run past the rows the window gives the dock. A click on the head opens the page that lists everything
// the dock shows.
type dockPane struct {
	scroll toolsapp.Scroller
	wheel  *wheel.Wheel
	// head is the number of head rows as last laid.
	head int
	// open opens the dock's page. It is nil when the dock has no page.
	open func() tea.Cmd
}

// dockBlock is one dock's rows for a frame: its head, the rows it lists, its row limit under the head, and its page.
type dockBlock struct {
	key         string
	head, items []string
	room        int
	open        func() tea.Cmd
}

// pane returns the window's pane for the dock with the key, made on first use.
func (c *chat) pane(key string) *dockPane {
	if c.panes == nil {
		c.panes = map[string]*dockPane{}
	}
	p, ok := c.panes[key]
	if !ok {
		p = &dockPane{}
		c.panes[key] = p
	}
	return p
}

// dock returns the docks' rows above the prompt in a window w columns wide and h rows tall. Each dock is a block space.Gap rows apart from
// the next, with its text laid out from the mark column to the window's last text column. Each dock shows its head and up to its share of
// rows, and the other rows scroll into sight beside the scrollbar in the dock's rail. Each pane is placed at its row in the returned
// rows, counted from 0, and the window then moves the panes to the docks' first card row.
func (c *chat) dock(w, h int) []string {
	line := lineWidth(w)
	limit := max(1, min(dockMaxRows, (h-dockLeaves)/dockShare))
	// The session's goal and the messages that wait come first, out of the same rows, then the subagents working now, then what the plugins
	// dock in what is left
	goal := c.goalRow(line)
	left := max(limit-len(goal), 1)
	var blocks []dockBlock
	if head, items := c.queueDock(line); len(head) > 0 {
		room := min(len(items), queueDockRows, max(left-len(head), 0))
		left = max(left-len(head)-room, 1)
		block := dockBlock{key: "queue", head: head, items: items, room: room}
		// The queue's page changes the session's messages, which a window that may not write its session leaves alone
		if !c.readOnly() {
			block.open = func() tea.Cmd {
				cmd, _ := c.queue("")
				return cmd
			}
		}
		blocks = append(blocks, block)
	}
	// The subagents leave a row for each plugin dock, and keep at least one row under their head for the subagents' own rows, which scroll
	// beside the dock's scrollbar: they show as one line only while the user folded the docks, so no working subagent ever loses its row
	// to another dock or to the window's height (I4)
	plugins := 0
	for _, docked := range c.docked {
		if docked.shown != nil {
			plugins++
		}
	}
	room := max(1, left-plugins)
	if !(c.follow && c.open("spawn", true)) {
		if head, items := c.agentDock(line, room, c.folded); len(head) > 0 {
			shown := min(len(items), max(room-len(head), 1))
			left = max(left-len(head)-shown, 1)
			blocks = append(blocks, dockBlock{key: "agents", head: head, items: items, room: shown, open: func() tea.Cmd {
				cmd, _ := c.agents("")
				return cmd
			}})
		}
	}
	if plugins > 0 {
		// The plugins' docks share what the subagents left, a row each at least
		share := max(1, left/plugins)
		now := time.Now()
		for i, docked := range c.docked {
			if docked.shown == nil {
				continue
			}
			head, items := docked.shown.Rows(line, now, c.kit.Env.Theme, c.folded)
			if len(head) == 0 {
				continue
			}
			block := dockBlock{key: "dock:" + strconv.Itoa(i), head: head, items: items, room: min(len(items), share)}
			if screen := docked.screen; screen != "" {
				block.open = func() tea.Cmd { return c.kit.Open(screen, "") }
			}
			blocks = append(blocks, block)
		}
	}
	// The goal's rows are kept as drawn, so the docks are laid after them in a fresh slice
	rows := slices.Clip(goal)
	c.laid = c.laid[:0]
	t := c.kit.Env.Theme
	for _, b := range blocks {
		if len(rows) > 0 {
			rows = append(rows, make([]string, space.Gap)...)
		}
		p := c.pane(b.key)
		p.head, p.open = len(b.head), b.open
		// A dock with no room under its head shows the head alone, which opens the dock's page
		items := b.items
		if b.room == 0 {
			items = nil
		}
		if line < w {
			rows = append(rows, p.scroll.LayUnder(b.head, items, 0, len(rows), w, b.room, "", "", nil, t)...)
		} else {
			rows = append(rows, p.scroll.BareUnder(b.head, items, 0, len(rows), w, b.room)...)
		}
		c.laid = append(c.laid, p)
	}
	// A dock that is not shown in this frame ignores presses, drags and wheel turns, and starts from its first row when it shows again
	for key, p := range c.panes {
		if !slices.Contains(c.laid, p) {
			delete(c.panes, key)
		}
	}
	return rows
}

// placeDocks moves the panes laid this frame by the rows above the docks, once the window knows the card row the docks start at.
func (c *chat) placeDocks(top int) {
	for _, p := range c.laid {
		p.scroll.Place(0, top+p.scroll.Row())
	}
}

// dockAt returns the dock pane laid on the card cell x, y, nil when none is there.
func (c *chat) dockAt(x, y int) *dockPane {
	for _, p := range c.laid {
		if p.scroll.On(x, y) {
			return p
		}
	}
	return nil
}

// onDockHead reports whether the card row y is one of the pane's head rows in the last drawing.
func (p *dockPane) onDockHead(y int) bool {
	return y >= p.scroll.Row() && y < p.scroll.Row()+p.head
}
