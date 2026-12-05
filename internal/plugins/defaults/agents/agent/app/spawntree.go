package app

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Keymap context of the spawn tree
const spawnContext = "agent.spawntree"

var spawnKeys = []keys.Action{
	{ID: "agent.spawntree.tail", Context: spawnContext, Label: "follow", Doc: "Follow the selected subagent's live activity", Default: []string{"enter", "t"}},
	{ID: "agent.spawntree.open", Context: spawnContext, Label: "open", Doc: "Open the selected subagent's session", Default: []string{"o"}},
	{ID: "agent.spawntree.detail", Context: spawnContext, Label: "details", Doc: "Show the selected subagent's details", Default: []string{"d"}},
	{ID: "agent.spawntree.steer", Context: spawnContext, Label: "steer", Doc: "Send instructions to the selected subagent for its next step", Default: []string{"e"}},
	{ID: "agent.spawntree.kill", Context: spawnContext, Label: "stop", Doc: "Stop the selected subagent", Default: []string{"x"}},
	{ID: "agent.spawntree.subtree", Context: spawnContext, Label: "stop all", Doc: "Stop the selected subagent and its descendants", Default: []string{"X"}},
	{ID: "agent.spawntree.pause", Context: spawnContext, Label: "pause", Doc: "Pause or resume new subagent launches", Default: []string{"p"}},
	{ID: "agent.spawntree.sort", Context: spawnContext, Label: "sort", Doc: "Sort by start time, status, duration, or tool calls", Default: []string{"s"}},
	{ID: "agent.spawntree.filter", Context: spawnContext, Label: "filter", Doc: "Filter by active, failed, or childless subagents", Default: []string{"f"}},
	{ID: "agent.spawntree.older", Context: spawnContext, Label: "previous", Doc: "Show subagents from the previous reply", Default: []string{"["}},
	{ID: "agent.spawntree.newer", Context: spawnContext, Label: "next", Doc: "Show subagents from the next or current reply", Default: []string{"]"}},
	{ID: "agent.spawntree.more", Context: spawnContext, Label: "more", Doc: "Show all subagent actions", Default: []string{"m", "ctrl+o"}},
}

var (
	// Ways the tree is sorted and parts of it shown, as the note and the status say them, in the order the keys step through them
	spawnSorts   = []string{"the order they started", "status", "time, slowest first", "tool calls, most first"}
	spawnFilters = []string{"all subagents", "only working subagents", "only failed subagents", "subagents without children"}
	// Order the status sort puts subagents in, those that need a look first
	spawnRank = map[string]int{"running": 0, "queued": 1, "failed": 2, "error": 2, "timeout": 3, "interrupted": 3, "completed": 4}
)

// The spawn tree screen of a window: the live fan-out of its session or a finished tree, with its controls
type spawnScreen struct {
	chat *chat
	hub  *cards.Hub
	list *cards.List
	// 0 for the live turn, k for the kth newest finished tree of the window. A tree loaded from disk in place of both
	index  int
	loaded *agentv1.SpawnTree
	sort   int
	filter int
	// How delegation stands for the session, as the server last said
	status *agentv1.SubagentsResponse
	nodes  []*spawnNode
	closed bool
	// Count that moves as what the tree shows changes, and the rows as last made with what they were made for, kept while none of it moved
	drawn int
	made  spawnMade
	rows  [][]string
	// A row of the rows as last made counts a running time, so they are made again as it moves on. Kept for the reading of the status too,
	// which has them drawn again each second meanwhile
	ticking  bool
	counting atomic.Bool
	// Lines of the detail pane of each row as last said, for the rows as last made
	details []spawnDetail
	// Totals of the whole tree as the rows were last made, which the lines above it say
	summary string
	// A tree is being read from a file, and why it could not be, which the screen says in place of its rows
	reading bool
	failed  string
}

// What the rows of the tree were made for: the count of its changes, the order and the part shown, the tree, the look, and the tenth of
// a second running times were counted at while one runs
type spawnMade struct {
	ok           bool
	drawn        int
	sort, filter int
	index        int
	loaded       *agentv1.SpawnTree
	look         theme.ID
	tick         int64
}

// Lines of the detail pane of one row as last said, with whether the row cut its goal and showed its model and its time, which the lines
// say where the row does not
type spawnDetail struct {
	ok, cut, model, took bool
	lines                []string
}

// Notes that what the tree shows changed. Subagent events come fast, so nothing is made here: the tree's rows are made again once, when
// the list next reads them, and every card reads what it shows again at the next frame
func (s *spawnScreen) refresh() {
	if s != nil && s.list != nil && !s.closed {
		s.drawn++
		cards.Stir()
	}
}

// The tree shown: the live one has no snapshot
func (s *spawnScreen) snapshot() *agentv1.SpawnTree {
	if s.loaded != nil {
		return s.loaded
	}
	if s.index > 0 && s.index <= len(s.chat.spawn.trees) {
		return s.chat.spawn.trees[s.index-1]
	}
	return nil
}

func (s *spawnScreen) replay() bool { return s.snapshot() != nil }

// Subagents shown: those of the snapshot, otherwise the session's one list of them (subagents.go)
func (s *spawnScreen) agents() []*agentv1.Subagent {
	if snap := s.snapshot(); snap != nil {
		return snap.GetSubagents()
	}
	return s.chat.subagents()
}

// Nodes of the tree in view, sorted and filtered as asked
func (s *spawnScreen) prepare(tree []*spawnNode) []*spawnNode {
	nodes := flatten(tree)
	now := time.Now()
	switch s.filter {
	case 1:
		nodes = slices.DeleteFunc(nodes, func(n *spawnNode) bool { return !inFlight(n.agent.GetStatus()) })
	case 2:
		nodes = slices.DeleteFunc(nodes, func(n *spawnNode) bool {
			status := n.agent.GetStatus()
			return status != "failed" && status != "error" && status != "timeout" && status != "interrupted"
		})
	case 3:
		nodes = slices.DeleteFunc(nodes, func(n *spawnNode) bool { return len(n.children) > 0 })
	}
	switch s.sort {
	case 1:
		slices.SortStableFunc(nodes, func(x, y *spawnNode) int {
			return cmp.Compare(rankOf(x.agent.GetStatus()), rankOf(y.agent.GetStatus()))
		})
	case 2:
		slices.SortStableFunc(nodes, func(x, y *spawnNode) int {
			a, _ := elapsed(x.agent, now)
			b, _ := elapsed(y.agent, now)
			return cmp.Compare(b, a)
		})
	case 3:
		slices.SortStableFunc(nodes, func(x, y *spawnNode) int { return cmp.Compare(y.agg.tools, x.agg.tools) })
	}
	return nodes
}

// Whether the subagent of the id still runs, as the session's list of them says
func (s *spawnScreen) active(id string) bool {
	return slices.ContainsFunc(s.chat.subagents(), func(a *agentv1.Subagent) bool { return a.GetId() == id && inFlight(a.GetStatus()) })
}

func rankOf(status string) int {
	if rank, ok := spawnRank[status]; ok {
		return rank
	}
	return 5
}

// Columns of the tree: the subagent's task, what it is doing, its model, its tool calls, how long it ran and the tokens it used
var spawnColumns = []render.Column{{Title: "Subagent", Flex: 3}, {Title: "Status"}, {Title: "Model", Flex: 1}, {Title: "Tools", Right: true},
	{Title: "Time", Right: true}, {Title: "Tokens", Right: true}}

// Opens the spawn tree of the window: the live reply, or the kth newest finished tree, or a tree read from disk
func (c *chat) openTree(index int, loaded *agentv1.SpawnTree) tea.Cmd {
	return c.showTree(&spawnScreen{chat: c, index: index, loaded: loaded})
}

// Makes the rows of the tree again: the totals of the whole tree the lines above it say, the nodes in view sorted and filtered, and the
// cells of each, the details said of them forgotten
func (s *spawnScreen) build() {
	t := s.chat.kit.Env.Theme
	tree := spawnTree(s.agents())
	s.summary = ""
	if len(tree) > 0 {
		s.summary = spawnSummary(spawnTotals(tree))
	}
	s.nodes = s.prepare(tree)
	now := time.Now()
	s.ticking = false
	rows := make([][]string, len(s.nodes))
	for i, n := range s.nodes {
		a := n.agent
		took := ""
		if ran, ok := elapsed(a, now); ok {
			took = render.Elapsed(ran)
			s.ticking = s.ticking || a.GetDurationSeconds() <= 0
		}
		goal := strings.Repeat(" ", space.Lead*int(a.GetDepth())) + statusGlyph(a.GetStatus(), t) + " " + cmp.Or(strs.Line(a.GetGoal()), "Subagent")
		rows[i] = []string{goal, statusWord(a.GetStatus()), a.GetModel(), strconv.Itoa(int(a.GetToolCount())),
			took, render.Tokens(int(a.GetInputTokens() + a.GetOutputTokens()))}
	}
	s.rows, s.details = rows, make([]spawnDetail, len(rows))
	s.counting.Store(s.ticking)
}

// Shows the subagents of the session over its window
func (c *chat) showTree(s *spawnScreen) tea.Cmd {
	kit := c.kit
	t := kit.Env.Theme
	s.list = cards.NewList(kit.Env, cards.ListSpec{
		Title: "Subagents",
		Glyph: t.Glyphs.Agent,
		Key:   "tui:agents",
		// The keys of the tree are shared rather than its own, so each works while the footer shows only the five most used
		Context: cards.HubContext,
		Shared:  []string{spawnContext},
		Primary: "agent.spawntree.tail",
		Intro:   s.intro,
		Columns: spawnColumns,
		Yield:   []int{2, 5, 3},
		// The very rows of before while nothing they show moved, so a frame that reads them costs nothing
		Rows: func() [][]string {
			made := spawnMade{ok: true, drawn: s.drawn, sort: s.sort, filter: s.filter, index: s.index, loaded: s.loaded, look: kit.Env.Theme.ID()}
			if s.ticking {
				made.tick = spawnTick(time.Now())
			}
			if made != s.made {
				s.made = made
				s.build()
			}
			return s.rows
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(s.nodes) || i >= len(s.details) {
				return nil
			}
			cut, model, took := s.list.Cut(i, 0), !s.list.Shows(2), !s.list.Shows(4)
			if d := s.details[i]; d.ok && d.cut == cut && d.model == model && d.took == took {
				return d.lines
			}
			lines := s.detail(s.nodes[i], i)
			s.details[i] = spawnDetail{ok: true, cut: cut, model: model, took: took, lines: lines}
			return lines
		},
		Empty: func() string {
			switch {
			case s.failed != "":
				return s.failed
			case s.reading:
				return cards.Loading
			case s.replay():
				return "That reply had no subagents."
			}
			return "No subagents yet."
		},
		Status: s.trailer,
		Banner: s.banner,
		Free: map[string]bool{"agent.spawntree.pause": true, "agent.spawntree.sort": true, "agent.spawntree.filter": true, "agent.spawntree.older": true,
			"agent.spawntree.newer": true, "agent.spawntree.more": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			more := wm.Hint{Action: "agent.spawntree.more"}
			// The subagents of a session this terminal may not write are read and opened, never changed
			fixed := s.replay() || c.readOnly()
			switch {
			case i < 0 && fixed:
				return []wm.Hint{{Action: "agent.spawntree.older"}, {Action: "agent.spawntree.newer"}, more}
			case i < 0:
				return []wm.Hint{s.pauseHint(), {Action: "agent.spawntree.filter"}, {Action: "agent.spawntree.older"}, more}
			case fixed || !inFlight(s.nodes[i].agent.GetStatus()):
				return []wm.Hint{{Action: "agent.spawntree.tail", Label: "read"}, {Action: "agent.spawntree.open"},
					{Action: "agent.spawntree.detail"}, {Action: "agent.spawntree.filter"}, more}
			}
			return []wm.Hint{{Action: "agent.spawntree.tail"}, {Action: "agent.spawntree.open"}, {Action: "agent.spawntree.steer"},
				{Action: "agent.spawntree.kill"}, more}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"agent.spawntree.tail":   func(_ *cards.List, i int) tea.Cmd { return s.tail(s.nodes[i].agent) },
			"agent.spawntree.open":   func(_ *cards.List, i int) tea.Cmd { return s.open(s.nodes[i].agent) },
			"agent.spawntree.detail": func(_ *cards.List, i int) tea.Cmd { return s.page(s.nodes[i]) },
			"agent.spawntree.steer":  func(_ *cards.List, i int) tea.Cmd { return s.live(func() tea.Cmd { return s.steer(s.nodes[i].agent) }) },
			"agent.spawntree.kill": func(_ *cards.List, i int) tea.Cmd {
				return s.live(func() tea.Cmd { return s.kill([]*agentv1.Subagent{s.nodes[i].agent}) })
			},
			"agent.spawntree.subtree": func(_ *cards.List, i int) tea.Cmd {
				return s.live(func() tea.Cmd { return s.kill(subtree(s.nodes[i])) })
			},
			"agent.spawntree.pause":  func(*cards.List, int) tea.Cmd { return s.live(s.pause) },
			"agent.spawntree.sort":   func(*cards.List, int) tea.Cmd { return s.resort() },
			"agent.spawntree.filter": func(*cards.List, int) tea.Cmd { return s.refilter() },
			"agent.spawntree.older":  func(*cards.List, int) tea.Cmd { return s.step(1) },
			"agent.spawntree.newer":  func(*cards.List, int) tea.Cmd { return s.step(-1) },
			"agent.spawntree.more": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(s.nodes) {
					return s.more(nil)
				}
				return s.more(s.nodes[i])
			},
		},
	})
	s.list.ToggleDetail()
	s.hub = kit.Hub("tui:agents", s.list)
	// The list follows the subagents the server runs while it shows, and stops with the screen
	unwatch := c.desk.registry.watch(func() tea.Cmd {
		s.refresh()
		return kit.WM.Touch(s.hub)
	})
	s.hub.OnClose(func() tea.Cmd {
		unwatch()
		s.closed = true
		if c.tree == s {
			c.tree = nil
		}
		return nil
	})
	c.tree = s
	return tea.Batch(kit.WM.ShowOverlay(s.hub), s.limits(), s.tick())
}

// Reads once how delegation stands for the session: its caps, whether new subagents are held back, and those that failed in the
// background
func (s *spawnScreen) limits() tea.Cmd {
	c := s.chat
	if c.id == "" {
		return nil
	}
	kit, session, on := c.kit, c.id, c.on()
	return tui.AsyncTo(s.hub, func() func() tea.Cmd {
		response, err := c.desk.agents.Subagents(kit.Env.Ctx, &agentv1.SubagentsRequest{SessionId: session, Profile: on})
		if err != nil {
			return nil
		}
		return func() tea.Cmd {
			s.status, c.limits = response, response
			s.refresh()
			return nil
		}
	})
}

// Draws the rows again each second while one of them counts a running time, until the screen closes
func (s *spawnScreen) tick() tea.Cmd {
	return tui.After(s.chat.kit.Env.Ctx, time.Second, func() tea.Cmd {
		if s.closed {
			return nil
		}
		var cmd tea.Cmd
		if s.counting.Load() {
			// The rows count the second that passed as the list reads them again
			cards.Stir()
			cmd = s.chat.kit.WM.Touch(s.hub)
		}
		return tea.Batch(cmd, s.tick())
	})
}

// Button that holds new subagents back, or lets them start again
func (s *spawnScreen) pauseHint() wm.Hint {
	if s.status.GetPaused() {
		return wm.Hint{Action: "agent.spawntree.pause", Label: "resume"}
	}
	return wm.Hint{Action: "agent.spawntree.pause"}
}

// Sorts the tree the next way and says which
func (s *spawnScreen) resort() tea.Cmd {
	s.sort = (s.sort + 1) % len(spawnSorts)
	s.refresh()
	return s.hub.Say("Sorted by "+spawnSorts[s.sort]+".", cards.NoteInfo)
}

// Shows the next part of the tree and says which
func (s *spawnScreen) refilter() tea.Cmd {
	s.filter = (s.filter + 1) % len(spawnFilters)
	s.refresh()
	return s.hub.Say("Showing "+spawnFilters[s.filter]+".", cards.NoteInfo)
}

// Everything the view does, with the highlighted subagent and with all of them, in a view of its own, each row with the key that does it
// straight from the list
func (s *spawnScreen) more(n *spawnNode) tea.Cmd {
	var deeds []deed
	title := "Subagents"
	// The subagents of a session this terminal may not write are read and opened, never changed
	fixed := s.replay() || s.chat.readOnly()
	if n != nil {
		a := n.agent
		title = cmp.Or(strs.Line(a.GetGoal()), "Subagent")
		const own = "This subagent"
		follow := deed{"Follow what it does", own, "agent.spawntree.tail", "follow", func() tea.Cmd { return s.tail(a) }}
		if s.replay() || !inFlight(a.GetStatus()) {
			follow.title, follow.verb = "Read its transcript", "read"
		}
		deeds = append(deeds, follow, deed{"Open its session", own, "agent.spawntree.open", "open", func() tea.Cmd { return s.open(a) }},
			deed{"Show everything known about it", own, "agent.spawntree.detail", "show", func() tea.Cmd { return s.page(n) }})
		if !fixed && inFlight(a.GetStatus()) {
			deeds = append(deeds,
				deed{"Send it a note", own, "agent.spawntree.steer", "steer", func() tea.Cmd { return s.steer(a) }},
				deed{"Stop it", own, "agent.spawntree.kill", "stop", func() tea.Cmd { return s.kill([]*agentv1.Subagent{a}) }})
		}
		if !fixed && len(n.children) > 0 {
			deeds = append(deeds, deed{"Stop it and every subagent under it", own, "agent.spawntree.subtree", "stop all", func() tea.Cmd { return s.kill(subtree(n)) }})
		}
	}
	const all = "All subagents"
	if !fixed {
		pause := deed{"Hold new subagents back", all, "agent.spawntree.pause", "pause", s.pause}
		if s.status.GetPaused() {
			pause.title, pause.verb = "Let new subagents start again", "resume"
		}
		deeds = append(deeds, pause)
	}
	next := func(list []string, at int) string { return list[(at+1)%len(list)] }
	deeds = append(deeds,
		deed{"Sort by " + next(spawnSorts, s.sort), all, "agent.spawntree.sort", "sort", s.resort},
		deed{"Show " + next(spawnFilters, s.filter), all, "agent.spawntree.filter", "show", s.refilter})
	if s.loaded == nil && s.index < len(s.chat.spawn.trees) {
		deeds = append(deeds, deed{"Show subagents from the previous reply", all, "agent.spawntree.older", "show", func() tea.Cmd { return s.step(1) }})
	}
	if s.loaded == nil && s.index > 0 {
		deeds = append(deeds, deed{"Show the next reply's subagents", all, "agent.spawntree.newer", "show", func() tea.Cmd { return s.step(-1) }})
	}
	return showDeeds(s.chat.kit, s.hub, title, deeds)
}

// Answer of the question asked on the loop that paints, false once the app stops
func (s *spawnScreen) onUI(ask func() bool) bool {
	kit := s.chat.kit
	answer := make(chan bool, 1)
	kit.Apply(func() tea.Cmd { answer <- ask(); return nil })
	select {
	case yes := <-answer:
		return yes
	case <-kit.Env.Ctx.Done():
		return false
	}
}

// Runs the control on the subagents of the reply running now. Those of a reply that ended take none, and nor do those of a session this
// terminal may not write
func (s *spawnScreen) live(action func() tea.Cmd) tea.Cmd {
	switch {
	case s.replay():
		return s.hub.Fail("These subagents finished, so they can't be changed.")
	case s.chat.readOnly():
		return s.hub.Fail(s.chat.runBy())
	}
	return action()
}

// Opens the session the subagent runs in, in a window of its own
func (s *spawnScreen) open(a *agentv1.Subagent) tea.Cmd {
	if a.GetSessionId() == "" {
		return s.hub.Fail("This subagent has no separate session.")
	}
	return tea.Batch(s.hub.Leave(), s.chat.kit.OpenSession(s.chat.on(), a.GetSessionId()))
}

// The subagent and every subagent under it, the deepest first
func subtree(node *spawnNode) []*agentv1.Subagent {
	var out []*agentv1.Subagent
	var walk func(n *spawnNode)
	walk = func(n *spawnNode) {
		for _, child := range n.children {
			walk(child)
		}
		if inFlight(n.agent.GetStatus()) {
			out = append(out, n.agent)
		}
	}
	walk(node)
	return out
}

// Stops the subagents after a question, as their runs cannot be started again
func (s *spawnScreen) kill(agents []*agentv1.Subagent) tea.Cmd {
	if len(agents) == 0 {
		return s.hub.Fail("Nothing is running there to stop.")
	}
	name := "“" + cmp.Or(strs.Line(agents[0].GetGoal()), agents[0].GetId()) + "”"
	stop := func() tea.Cmd {
		if len(agents) > 1 {
			s.hub.Busy("Stopping " + strs.Count(len(agents), "subagent") + "...")
		} else {
			s.hub.Busy("Stopping " + name + "...")
		}
		kit, id, on := s.chat.kit, s.chat.id, s.chat.on()
		return tui.Async(func() func() tea.Cmd {
			// How many stopped, how many had finished before the stop came, and why one did not stop
			var failed error
			stopped, finished := 0, 0
			for _, a := range agents {
				response, err := s.chat.desk.agents.Interrupt(kit.Env.Ctx, &agentv1.InterruptRequest{SessionId: id, SubagentId: a.GetId(), Profile: on})
				switch {
				case err != nil:
					failed = err
				case response.GetFound():
					stopped++
				default:
					finished++
				}
			}
			return func() tea.Cmd {
				many := len(agents) > 1
				switch {
				case failed != nil && !many:
					return s.hub.Fail("The subagent did not stop. " + tui.Reason(failed))
				case failed != nil:
					return s.hub.Fail(fmt.Sprintf("Stopped %d of %s. The others did not stop. %s", stopped, strs.Count(len(agents), "subagent"),
						tui.Reason(failed)))
				case !many && finished > 0:
					return s.hub.Fail(name + " had already finished.")
				case many && stopped == 0:
					return s.hub.Fail("Every one of the " + strs.Count(len(agents), "subagent") + " had already finished.")
				case many && finished > 0:
					return s.hub.Done(fmt.Sprintf("Stopped %d of %s. The others had already finished.", stopped, strs.Count(len(agents), "subagent")))
				case many:
					return s.hub.Done("Stopped " + strs.Count(len(agents), "subagent") + ".")
				}
				return s.hub.Done("Stopped " + name + ".")
			}
		})
	}
	q := cards.Question{Text: "Stop " + strs.Count(len(agents), "subagent") + "? What they did so far still comes back to the agent.", Verb: "Stop"}
	if len(agents) == 1 {
		q.Text = "Stop " + name + "? What it did so far still comes back to the agent."
	}
	s.list.Confirm(q, stop)
	return nil
}

func (s *spawnScreen) pause() tea.Cmd {
	kit, id, on := s.chat.kit, s.chat.id, s.chat.on()
	paused := !s.status.GetPaused()
	return tui.Async(func() func() tea.Cmd {
		response, err := s.chat.desk.agents.Pause(kit.Env.Ctx, &agentv1.PauseRequest{Paused: paused, SessionId: id, Profile: on})
		return func() tea.Cmd {
			if err != nil {
				return s.hub.Fail(tui.Reason(err))
			}
			if s.status == nil {
				s.status = &agentv1.SubagentsResponse{}
			}
			s.status.Paused = response.GetPaused()
			s.chat.limits = s.status
			s.refresh()
			if response.GetPaused() {
				return s.hub.Done("New subagents are now held back. Running subagents continue.")
			}
			return s.hub.Done("New subagents can start again.")
		}
	})
}

// Asks for the note to steer the subagent with and sends it
func (s *spawnScreen) steer(a *agentv1.Subagent) tea.Cmd {
	kit := s.chat.kit
	var form *cards.Form
	form = cards.NewForm(kit.Env, cards.FormSpec{
		Title:  "Steer",
		Intro:  []string{"Send “" + cmp.Or(strs.Line(a.GetGoal()), a.GetId()) + "” a note. It reads the note at its next step, without stopping."},
		Submit: "Send",
		Fields: []cards.Field{{ID: "text", Label: "Note", Required: true, Help: "What the subagent should know."}},
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			text, id, on := strings.TrimSpace(values["text"]), s.chat.id, s.chat.on()
			return tea.Batch(s.hub.Close(form), tui.Async(func() func() tea.Cmd {
				response, err := s.chat.desk.agents.Steer(kit.Env.Ctx, &agentv1.SteerRequest{SessionId: id, SubagentId: a.GetId(), Text: text, Profile: on})
				return func() tea.Cmd {
					switch {
					case err != nil:
						return s.hub.Fail(tui.Reason(err))
					case !response.GetQueued():
						return s.hub.Fail(cmp.Or(response.GetReason(), "The subagent did not take the note."))
					}
					return s.hub.Done("Note sent. The queue shows it until the subagent reads it.")
				}
			}))
		},
	})
	return s.hub.Push(form)
}

// Steps through the finished trees: older away from the live reply, newer back to it
func (s *spawnScreen) step(delta int) tea.Cmd {
	if s.loaded != nil {
		return s.hub.Fail("These subagents came from a file, so there is no reply before or after.")
	}
	next := s.index + delta
	switch {
	case next < 0:
		return s.hub.Say("This is the newest reply, and it is still running.", cards.NoteInfo)
	case next > len(s.chat.spawn.trees):
		return s.hub.Say("This is the oldest reply kept.", cards.NoteInfo)
	}
	s.index = next
	s.refresh()
	if next == 0 {
		return s.hub.Say("Showing the reply running now.", cards.NoteInfo)
	}
	return s.hub.Say(fmt.Sprintf("Showing reply %d of %d.", next, len(s.chat.spawn.trees)), cards.NoteInfo)
}

// Lines above the list: who runs the session when this terminal may not write it, which reply the subagents are of, how far delegation may
// go and whether new subagents are held back, and the totals
func (s *spawnScreen) intro() []string {
	var lines []string
	if s.chat.readOnly() {
		lines = append(lines, render.Warm(s.chat.runBy()+" You can read its subagents and open their sessions.", s.chat.kit.Env.Theme))
	}
	if snap := s.snapshot(); snap != nil {
		head := "Subagents from a finished reply"
		if s.index > 0 {
			head = fmt.Sprintf("Subagents from reply %d out of %d", s.index, len(s.chat.spawn.trees))
		}
		if label := snap.GetLabel(); label != "" {
			head += ": " + label
		}
		lines = append(lines, head+".")
	} else {
		line := "Subagents from the running reply."
		if n := s.status.GetMaxConcurrentChildren(); n > 0 {
			line += fmt.Sprintf(" Up to %d run at once.", n)
		}
		if n := s.status.GetMaxSpawnDepth(); n > 0 {
			line += " They nest up to " + strs.Count(int(n), "level") + " deep."
		}
		if s.status.GetPaused() {
			line += " New subagents are held back."
		}
		lines = append(lines, line)
	}
	// The totals as the rows were last made, which the list reads before these lines
	if s.summary != "" {
		lines = append(lines, render.Dim(s.summary, s.chat.kit.Env.Theme))
	}
	return lines
}

// Trailer of the frame: the sort and the part of the tree shown, each only when it is not the first one
func (s *spawnScreen) trailer() string {
	var parts []string
	if s.filter > 0 {
		parts = append(parts, "Showing "+spawnFilters[s.filter])
	}
	if s.sort > 0 {
		parts = append(parts, "Sorted by "+spawnSorts[s.sort])
	}
	return strings.Join(parts, " · ")
}

// Line above the tree: the session's failed background subagents of the last day, for the live reply
func (s *spawnScreen) banner() string {
	if s.replay() || len(s.status.GetFailed()) == 0 {
		return ""
	}
	failed := s.status.GetFailed()
	first := failed[0]
	said := strs.Count(len(failed), "subagent") + " started in the background failed in the last day."
	if len(failed) == 1 {
		said = "A subagent started in the background failed in the last day."
	}
	newest := "The newest, “" + cmp.Or(strs.Line(first.GetGoal()), "subagent") + "”"
	if word := statusWord(first.GetStatus()); word != "" {
		newest += ", " + strings.ToLower(word)
	}
	if reason := strs.Line(first.GetError()); reason != "" {
		newest += ": " + reason
	}
	return said + " " + strs.Sentence(newest)
}

// What is known of the subagent: in full for its own page, a row below zero, otherwise the short form the detail pane shows, which leaves
// out what the row in hand already says
func (s *spawnScreen) detail(n *spawnNode, row int) []string {
	t := s.chat.kit.Env.Theme
	a := n.agent
	full := row < 0
	var lines, meta []string
	if full || s.list.Cut(row, 0) {
		lines = append(lines, render.Heading(cmp.Or(strs.Line(a.GetGoal()), "Subagent"), t))
	}
	if word := statusWord(a.GetStatus()); full && word != "" {
		meta = append(meta, word)
	}
	if model := a.GetModel(); model != "" && (full || !s.list.Shows(2)) {
		meta = append(meta, "Model: "+model)
	}
	if depth := a.GetDepth(); depth > 0 {
		meta = append(meta, fmt.Sprintf("%d levels down", depth))
	}
	if ran, ok := elapsed(a, time.Now()); ok && (full || !s.list.Shows(4)) {
		meta = append(meta, "Ran for "+render.Elapsed(ran))
	}
	if calls := a.GetApiCalls(); calls > 0 {
		meta = append(meta, strs.Count(int(calls), "step"))
	}
	if len(meta) > 0 {
		lines = append(lines, render.Dim(strings.Join(meta, " · "), t))
	}
	tokens := fmt.Sprintf("Tokens: %s read, %s written", render.Tokens(int(a.GetInputTokens())), render.Tokens(int(a.GetOutputTokens())))
	if a.GetReasoningTokens() > 0 {
		tokens += ", " + render.Tokens(int(a.GetReasoningTokens())) + " reasoning"
	}
	if a.GetCost() > 0 {
		tokens += " · Cost " + render.Money(a.GetCost())
	}
	tools := "Tools: " + strs.Count(int(a.GetToolCount()), "call")
	if n.agg.tools != int(a.GetToolCount()) {
		tools += fmt.Sprintf(", %d with the subagents under it", n.agg.tools)
	}
	lines = append(lines, render.Dim(tokens+" · "+tools, t))
	if n.agg.descendants > 0 {
		under := "Under it: " + strs.Count(n.agg.descendants, "subagent") + ", " + strs.Count(n.agg.depth, "level") + " deep"
		if n.agg.active > 0 {
			under += fmt.Sprintf(", %d working", n.agg.active)
		}
		lines = append(lines, render.Dim(under+", "+render.Tokens(int(n.agg.input+n.agg.output))+" tokens", t))
	}
	files := func(title string, paths []string) {
		if len(paths) == 0 {
			return
		}
		limit := len(paths)
		if !full {
			limit = min(limit, 4)
		}
		lines = append(lines, "", render.Heading(title, t))
		for _, path := range paths[:limit] {
			lines = append(lines, path)
		}
		if limit < len(paths) {
			lines = append(lines, render.Dim(fmt.Sprintf("and %d more", len(paths)-limit), t))
		}
	}
	files("Files read", a.GetFilesRead())
	files("Files written", a.GetFilesWritten())
	var progress *agentProgress
	for _, p := range s.chat.spawn.agents {
		if p.GetId() == a.GetId() {
			progress = p
		}
	}
	section := func(title string, items []string) {
		if len(items) == 0 {
			return
		}
		lines = append(lines, "", render.Heading(title, t))
		if !full {
			items = items[max(0, len(items)-3):]
		}
		lines = append(lines, items...)
	}
	if progress != nil {
		section("Tool calls", progress.tools)
		section("Progress", progress.notes)
		if full {
			section("Reasoning", progress.thinking)
		}
	} else if a.GetTool() != "" {
		section("Tool calls", []string{toolLine(a.GetTool(), a.GetPreview())})
	}
	if tail := a.GetOutputTail(); len(tail) > 0 {
		var out []string
		for _, entry := range tail {
			line := cmp.Or(entry.GetTool(), "tool") + "  " + strs.Line(entry.GetPreview())
			if entry.GetError() {
				line = render.Bad(line, t)
			}
			out = append(out, line)
		}
		section("Output", out)
	}
	if summary := strings.TrimSpace(a.GetSummary()); summary != "" {
		lines = append(lines, "", render.Heading("Report", t))
		lines = append(lines, strings.Split(summary, "\n")...)
	}
	return lines
}

// Page of everything known of the subagent, following it as it changes: its lines are made again only once what the tree shows moved, the
// width or the look changed, and each second while the subagent runs, whose time they count
func (s *spawnScreen) page(n *spawnNode) tea.Cmd {
	kit := s.chat.kit
	id := n.agent.GetId()
	var lines []string
	var drawn, width int
	var second int64
	var look theme.ID
	running := false
	page := cards.NewPage(kit.Env, cards.PageSpec{
		Title: "Details",
		Key:   "tui:agents:" + id,
		Lines: func(w int) []string {
			t := kit.Env.Theme
			var now int64
			if running {
				now = time.Now().Unix()
			}
			if lines != nil && drawn == s.drawn && width == w && look == t.ID() && second == now {
				return lines
			}
			// The subagent as the tree has it now, otherwise as it was when the page opened
			node := n
			for _, each := range flatten(spawnTree(s.agents())) {
				if each.agent.GetId() == id {
					node = each
				}
			}
			var out []string
			for _, line := range s.detail(node, -1) {
				out = append(out, render.Wrap(line, max(w, 1)))
			}
			running = inFlight(node.agent.GetStatus()) && node.agent.GetDurationSeconds() <= 0
			if running {
				now = time.Now().Unix()
			}
			lines, drawn, width, look, second = strings.Split(strings.Join(out, "\n"), "\n"), s.drawn, w, t.ID(), now
			return lines
		},
	})
	return s.hub.Push(page)
}

// Page following the newest part of the subagent's live transcript, read again while it runs
func (s *spawnScreen) tail(a *agentv1.Subagent) tea.Cmd {
	kit := s.chat.kit
	text, session, on := "", s.chat.id, s.chat.on()
	// The transcript is being read for the first time, since when, which the page says beside a turning spinner
	reading, since := true, time.Now()
	var page *cards.Page
	read := func() {
		response, err := s.chat.desk.agents.Tail(kit.Env.Ctx, &agentv1.TailRequest{SessionId: session, SubagentId: a.GetId(), Profile: on})
		kit.Apply(func() tea.Cmd {
			reading = false
			switch {
			case err != nil:
				text = "The transcript could not be read. " + tui.Reason(err)
			case !response.GetAvailable():
				text = "This subagent has no transcript."
			default:
				text = response.GetText()
				if response.GetTruncated() {
					text = "Older lines are not shown.\n\n" + text
				}
			}
			return nil
		})
	}
	// The transcript as last wrapped, with the text, width and look it was wrapped for, so a frame wraps it again only once one changed
	var wrapped []string
	wrappedText, wrappedWidth := "", 0
	var wrappedLook theme.ID
	page = cards.NewPage(kit.Env, cards.PageSpec{
		Title:  "Transcript",
		Key:    "tui:agents:tail:" + a.GetId(),
		Follow: true,
		Lines: func(w int) []string {
			t := kit.Env.Theme
			if reading {
				return []string{render.Heading(cmp.Or(strs.Line(a.GetGoal()), "Subagent"), t), "", cards.Spinning("Reading the transcript...", since, t)}
			}
			if wrapped != nil && text == wrappedText && w == wrappedWidth && t.ID() == wrappedLook {
				return wrapped
			}
			var lines []string
			for _, line := range strings.Split(render.Wrap(cmp.Or(strs.Line(a.GetGoal()), "Subagent"), max(w, 1)), "\n") {
				lines = append(lines, render.Heading(line, t))
			}
			wrapped = append(append(lines, ""), strings.Split(render.Wrap(text, max(w, 1)), "\n")...)
			wrappedText, wrappedWidth, wrappedLook = text, w, t.ID()
			return wrapped
		},
		// The spinner turns while the transcript is read for the first time
		Frame: func() (int, bool) {
			if !reading {
				return -1, false
			}
			return cards.SpinFrame(since), true
		},
		Init: func(*cards.Page) tea.Cmd {
			id := a.GetId()
			go func() {
				for {
					read()
					select {
					case <-kit.Env.Ctx.Done():
						return
					case <-time.After(1500 * time.Millisecond):
					}
					// Read again while the page shows a subagent that still runs, and once more for the end of the transcript of one that
					// finished meanwhile. Nothing once the page closed
					shows := false
					if !s.onUI(func() bool {
						shows = !s.closed && s.hub.Holds(page)
						return shows && !s.replay() && s.active(id)
					}) {
						if kit.Env.Ctx.Err() == nil && shows {
							read()
						}
						return
					}
				}
			}()
			return nil
		},
	})
	return s.hub.Push(page)
}

// Keeps the finished tree on disk for /replay list, its path noted once saved
func (c *chat) saveTree(tree *agentv1.SpawnTree) tea.Cmd {
	if c.id == "" {
		return nil
	}
	tree.SessionId = c.id
	kit, on := c.kit, c.on()
	return tui.Async(func() func() tea.Cmd {
		response, err := c.desk.agents.SaveTree(kit.Env.Ctx, &agentv1.SaveTreeRequest{Tree: tree, Profile: on})
		return func() tea.Cmd {
			if err == nil {
				tree.Path = response.GetPath()
			}
			return nil
		}
	})
}

// /agents or /subagents: the subagents of the session, bare. With words they go to the server as /agents
func (c *chat) agents(argument string) (tea.Cmd, bool) {
	if words := strings.TrimSpace(argument); words != "" {
		return c.send("/agents " + words), true
	}
	return c.openTree(0, nil), true
}

// /replay: a finished tree of this window by its place, the trees kept on disk for the session, or one read from a file
func (c *chat) replayTree(argument string) (tea.Cmd, bool) {
	raw := strings.TrimSpace(argument)
	lower := strings.ToLower(raw)
	switch {
	case lower == "list" || lower == "ls":
		return c.savedTrees(false), true
	// The trees saved for every session of the profile, not only this one's
	case lower == "all" || lower == "list all" || lower == "ls all":
		return c.savedTrees(true), true
	case strings.HasPrefix(lower, "load"):
		// With no file named, the saved trees are where one is picked
		if path := strings.TrimSpace(raw[len("load"):]); path != "" {
			return c.loadTree(path), true
		}
		return c.savedTrees(false), true
	}
	// With no tree finished in this window, those saved for the session are the ones there are
	if len(c.spawn.trees) == 0 {
		return c.savedTrees(false), true
	}
	index := 1
	if raw != "" && lower != "last" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > len(c.spawn.trees) {
			return wm.Notify(fmt.Sprintf("Usage: /replay %s. Pick a reply from 1 to %d, where 1 is the last.", replayUsage, len(c.spawn.trees)), wm.Warn), true
		}
		index = n
	}
	return c.openTree(index, nil), true
}

// The spawn trees kept on disk for the session, or for every session of its profile, newest first, each opened on enter
func (c *chat) savedTrees(every bool) tea.Cmd {
	none := "No subagents are saved for this session yet. They are saved when their reply ends."
	if every {
		none = "No subagents are saved yet. They are saved when their reply ends."
	}
	if c.id == "" {
		return wm.Notify(none, wm.Info)
	}
	kit := c.kit
	t := kit.Env.Theme
	id, on := c.id, c.on()
	intro := "Saved for this session, newest first."
	if every {
		intro = "Saved for every session in this profile, newest first."
	}
	// The trees as read, with how many subagents each ran and its file as the detail names it. Whether they were read, or why not
	var trees []*agentv1.SpawnTree
	var counts, files []string
	loaded := false
	var failed error
	// Rows as last made, with the look they were made in, so a frame that reads them makes nothing
	var rows [][]string
	var look theme.ID
	var hub *cards.Hub
	var list *cards.List
	list = cards.NewList(kit.Env, cards.ListSpec{
		Title:   "Saved subagents",
		Glyph:   t.Glyphs.Agent,
		Key:     "tui:agents:saved",
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Intro:   func() []string { return []string{intro} },
		Columns: []render.Column{{}, {Right: true}, {Flex: 1}},
		Rows: func() [][]string {
			t := kit.Env.Theme
			if rows != nil && look == t.ID() {
				return rows
			}
			rows, look = make([][]string, len(trees)), t.ID()
			for i, tree := range trees {
				rows[i] = []string{tree.GetFinished().AsTime().Local().Format("Jan 2 15:04"), render.Dim(counts[i], t), render.Dim(tree.GetLabel(), t)}
			}
			return rows
		},
		Words: func(i int) string { return trees[i].GetPath() },
		// What the row in hand does not say: its whole label where the row cuts it, and its file
		Detail: func(i int) []string {
			var lines []string
			if list.Cut(i, 2) {
				lines = append(lines, trees[i].GetLabel())
			}
			return append(lines, render.Dim(files[i], kit.Env.Theme))
		},
		Empty: func() string {
			if failed != nil {
				return "The saved subagents could not be read. " + tui.Reason(failed)
			}
			return tui.Waiting(loaded, nil, none)
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				return tea.Batch(kit.WM.DismissCard(hub), c.loadTree(trees[i].GetPath()))
			},
		},
	})
	list.ToggleDetail()
	hub = kit.Hub("tui:agents:saved", list)
	// The list shows at once, saying the trees are being read beside a spinner until they come
	return tea.Batch(kit.WM.ShowOverlay(hub), tui.Async(func() func() tea.Cmd {
		response, err := c.desk.agents.Trees(kit.Env.Ctx, &agentv1.TreesRequest{SessionId: id, Every: every, Limit: 30, Profile: on})
		read := response.GetTrees()
		said, named := make([]string, len(read)), make([]string, len(read))
		for i, tree := range read {
			if i < len(response.GetCounts()) {
				said[i] = strs.Count(int(response.GetCounts()[i]), "subagent")
			}
			named[i] = "File: " + fsx.Tilde(tree.GetPath())
		}
		return func() tea.Cmd {
			loaded, failed = true, err
			if err == nil {
				trees, counts, files, rows = read, said, named, nil
			}
			list.Refresh()
			return nil
		}
	}))
}

// Opens the spawn tree kept in a file, saying it is being read beside a spinner until it is
func (c *chat) loadTree(path string) tea.Cmd {
	kit, on := c.kit, c.on()
	s := &spawnScreen{chat: c, loaded: &agentv1.SpawnTree{}, reading: true}
	return tea.Batch(c.showTree(s), tui.Async(func() func() tea.Cmd {
		response, err := c.desk.agents.LoadTree(kit.Env.Ctx, &agentv1.LoadTreeRequest{Path: path, Profile: on})
		return func() tea.Cmd {
			s.reading = false
			switch {
			case err != nil:
				s.failed = "The file could not be read. " + tui.Reason(err)
			case len(response.GetTree().GetSubagents()) == 0:
				s.failed = "That file has no readable subagents."
			default:
				s.loaded = response.GetTree()
			}
			s.refresh()
			return nil
		}
	}))
}

// /replay-diff: two finished trees of this window side by side, picked by their places
func (c *chat) replayDiff(argument string) (tea.Cmd, bool) {
	words := strings.Fields(argument)
	usage := "Usage: /replay-diff " + replayDiffUsage + ". Each is a reply's place, and 1 is the last reply."
	if len(words) != 2 {
		return wm.Notify(usage, wm.Warn), true
	}
	pick := func(word string) *agentv1.SpawnTree {
		if n, err := strconv.Atoi(word); err == nil && n >= 1 && n <= len(c.spawn.trees) {
			return c.spawn.trees[n-1]
		}
		return nil
	}
	baseline, candidate := pick(words[0]), pick(words[1])
	switch {
	case len(c.spawn.trees) < 2:
		return wm.Notify("This session has "+strs.Count(len(c.spawn.trees), "reply")+" with subagents. Comparing needs two.", wm.Warn), true
	case baseline == nil || candidate == nil:
		return wm.Notify(fmt.Sprintf("Pick two replies from 1 to %d, where 1 is the last. %s", len(c.spawn.trees), usage), wm.Warn), true
	}
	t := c.kit.Env.Theme
	a, b := spawnTree(baseline.GetSubagents()), spawnTree(candidate.GetSubagents())
	ta, tb := spawnTotals(a), spawnTotals(b)
	took := func(tree *agentv1.SpawnTree) float64 {
		if tree.GetStarted() == nil || tree.GetFinished() == nil {
			return 0
		}
		return float64(tree.GetFinished().AsTime().Sub(tree.GetStarted().AsTime()))
	}
	metric := func(name string, x, y float64, format func(float64) string) []string {
		delta := y - x
		sign := "+"
		if delta < 0 {
			sign = "-"
		}
		change := sign + format(max(delta, -delta))
		switch {
		case delta > 0:
			change = render.Warm(change, t)
		case delta < 0:
			change = render.Good(change, t)
		}
		return []string{name, format(x), format(y), change}
	}
	number := func(f float64) string { return strconv.Itoa(int(f)) }
	tokens := func(f float64) string { return render.Tokens(int(f)) }
	length := func(f float64) string { return render.Elapsed(time.Duration(f)) }
	// Each tree under its heading, every level of it setting its subagents' marks where the text of the level above starts
	pane := func(title string, tree *agentv1.SpawnTree, nodes []*spawnNode) []string {
		lines := []string{"", render.Heading(title+": "+tree.GetLabel(), t), render.Dim(spawnSummary(spawnTotals(nodes)), t)}
		for _, n := range flatten(nodes) {
			lines = append(lines, strings.Repeat(" ", space.Lead*int(n.agent.GetDepth()))+statusGlyph(n.agent.GetStatus(), t)+" "+
				cmp.Or(strs.Line(n.agent.GetGoal()), "Subagent"))
		}
		return lines
	}
	first, second := "Reply "+words[0], "Reply "+words[1]
	columns := []render.Column{{Title: "Measure"}, {Title: first, Right: true}, {Title: second, Right: true}, {Title: "Change", Right: true}}
	cells := [][]string{
		metric("Subagents", float64(ta.descendants), float64(tb.descendants), number),
		metric("Depth", float64(ta.depth), float64(tb.depth), number),
		metric("Tool calls", float64(ta.tools), float64(tb.tools), number),
		metric("Time", took(baseline), took(candidate), length),
		metric("Tokens", float64(ta.input+ta.output), float64(tb.input+tb.output), tokens)}
	trees := append(pane(first, baseline, a), pane(second, candidate, b)...)
	// The comparison table is laid out again at each new page width. The trees under it stay unchanged
	var lines []string
	width := 0
	page := cards.NewPage(c.kit.Env, cards.PageSpec{
		Title: "Subagents compared",
		Key:   "tui:agents:diff",
		Lines: func(w int) []string {
			if lines == nil || w != width {
				lines, width = append(strings.Split(render.Table(columns, cells, w, t), "\n"), trees...), w
			}
			return lines
		},
	})
	return c.kit.WM.ShowOverlay(c.kit.Hub("tui:agents:diff", page)), true
}
