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
	// dockEvery is the polling interval while a reply is active or a dock has a live timer.
	dockEvery = 1500 * time.Millisecond
	// dockMaxRows caps total dock rows above the prompt.
	dockMaxRows = 5
	// dockLeaves and dockShare control how dock height scales with window height.
	dockLeaves = 10
	dockShare  = 6
)

var dockKeys = []keys.Action{
	{ID: "agent.dock", Context: keys.Session, Label: "fold", Doc: "Fold the list of background processes to one line, or unfold it"},
}

// dockedNow caches the latest rendered content and target screen for one plugin dock.
type dockedNow struct {
	shown  toolsapp.Docked
	screen string
}

// followed records id in the conversation lineage for off-thread dock loading.
func (c *chat) followed(id string) {
	if id == "" || len(c.lineage) > 0 && c.lineage[len(c.lineage)-1] == id {
		return
	}
	c.lineage = append(slices.DeleteFunc(c.lineage, func(was string) bool { return was == id }), id)
	c.docksOf.Store(slices.Clone(c.lineage))
}

// lineageMost caps how many continuation parents earlier traverses.
const lineageMost = 256

// earlier walks continuation parents backward from id, returning them oldest first.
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

// docking polls plugin docks off the UI thread across the conversation's session lineage, retaining stale data on transient failures.
func (c *chat) docking(ctx context.Context, profile string, epoch int) {
	docks := c.desk.docks
	known, _ := c.docksOf.Load().([]string)
	if len(docks) == 0 || len(known) == 0 {
		return
	}
	// Include continuation ancestors created before this window opened.
	before := c.earlier(ctx, profile, known[0])
	// Deliver updates only when docks were previously shown or newly found so idle sessions incur zero UI churn.
	handed := true
	for {
		// Pick up newly continued sessions.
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
			// Refresh only this chat window.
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
		// Sleep until woken when no timer, reply, or error retry is active.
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

// nudge wakes the docking loop to refresh immediately.
func (c *chat) nudge() {
	select {
	case c.poke <- struct{}{}:
	default:
	}
}

// dockPane tracks scroll state, header height, and click target for one dock above the prompt.
type dockPane struct {
	scroll toolsapp.Scroller
	wheel  *wheel.Wheel
	// head is the header row count from the last layout.
	head int
	// open opens the dock's screen, or nil if none.
	open func() tea.Cmd
}

// dockBlock stores one dock's rendered rows and height budget for the current frame.
type dockBlock struct {
	key         string
	head, items []string
	room        int
	open        func() tea.Cmd
}

// pane returns or creates the dockPane for key.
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

// dock lays out the goal row, queued messages, active subagents, and plugin docks above the prompt.
func (c *chat) dock(w, h int) []string {
	line := lineWidth(w)
	limit := max(1, min(dockMaxRows, (h-dockLeaves)/dockShare))
	// Allocate height budget in priority order: goal, queue, subagents, then plugin docks.
	goal := c.goalRow(line)
	left := max(limit-len(goal), 1)
	var blocks []dockBlock
	if head, items := c.queueDock(line); len(head) > 0 {
		room := min(len(items), queueDockRows, max(left-len(head), 0))
		left = max(left-len(head)-room, 1)
		block := dockBlock{key: "queue", head: head, items: items, room: room}
		// Read-only windows cannot open the interactive queue editor.
		if !c.readOnly() {
			block.open = func() tea.Cmd {
				cmd, _ := c.queue("")
				return cmd
			}
		}
		blocks = append(blocks, block)
	}
	// Reserve at least one row per plugin dock and keep subagent rows visible unless folded.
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
		// Divide remaining height evenly across plugin docks.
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
	// Copy goal rows so appended docks do not mutate the cached slice.
	rows := slices.Clip(goal)
	c.laid = c.laid[:0]
	t := c.kit.Env.Theme
	for _, b := range blocks {
		if len(rows) > 0 {
			rows = append(rows, make([]string, space.Gap)...)
		}
		p := c.pane(b.key)
		p.head, p.open = len(b.head), b.open
		// Show only the dock header when no item rows fit.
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
	// Drop scroll state for docks not rendered in this frame.
	for key, p := range c.panes {
		if !slices.Contains(c.laid, p) {
			delete(c.panes, key)
		}
	}
	return rows
}

// placeDocks offsets laid dock panes by their starting card row.
func (c *chat) placeDocks(top int) {
	for _, p := range c.laid {
		p.scroll.Place(0, top+p.scroll.Row())
	}
}

// dockAt returns the dock pane at card coordinates (x, y), or nil.
func (c *chat) dockAt(x, y int) *dockPane {
	for _, p := range c.laid {
		if p.scroll.On(x, y) {
			return p
		}
	}
	return nil
}

// onDockHead reports whether card row y falls within the dock pane's header.
func (p *dockPane) onDockHead(y int) bool {
	return y >= p.scroll.Row() && y < p.scroll.Row()+p.head
}
