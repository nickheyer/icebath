package app

import (
	"cmp"
	"fmt"
	"math"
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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// spawnContext is the keymap context for the spawn tree overlay.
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
	// Cycle options for spawn tree sorting and filtering.
	spawnSorts   = []string{"start order", "status", "duration, slowest first", "tool calls, most first"}
	spawnFilters = []string{"all subagents", "running subagents", "failed subagents", "leaf subagents"}
)

// spawnScreen renders the overlay for the live or historical subagent spawn tree.
type spawnScreen struct {
	chat *chat
	hub  *cards.Hub
	list *cards.List
	// Tree selection: 0 is live and k is the k-th most recent finished tree. loaded replaces both.
	index  int
	loaded *agentv1.SpawnTree
	sort   int
	filter int
	// Latest session delegation state and limits from the server.
	status *agentv1.SubagentsResponse
	nodes  []*spawnNode
	closed bool
	// Monotonic counter and cached inputs to avoid rebuilding rows unnecessarily.
	drawn int
	made  spawnMade
	rows  [][]string
	// ticking tracks whether any visible subagent has an active timer requiring 1s updates.
	ticking  bool
	counting atomic.Bool
	// Cached detail lines per visible row.
	details []spawnDetail
	// Cached aggregate totals displayed in the footer status line.
	summary string
	// reading indicates a tree file load is in progress.
	reading bool
}

// spawnMade captures the inputs that produced the current spawnScreen rows cache.
type spawnMade struct {
	ok           bool
	drawn        int
	sort, filter int
	index        int
	loaded       *agentv1.SpawnTree
	look         theme.ID
	tick         int64
}

// spawnDetail caches rendered detail pane lines and column-visibility flags for a row.
type spawnDetail struct {
	ok, model, took bool
	lines           []string
}

// refresh marks the spawn tree dirty and schedules a UI redraw without blocking callers.
func (s *spawnScreen) refresh() {
	if s != nil && s.list != nil && !s.closed {
		s.drawn++
		cards.Stir()
	}
}

// snapshot returns the loaded or historical SpawnTree snapshot (nil when viewing the live tree).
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

// agents returns the subagents for the current view (snapshot or live session list from subagents.go).
func (s *spawnScreen) agents() []*agentv1.Subagent {
	if snap := s.snapshot(); snap != nil {
		return snap.GetSubagents()
	}
	return s.chat.subagents()
}

// prepare filters and sorts flattened spawn nodes according to the active view options.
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

// active reports whether the subagent with id is currently running in this session.
func (s *spawnScreen) active(id string) bool {
	return slices.ContainsFunc(s.chat.subagents(), func(a *agentv1.Subagent) bool { return a.GetId() == id && inFlight(a.GetStatus()) })
}

// rankOf returns a subagent's sort priority by status, placing active and failed subagents first and unknown statuses last.
func rankOf(status string) int {
	switch status {
	case "running":
		return 0
	case "queued":
		return 1
	case "failed", "error", subagentWaiting:
		return 2
	case "timeout", "interrupted":
		return 3
	case "completed":
		return 4
	}
	return 5
}

// spawnColumns defines the table columns for the spawn tree list.
var spawnColumns = []render.Column{{Title: "Subagent", Flex: 3}, {Title: "Status"}, {Title: "Model", Flex: 1, Rank: -3}, {Title: "Tools", Right: true, Rank: -1},
	{Title: "Time", Right: true}, {Title: "Tokens", Right: true, Rank: -2}}

// openTree opens the spawn tree overlay for the live turn (index 0), a saved snapshot index, or a file-loaded tree.
func (c *chat) openTree(index int, loaded *agentv1.SpawnTree) tea.Cmd {
	return c.showTree(&spawnScreen{chat: c, index: index, loaded: loaded})
}

// build recomputes the tree summary, filtered/sorted node rows, and clears cached details.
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
			took = render.Clock(ran)
			s.ticking = s.ticking || a.GetDurationSeconds() <= 0
		}
		goal := strings.Repeat(" ", space.Lead*int(a.GetDepth())) + markCell(statusGlyph(a.GetStatus(), t)) + cmp.Or(safeLine(a.GetGoal()), "Subagent")
		rows[i] = []string{goal, statusWord(a.GetStatus()), safeLine(a.GetModel()), strconv.Itoa(int(a.GetToolCount())),
			took, render.Tokens(int(a.GetInputTokens() + a.GetOutputTokens()))}
	}
	s.rows, s.details = rows, make([]spawnDetail, len(rows))
	s.counting.Store(s.ticking)
}

// showTree initializes and opens the spawn tree overlay on the chat window.
func (c *chat) showTree(s *spawnScreen) tea.Cmd {
	kit := c.kit
	t := kit.Env.Theme
	s.list = cards.NewList(kit.Env, cards.ListSpec{
		Title: "Subagents",
		Glyph: t.Glyphs.Agent,
		Key:   "tui:agents",
		// Share action bindings on HubContext so all shortcuts work even when footer shows top hints.
		Context: cards.HubContext,
		Shared:  []string{spawnContext},
		Primary: "agent.spawntree.tail",
		Columns: spawnColumns,
		// Reuse cached rows unless inputs, theme, or elapsed tick changed.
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
			model, took := !s.list.Shows(2), !s.list.Shows(4)
			if d := s.details[i]; d.ok && d.model == model && d.took == took {
				return d.lines
			}
			lines := s.detail(s.nodes[i], i)
			s.details[i] = spawnDetail{ok: true, model: model, took: took, lines: lines}
			return lines
		},
		Empty: func() string {
			if s.reading {
				return cards.Loading
			}
			return "No subagents yet."
		},
		Status: s.trailer,
		Free: map[string]bool{"agent.spawntree.pause": true, "agent.spawntree.sort": true, "agent.spawntree.filter": true, "agent.spawntree.older": true,
			"agent.spawntree.newer": true, "agent.spawntree.more": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			more := wm.Hint{Action: "agent.spawntree.more"}
			// Replay snapshots and read-only sessions only allow read/open actions.
			fixed := s.replay() || c.readOnly()
			switch {
			case i < 0 && fixed:
				return []wm.Hint{{Action: "agent.spawntree.older"}, {Action: "agent.spawntree.newer"}, more}
			case i < 0:
				var hints []wm.Hint
				if s.status.GetPaused() {
					hints = append(hints, s.pauseHint())
				}
				if len(c.spawn.trees) > 0 {
					hints = append(hints, wm.Hint{Action: "agent.spawntree.older"})
				}
				return append(hints, more)
			case !fixed && s.nodes[i].agent.GetStatus() == subagentWaiting:
				return []wm.Hint{{Action: "agent.spawntree.kill"}, {Action: "agent.spawntree.tail", Label: "read"}, {Action: "agent.spawntree.detail"},
					{Action: "agent.spawntree.filter"}, more}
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
	// Watch live registry changes while the overlay is open.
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

// limits fetches session delegation limits, pause state, and failure counts once on open.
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
			s.status = response
			c.limits = response
			s.refresh()
			return nil
		}
	})
}

// tick triggers 1-second redraws while any subagent elapsed timer is active.
func (s *spawnScreen) tick() tea.Cmd {
	return tui.After(s.chat.kit.Env.Ctx, time.Second, func() tea.Cmd {
		if s.closed {
			return nil
		}
		var cmd tea.Cmd
		if s.counting.Load() {
			// Advance the clock display on the next render pass.
			cards.Stir()
			cmd = s.chat.kit.WM.Touch(s.hub)
		}
		return tea.Batch(cmd, s.tick())
	})
}

// pauseHint returns the hint for pausing or resuming new subagent launches.
func (s *spawnScreen) pauseHint() wm.Hint {
	if s.status.GetPaused() {
		return wm.Hint{Action: "agent.spawntree.pause", Label: "resume"}
	}
	return wm.Hint{Action: "agent.spawntree.pause"}
}

// resort cycles the sort order and displays the new sort mode.
func (s *spawnScreen) resort() tea.Cmd {
	s.sort = (s.sort + 1) % len(spawnSorts)
	s.refresh()
	return s.hub.Say("Sorted by "+spawnSorts[s.sort]+".", cards.NoteInfo)
}

// refilter cycles the active filter and displays the new filter mode.
func (s *spawnScreen) refilter() tea.Cmd {
	s.filter = (s.filter + 1) % len(spawnFilters)
	s.refresh()
	return s.hub.Say("Showing "+spawnFilters[s.filter]+".", cards.NoteInfo)
}

// more opens a secondary overlay listing all subagent actions with their shortcuts.
func (s *spawnScreen) more(n *spawnNode) tea.Cmd {
	var deeds []deed
	title := "Subagents"
	// Replay snapshots and read-only sessions only allow read/open actions.
	fixed := s.replay() || s.chat.readOnly()
	if n != nil {
		a := n.agent
		title = cmp.Or(safeLine(a.GetGoal()), "Subagent")
		const own = "This subagent"
		follow := deed{"Follow live output", own, "agent.spawntree.tail", "follow", func() tea.Cmd { return s.tail(a) }}
		if s.replay() || !inFlight(a.GetStatus()) {
			follow.title, follow.verb = "View transcript", "read"
		}
		deeds = append(deeds, follow, deed{"Open session", own, "agent.spawntree.open", "open", func() tea.Cmd { return s.open(a) }},
			deed{"Inspect details", own, "agent.spawntree.detail", "show", func() tea.Cmd { return s.page(n) }})
		if !fixed && inFlight(a.GetStatus()) {
			deeds = append(deeds,
				deed{"Send guidance", own, "agent.spawntree.steer", "steer", func() tea.Cmd { return s.steer(a) }},
				deed{"Stop subagent", own, "agent.spawntree.kill", "stop", func() tea.Cmd { return s.kill([]*agentv1.Subagent{a}) }})
		}
		if !fixed && a.GetStatus() == subagentWaiting {
			deeds = append(deeds, deed{"Stop waiting to resume", own, "agent.spawntree.kill", "stop", func() tea.Cmd {
				return s.kill([]*agentv1.Subagent{a})
			}})
		}
		if !fixed && len(n.children) > 0 {
			deeds = append(deeds, deed{"Stop subagent and children", own, "agent.spawntree.subtree", "stop all", func() tea.Cmd { return s.kill(subtree(n)) }})
		}
	}
	const all = "All subagents"
	if !fixed {
		pause := deed{"Pause new subagents", all, "agent.spawntree.pause", "pause", s.pause}
		if s.status.GetPaused() {
			pause.title, pause.verb = "Resume new subagents", "resume"
		}
		deeds = append(deeds, pause)
	}
	next := func(list []string, at int) string { return list[(at+1)%len(list)] }
	deeds = append(deeds,
		deed{"Sort by " + next(spawnSorts, s.sort), all, "agent.spawntree.sort", "sort", s.resort},
		deed{"Show " + next(spawnFilters, s.filter), all, "agent.spawntree.filter", "show", s.refilter})
	if s.loaded == nil && s.index < len(s.chat.spawn.trees) {
		deeds = append(deeds, deed{"Previous turn subagents", all, "agent.spawntree.older", "show", func() tea.Cmd { return s.step(1) }})
	}
	if s.loaded == nil && s.index > 0 {
		deeds = append(deeds, deed{"Next turn subagents", all, "agent.spawntree.newer", "show", func() tea.Cmd { return s.step(-1) }})
	}
	return showDeeds(s.chat.kit, s.hub, title, deeds)
}

// onUI runs ask synchronously on the UI loop, returning false if the app exits first.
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

// live runs action only on active, writable sessions.
func (s *spawnScreen) live(action func() tea.Cmd) tea.Cmd {
	switch {
	case s.replay():
		return s.hub.Fail("Completed subagents cannot be modified.")
	case s.chat.readOnly():
		return s.hub.Fail(s.chat.runBy())
	}
	return action()
}

// open opens the subagent's own session beside the parent session window.
func (s *spawnScreen) open(a *agentv1.Subagent) tea.Cmd {
	if a.GetSessionId() == "" {
		return s.hub.Fail("This subagent has no separate session.")
	}
	return tea.Batch(s.hub.Leave(), s.chat.desk.openSessionBeside(s.chat.on(), a.GetSessionId()))
}

// subtree collects all running subagents under node in bottom-up (children-first) order.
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

// kill prompts to confirm stopping subagents (canceling auto-resume and removing worktrees if waiting) and refreshes limits afterward.
func (s *spawnScreen) kill(agents []*agentv1.Subagent) tea.Cmd {
	if len(agents) == 0 {
		return s.hub.Fail("No running subagents to stop.")
	}
	name := "“" + cmp.Or(safeLine(agents[0].GetGoal()), agents[0].GetId()) + "”"
	stop := func() tea.Cmd {
		if len(agents) > 1 {
			s.hub.Busy("Stopping " + strs.Count(len(agents), "subagent") + "...")
		} else {
			s.hub.Busy("Stopping " + name + "...")
		}
		kit, id, on := s.chat.kit, s.chat.id, s.chat.on()
		return tui.Async(func() func() tea.Cmd {
			// Track outcomes across all targeted subagents.
			var failed error
			stopped, dismissed, recorded, finished := 0, 0, 0, 0
			for _, a := range agents {
				response, err := s.chat.desk.agents.Interrupt(kit.Env.Ctx, &agentv1.InterruptRequest{SessionId: id, SubagentId: a.GetId(), Profile: on})
				switch {
				case err != nil:
					failed = err
				case response.GetOutcome() == "dismissed":
					dismissed++
				case response.GetOutcome() == "stop_recorded":
					recorded++
				case response.GetFound():
					stopped++
				default:
					finished++
				}
			}
			return func() tea.Cmd {
				many := len(agents) > 1
				done := stopped + dismissed + recorded
				var told tea.Cmd
				switch {
				case failed != nil && !many:
					told = s.hub.Fail("Could not stop subagent. " + lang.Reason(failed))
				case failed != nil:
					told = s.hub.Fail(fmt.Sprintf("Stopped %d of %s. Could not stop the rest. %s", done, strs.Count(len(agents), "subagent"),
						lang.Reason(failed)))
				case !many && dismissed > 0:
					told = s.hub.Done(name + " will not auto-resume, and its worktree was removed.")
				case !many && recorded > 0:
					told = s.hub.Done("Resume for " + name + " is starting. If rejected, it stops without auto-resuming. " +
						"If it starts, stop it again.")
				case !many && finished > 0:
					told = s.hub.Fail(name + " had already finished.")
				case many && done == 0:
					told = s.hub.Fail("All " + strs.Count(len(agents), "subagent") + " had already finished.")
				case many && finished > 0:
					told = s.hub.Done(fmt.Sprintf("Stopped %d of %s. The others had already finished.", done, strs.Count(len(agents), "subagent")))
				case many:
					told = s.hub.Done("Stopped " + strs.Count(len(agents), "subagent") + ".")
				default:
					told = s.hub.Done("Stopped " + name + ".")
				}
				return tea.Batch(told, s.limits())
			}
		})
	}
	q := cards.Question{Text: "Stop " + strs.Count(len(agents), "subagent") + "? Their partial work still returns to the agent.", Verb: "Stop"}
	switch {
	case len(agents) == 1 && agents[0].GetStatus() == subagentWaiting:
		q.Text = "Stop " + name + " from auto-resuming? Its worktree will be removed."
	case len(agents) == 1:
		q.Text = "Stop " + name + "? Its partial work still returns to the agent."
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
				return s.hub.Fail(lang.Reason(err))
			}
			if s.status == nil {
				s.status = &agentv1.SubagentsResponse{}
			}
			s.status.Paused = response.GetPaused()
			s.chat.limits = s.status
			s.refresh()
			if response.GetPaused() {
				return s.hub.Done("New subagents paused. Running subagents continue.")
			}
			return s.hub.Done("New subagents resumed.")
		}
	})
}

// steer prompts for guidance text and queues it for the subagent's next step.
func (s *spawnScreen) steer(a *agentv1.Subagent) tea.Cmd {
	kit := s.chat.kit
	var form *cards.Form
	form = cards.NewForm(kit.Env, cards.FormSpec{
		Title:  "Steer",
		Intro:  []string{"Send a note to “" + cmp.Or(safeLine(a.GetGoal()), a.GetId()) + "” for its next step."},
		Submit: "Send",
		Fields: []cards.Field{{ID: "text", Label: "Note", Required: true, Help: "What the subagent should know."}},
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			text, id, on := strings.TrimSpace(values["text"]), s.chat.id, s.chat.on()
			return tea.Batch(s.hub.Close(form), tui.Async(func() func() tea.Cmd {
				response, err := s.chat.desk.agents.Steer(kit.Env.Ctx, &agentv1.SteerRequest{SessionId: id, SubagentId: a.GetId(), Text: text, Profile: on})
				return func() tea.Cmd {
					switch {
					case err != nil:
						return s.hub.Fail(lang.Reason(err))
					case !response.GetQueued():
						return s.hub.Fail(cmp.Or(response.GetReason(), "Subagent did not accept message."))
					}
					return s.hub.Done("Guidance queued for next step.")
				}
			}))
		},
	})
	return s.hub.Push(form)
}

// step moves between stored spawn trees from recent turns (delta > 0 is older).
func (s *spawnScreen) step(delta int) tea.Cmd {
	if s.loaded != nil {
		return s.hub.Fail("Subagents loaded from file have no adjacent turns.")
	}
	next := s.index + delta
	switch {
	case next < 0:
		return s.hub.Say("Already at latest turn.", cards.NoteInfo)
	case next > len(s.chat.spawn.trees):
		return s.hub.Say("No older turns recorded.", cards.NoteInfo)
	}
	s.index = next
	s.refresh()
	if next == 0 {
		return s.hub.Say("Showing active turn.", cards.NoteInfo)
	}
	return s.hub.Say(fmt.Sprintf("Showing turn %d of %d.", next, len(s.chat.spawn.trees)), cards.NoteInfo)
}

// head returns the turn, limits, and pause state portion of the footer trailer.
func (s *spawnScreen) head() string {
	snap := s.snapshot()
	if snap == nil {
		head := "Active turn"
		if !s.chat.log.busy && !slices.ContainsFunc(s.chat.subagents(), func(a *agentv1.Subagent) bool { return a.GetStatus() != subagentWaiting }) {
			head = "Idle"
		}
		if n := s.status.GetMaxConcurrentChildren(); n > 0 {
			head += fmt.Sprintf(", max %d concurrent", n)
		}
		if n := s.status.GetMaxSpawnDepth(); n > 0 {
			head += ", depth " + strs.Number(float64(n))
		}
		if s.status.GetPaused() {
			head += ", new subagents paused"
		}
		return head
	}
	head := "Latest turn"
	if s.index > 0 {
		head = fmt.Sprintf("Turn %d of %d", s.index, len(s.chat.spawn.trees))
	}
	if label := safeLine(snap.GetLabel()); label != "" {
		head += ": " + label
	}
	return head
}

// trailer returns the combined footer status text for the spawn tree screen.
func (s *spawnScreen) trailer() string {
	parts := []string{s.head()}
	if s.summary != "" {
		parts = append(parts, s.summary)
	}
	if s.filter > 0 {
		parts = append(parts, "Showing "+spawnFilters[s.filter])
	}
	if s.sort > 0 {
		parts = append(parts, "Sorted by "+spawnSorts[s.sort])
	}
	return strings.Join(parts, " · ")
}

// detail builds detail lines for a subagent node (full view when row < 0, compact pane view otherwise).
func (s *spawnScreen) detail(n *spawnNode, row int) []string {
	t := s.chat.kit.Env.Theme
	a := n.agent
	full := row < 0
	var lines, meta []string
	if full {
		lines = append(lines, render.Heading(cmp.Or(safeLine(a.GetGoal()), "Subagent"), t))
	}
	if word := statusWord(a.GetStatus()); full && word != "" {
		meta = append(meta, word)
	}
	if model := safeLine(a.GetModel()); model != "" && (full || !s.list.Shows(2)) {
		meta = append(meta, "Model: "+model)
	}
	if depth := a.GetDepth(); depth > 0 {
		meta = append(meta, fmt.Sprintf("%d levels down", depth))
	}
	if ran, ok := elapsed(a, time.Now()); ok && (full || !s.list.Shows(4)) {
		meta = append(meta, "Ran for "+render.Clock(ran))
	}
	if calls := a.GetApiCalls(); calls > 0 {
		meta = append(meta, strs.Count(int(calls), "step"))
	}
	if len(meta) > 0 {
		lines = append(lines, render.Dim(strings.Join(meta, " · "), t))
	}
	if w := s.chat.waitsToResume(a.GetId()); w != nil && !s.replay() {
		lines = append(lines, render.Warm(strs.Full(cmp.Or(safeLine(w.GetNote()), waitingLine(w, time.Now()))), t))
	}
	tokens := fmt.Sprintf("Tokens: %s read, %s written", render.Tokens(int(a.GetInputTokens())), render.Tokens(int(a.GetOutputTokens())))
	if a.GetReasoningTokens() > 0 {
		tokens += ", " + render.Tokens(int(a.GetReasoningTokens())) + " reasoning"
	}
	if a.GetCost() > 0 {
		tokens += " · Cost " + strs.Money(a.GetCost())
	}
	tools := "Tools: " + strs.Count(int(a.GetToolCount()), "call")
	if n.agg.tools != int(a.GetToolCount()) {
		tools += fmt.Sprintf(", %d including child subagents", n.agg.tools)
	}
	lines = append(lines, render.Dim(tokens+" · "+tools, t))
	if n.agg.descendants > 0 {
		under := "Children: " + strs.Count(n.agg.descendants, "subagent") + ", " + strs.Count(n.agg.depth, "level") + " deep"
		if n.agg.active > 0 {
			under += fmt.Sprintf(", %d working", n.agg.active)
		}
		lines = append(lines, render.Dim(under+", "+render.Tokens(int(n.agg.input+n.agg.output))+" tokens", t))
	}
	// Sanitize subagent paths, steps, output, and reports before rendering.
	files := func(title string, paths []string) {
		if len(paths) == 0 {
			return
		}
		lines = append(append(lines, make([]string, space.Gap)...), render.Heading(title, t))
		for _, path := range paths {
			lines = append(lines, safeLine(path))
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
		lines = append(append(lines, make([]string, space.Gap)...), render.Heading(title, t))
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
			line := cmp.Or(safeLine(entry.GetTool()), "tool") + apart + safeLine(entry.GetPreview())
			if entry.GetError() {
				line = render.Bad(line, t)
			}
			out = append(out, line)
		}
		section("Output", out)
	}
	if summary := strings.TrimSpace(safe(a.GetSummary())); summary != "" {
		lines = append(append(lines, make([]string, space.Gap)...), render.Heading("Report", t))
		lines = append(lines, strings.Split(summary, "\n")...)
	}
	return lines
}

// page pushes a scrollable full-detail page for subagent n that refreshes live while it runs.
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
			// Look up the latest node snapshot if present, falling back to the node from open time.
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

// tail opens a page that follows the subagent's full live transcript, refreshed while running.
func (s *spawnScreen) tail(a *agentv1.Subagent) tea.Cmd {
	kit := s.chat.kit
	text, session, on := "", s.chat.id, s.chat.on()
	// Track initial transcript fetch state for the loading spinner.
	reading, since := true, time.Now()
	var page *cards.Page
	read := func() {
		response, err := s.chat.desk.agents.Tail(kit.Env.Ctx, &agentv1.TailRequest{SessionId: session, SubagentId: a.GetId(), Profile: on})
		kit.Apply(func() tea.Cmd {
			reading = false
			switch {
			case err != nil:
				text = "Could not read transcript. " + safeLine(lang.Reason(err))
			case !response.GetAvailable():
				text = "This subagent has no transcript."
			default:
				// Sanitize transcript text produced by the subagent and its tools.
				text = safe(response.GetText())
			}
			return nil
		})
	}
	// Cache wrapped completed lines up to offset done, wrapping only newly appended transcript text.
	var head, body []string
	done, wrappedWidth := 0, 0
	var wrappedLook theme.ID
	shownText := ""
	var shown []string
	page = cards.NewPage(kit.Env, cards.PageSpec{
		Title:  "Transcript",
		Key:    "tui:agents:tail:" + a.GetId(),
		Follow: true,
		Lines: func(w int) []string {
			t := kit.Env.Theme
			if reading {
				return append(append([]string{render.Heading(cmp.Or(safeLine(a.GetGoal()), "Subagent"), t)}, make([]string, space.Gap)...),
					cards.Spinning("Reading the transcript...", since, t))
			}
			if shown != nil && text == shownText && w == wrappedWidth && t.ID() == wrappedLook {
				return shown
			}
			if w != wrappedWidth || t.ID() != wrappedLook || done > len(text) || !strings.HasPrefix(text, shownText[:done]) {
				head, body, done = nil, nil, 0
				for _, line := range strings.Split(render.Wrap(cmp.Or(safeLine(a.GetGoal()), "Subagent"), max(w, 1)), "\n") {
					head = append(head, render.Heading(line, t))
				}
				head = append(head, make([]string, space.Gap)...)
			}
			if end := strings.LastIndexByte(text, '\n') + 1; end > done {
				body = append(body, strings.Split(render.Wrap(strings.TrimSuffix(text[done:end], "\n"), max(w, 1)), "\n")...)
				done = end
			}
			shown = append(slices.Clip(head), body...)
			if rest := text[done:]; rest != "" {
				shown = append(shown, strings.Split(render.Wrap(rest, max(w, 1)), "\n")...)
			}
			shownText, wrappedWidth, wrappedLook = text, w, t.ID()
			return shown
		},
		// Advance the spinner frame during the initial transcript read.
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
					// Poll while the page stays open for a running subagent, then do one final fetch when it finishes.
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

// saveTree persists a finished spawn tree to disk for /replay list and records its file path.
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

// agents handles /agents and /subagents, opening the live tree overlay or forwarding arguments to the server.
func (c *chat) agents(argument string) (tea.Cmd, bool) {
	if words := strings.TrimSpace(argument); words != "" {
		return c.send("/agents " + words), true
	}
	return c.openTree(0, nil), true
}

// replayTree handles /replay to view finished spawn trees from memory, saved files, or a file path.
func (c *chat) replayTree(argument string) (tea.Cmd, bool) {
	raw := strings.TrimSpace(argument)
	lower := strings.ToLower(raw)
	switch {
	case lower == "list" || lower == "ls":
		return c.savedTrees(false), true
	// Include saved trees across all sessions in the profile.
	case lower == "all" || lower == "list all" || lower == "ls all":
		return c.savedTrees(true), true
	case strings.HasPrefix(lower, "load"):
		// Without a path argument, open the saved-trees picker.
		if path := strings.TrimSpace(raw[len("load"):]); path != "" {
			return c.loadTree(path), true
		}
		return c.savedTrees(false), true
	}
	// Fall back to saved trees when this window has no finished trees in memory.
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

// savedTrees opens a picker for persisted spawn trees in the current session or across the profile.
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
	var trees []*agentv1.SpawnTree
	var counts, files []string
	loaded := false
	var failed error
	// Cached rows keyed by theme ID to avoid rebuilding on every frame.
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
		Columns: []render.Column{{}, {Right: true}, {Flex: 1}},
		Rows: func() [][]string {
			t := kit.Env.Theme
			if rows != nil && look == t.ID() {
				return rows
			}
			rows, look = make([][]string, len(trees)), t.ID()
			for i, tree := range trees {
				rows[i] = []string{tree.GetFinished().AsTime().Local().Format("Jan 2 15:04"), render.Dim(counts[i], t), render.Dim(safeLine(tree.GetLabel()), t)}
			}
			return rows
		},
		Words: func(i int) string { return trees[i].GetPath() },
		// Show the saved file path in the detail pane.
		Detail: func(i int) []string { return []string{render.Dim(files[i], kit.Env.Theme)} },
		Empty:  func() string { return tui.Waiting(loaded, failed, none) },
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
	// Show the picker overlay immediately with a spinner while loading trees from disk.
	return tea.Batch(kit.WM.ShowOverlay(hub), tui.Async(func() func() tea.Cmd {
		// Fetch all saved trees so older turns remain accessible.
		response, err := c.desk.agents.Trees(kit.Env.Ctx, &agentv1.TreesRequest{SessionId: id, Every: every, Limit: math.MaxInt32, Profile: on})
		read := response.GetTrees()
		said, named := make([]string, len(read)), make([]string, len(read))
		for i, tree := range read {
			if i < len(response.GetCounts()) {
				said[i] = strs.Count(int(response.GetCounts()[i]), "subagent")
			}
			named[i] = "File: " + safeLine(fsx.Tilde(tree.GetPath()))
		}
		return func() tea.Cmd {
			loaded, failed = true, err
			if err != nil {
				list.Refresh()
				return hub.Fail(lang.Reason(err))
			}
			trees, counts, files, rows = read, said, named, nil
			list.Refresh()
			return nil
		}
	}))
}

// loadTree opens a spawn tree file from disk, showing a spinner until loaded and notifying on read or empty errors.
func (c *chat) loadTree(path string) tea.Cmd {
	kit, on := c.kit, c.on()
	s := &spawnScreen{chat: c, loaded: &agentv1.SpawnTree{}, reading: true}
	return tea.Batch(c.showTree(s), tui.Async(func() func() tea.Cmd {
		response, err := c.desk.agents.LoadTree(kit.Env.Ctx, &agentv1.LoadTreeRequest{Path: path, Profile: on})
		return func() tea.Cmd {
			s.reading = false
			var told tea.Cmd
			switch {
			case err != nil:
				told = s.hub.Fail(lang.Reason(err))
			case len(response.GetTree().GetSubagents()) == 0:
				told = s.hub.Fail("That file has no readable subagents.")
			default:
				s.loaded = response.GetTree()
			}
			s.refresh()
			return told
		}
	}))
}

// replayDiff handles /replay-diff, displaying two finished spawn trees from this window side by side.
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
		return wm.Notify("This session has "+strs.Count(len(c.spawn.trees), "reply")+" with subagents. Comparing requires two.", wm.Warn), true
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
	length := func(f float64) string { return strs.Elapsed(time.Duration(f)) }
	// Render each tree below its header block, aligned to its nesting depth.
	pane := func(title string, tree *agentv1.SpawnTree, nodes []*spawnNode) []string {
		lines := append(make([]string, space.Gap), render.Heading(title+": "+safeLine(tree.GetLabel()), t), render.Dim(spawnSummary(spawnTotals(nodes)), t))
		lines = append(lines, make([]string, space.Gap)...)
		for _, n := range flatten(nodes) {
			lines = append(lines, strings.Repeat(" ", space.Lead*int(n.agent.GetDepth()))+markCell(statusGlyph(n.agent.GetStatus(), t))+
				cmp.Or(safeLine(n.agent.GetGoal()), "Subagent"))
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
	// Re-layout the comparison table only when the page width changes.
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
