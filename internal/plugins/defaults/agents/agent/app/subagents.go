package app

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// agentProgress is a window's knowledge about one subagent: the merged fields from its events, and every line of its thinking, its notes
// and its tool steps, oldest first. No line is ever dropped while the subagent runs, because its oldest steps are details too (I4).
type agentProgress struct {
	*agentv1.Subagent
	thinking, notes, tools []string
	// latest holds the most recent note or tool step recorded for this subagent so newer tool calls are not shadowed by older notes.
	latest string
}

// spawnState has the subagents in the session's running fan-out, in tree order, and every tree that finished in the window, newest first.
// No finished tree leaves while the window is open, so /replay reaches each tree (I4).
type spawnState struct {
	agents []*agentProgress
	trees  []*agentv1.SpawnTree
	// closing marks a turn that ended while subagents kept working in the background: they stay live in agents until all finish, then
	// archive as a finished tree.
	closing bool
	// version counts every change to the subagents, so the rows that show them are drawn again only after a change
	version int
	// dock caches the last drawn dock rows for the working subagents, because the dock asks for its rows on every frame
	dock spawnDock
}

// spawnDock has the subagent dock's last drawn rows and their inputs: the subagents, the width, whether the dock was one line and that
// line's rows, the look, the keys, and the second used for the running times.
type spawnDock struct {
	ok             bool
	version, width int
	line           bool
	room           int
	look           theme.ID
	keys           uint64
	tick           int64
	head, items    []string
}

// spawnTick returns the second for counting running times, the unit that render.Clock shows. The drawings for working subagents are made
// again only when this second moves.
func spawnTick(now time.Time) int64 { return now.Unix() }

// apply updates one subagent from its lifecycle event. When the event completes a subagent in a finished tree that the window already
// keeps, apply returns that tree so the caller saves it again
func (s *spawnState) apply(event *agentv1.Subagent) *agentv1.SpawnTree {
	id := cmp.Or(event.GetId(), fmt.Sprintf("%s:%d", event.GetDelegationId(), event.GetTaskIndex()))
	i := slices.IndexFunc(s.agents, func(a *agentProgress) bool { return a.GetId() == id })
	var kept *agentv1.SpawnTree
	var base *agentProgress
	switch {
	case i >= 0:
		base = s.agents[i]
	default:
		for _, tree := range s.trees {
			if k := slices.IndexFunc(tree.GetSubagents(), func(a *agentv1.Subagent) bool { return a.GetId() == id }); k >= 0 {
				kept, base = tree, &agentProgress{Subagent: tree.GetSubagents()[k]}
				break
			}
		}
	}
	kind := event.GetKind()
	if base == nil {
		if kind != "spawn_requested" && kind != "start" {
			return nil
		}
		base = &agentProgress{Subagent: &agentv1.Subagent{Id: id, Status: "running", TaskCount: 1, Started: cmp.Or(event.GetStarted(), timestamppb.Now())}}
	}
	next := merged(base.Subagent, event)
	next.Id = id
	text := strings.TrimSpace(event.GetText())
	// The thoughts and notes the rows show are a subagent's words, so they are kept the way safe draws them
	shown := strings.TrimSpace(safe(text))
	switch kind {
	case "spawn_requested", "start":
		if !finalStatus(base.GetStatus()) {
			next.Status = map[bool]string{true: "running", false: "queued"}[kind == "start"]
		}
	case "thinking", "progress":
		if shown == "" {
			return nil
		}
		next.Status = keptStatus(base.GetStatus())
		if kind == "thinking" {
			base.thinking = pushed(base.thinking, shown)
		} else {
			base.notes = pushed(base.notes, shown)
			base.latest = shown
		}
	case "tool":
		next.Status = keptStatus(base.GetStatus())
		step := toolLine(cmp.Or(event.GetTool(), "Delegate"), cmp.Or(event.GetPreview(), text))
		base.tools = pushed(base.tools, step)
		if step != "" {
			base.latest = step
		}
	case "complete":
		next.Status = statusOf(event.GetStatus(), "completed")
		next.Summary = cmp.Or(event.GetSummary(), text, base.GetSummary())
		if event.GetDurationSeconds() == 0 {
			next.DurationSeconds = base.GetDurationSeconds()
		}
	}
	base.Subagent = next
	s.version++
	if kept != nil {
		k := slices.IndexFunc(kept.GetSubagents(), func(a *agentv1.Subagent) bool { return a.GetId() == id })
		kept.Subagents[k] = next
		if kind == "complete" {
			return kept
		}
		return nil
	}
	if i < 0 {
		s.agents = append(s.agents, base)
		slices.SortStableFunc(s.agents, func(a, b *agentProgress) int {
			return cmp.Or(cmp.Compare(a.GetDepth(), b.GetDepth()), cmp.Compare(a.GetTaskIndex(), b.GetTaskIndex()))
		})
	}
	return nil
}

// merged returns a copy of base updated with every field that the event sets. A field that the event leaves at its zero value keeps the
// base value, Started keeps the first known start, and Kind always comes from the event
func merged(base, event *agentv1.Subagent) *agentv1.Subagent {
	next := proto.Clone(base).(*agentv1.Subagent)
	if event.GetDelegationId() != "" {
		next.DelegationId = event.GetDelegationId()
	}
	if event.GetParentId() != "" {
		next.ParentId = event.GetParentId()
	}
	if event.GetSessionId() != "" {
		next.SessionId = event.GetSessionId()
	}
	if event.GetDepth() != 0 {
		next.Depth = event.GetDepth()
	}
	if event.GetTaskIndex() != 0 {
		next.TaskIndex = event.GetTaskIndex()
	}
	if event.GetTaskCount() != 0 {
		next.TaskCount = event.GetTaskCount()
	}
	if event.GetGoal() != "" {
		next.Goal = event.GetGoal()
	}
	if event.GetModel() != "" {
		next.Model = event.GetModel()
	}
	if event.GetRole() != "" {
		next.Role = event.GetRole()
	}
	if event.GetToolCount() != 0 {
		next.ToolCount = event.GetToolCount()
	}
	if event.GetDurationSeconds() != 0 {
		next.DurationSeconds = event.GetDurationSeconds()
	}
	for _, pair := range []struct {
		to   *int64
		from int64
	}{{&next.InputTokens, event.GetInputTokens()}, {&next.OutputTokens, event.GetOutputTokens()},
		{&next.ReasoningTokens, event.GetReasoningTokens()}} {
		if pair.from != 0 {
			*pair.to = pair.from
		}
	}
	if event.GetApiCalls() != 0 {
		next.ApiCalls = event.GetApiCalls()
	}
	if event.GetCost() != 0 {
		next.Cost = event.GetCost()
	}
	if event.GetFilesRead() != nil {
		next.FilesRead = event.GetFilesRead()
	}
	if event.GetFilesWritten() != nil {
		next.FilesWritten = event.GetFilesWritten()
	}
	if event.GetOutputTail() != nil {
		next.OutputTail = event.GetOutputTail()
	}
	if event.GetStarted() != nil && next.Started == nil {
		next.Started = event.GetStarted()
	}
	if event.GetTool() != "" {
		next.Tool = event.GetTool()
		next.Preview = event.GetPreview()
	}
	if event.GetTranscript() != "" {
		next.Transcript = event.GetTranscript()
	}
	next.Kind = event.GetKind()
	return next
}

// anyInFlight reports whether any subagent tracked in the live fan-out is still running or queued.
func (s *spawnState) anyInFlight() bool {
	return slices.ContainsFunc(s.agents, func(a *agentProgress) bool { return inFlight(a.GetStatus()) })
}

// finish turns the fan-out from the turn that ended into a finished tree and puts the tree first in trees. It returns nil when the turn did
// not start any subagent, or when background subagents are still in flight. The subagents then stay live in agents until every subagent
// finishes.
func (s *spawnState) finish(session string) *agentv1.SpawnTree {
	if len(s.agents) == 0 {
		s.closing = false
		return nil
	}
	if s.anyInFlight() {
		s.closing = true
		return nil
	}
	s.closing = false
	tree := &agentv1.SpawnTree{SessionId: session, Finished: timestamppb.Now(), Label: spawnLabel(s.agents)}
	for _, a := range s.agents {
		if at, ok := knownTime(a.GetStarted()); ok {
			if first, has := knownTime(tree.Started); !has || at.Before(first) {
				tree.Started = a.GetStarted()
			}
		}
		tree.Subagents = append(tree.Subagents, a.Subagent)
	}
	s.agents = nil
	s.trees = append([]*agentv1.SpawnTree{tree}, s.trees...)
	s.version++
	return tree
}

// maybeFinish archives the live fan-out once a turn that ended with background subagents has no subagent left in flight.
func (s *spawnState) maybeFinish(session string) *agentv1.SpawnTree {
	if !s.closing {
		return nil
	}
	return s.finish(session)
}

// spawnLabel returns a fan-out's label: every goal at its top, otherwise how many agents it ran.
func spawnLabel(agents []*agentProgress) string {
	known := map[string]bool{}
	for _, a := range agents {
		known[a.GetId()] = true
	}
	var top []string
	for _, a := range agents {
		if a.GetParentId() == "" || !known[a.GetParentId()] {
			top = append(top, cmp.Or(safeLine(a.GetGoal()), "Subagent"))
		}
	}
	if len(top) > 0 {
		return strings.Join(top, " · ")
	}
	return strs.Count(len(agents), "subagent")
}

// pushed returns the list with text appended, or the list unchanged when text repeats its last line.
func pushed(list []string, text string) []string {
	if len(list) > 0 && list[len(list)-1] == text {
		return list
	}
	return append(list, text)
}

// toolLine returns a subagent's tool step line: the tool and its arguments. The preview can quote a tool's output, so both go through
// safeLine.
func toolLine(tool, preview string) string {
	tool, preview = safeLine(tool), safeLine(preview)
	switch {
	case tool == "":
		return preview
	case preview == "":
		return tool
	}
	return tool + apart + preview
}

var subagentStatuses = []string{"completed", "error", "failed", "interrupted", "queued", "running", "timeout", subagentWaiting}

// subagentWaiting is the status of a subagent that stopped and waits to resume by itself, which the server's listing of the session's
// subagents gives apart from the running ones (waitingRows)
const subagentWaiting = "waiting_to_resume"

func statusOf(status, fallback string) string {
	if lowered := strings.ToLower(status); slices.Contains(subagentStatuses, lowered) {
		return lowered
	}
	return fallback
}

func finalStatus(status string) bool {
	return status != "" && status != "running" && status != "queued"
}

func keptStatus(status string) string {
	if finalStatus(status) {
		return status
	}
	return "running"
}

func inFlight(status string) bool { return status == "running" || status == "queued" }

// statusWord returns the word that the rows show for a subagent status
func statusWord(status string) string {
	switch status {
	case "running":
		return "working"
	case "queued":
		return "waiting to start"
	case "completed":
		return "done"
	case "failed", "error":
		return "failed"
	case "timeout":
		return "ran out of time"
	case "interrupted":
		return "stopped"
	case subagentWaiting:
		return "waiting to resume"
	}
	// A status of another kind is shown as a saved tree or the server wrote it
	return safeLine(status)
}

// spawnNode is one subagent with the child subagents that it started and the counts for its subtree
type spawnNode struct {
	agent    *agentv1.Subagent
	children []*spawnNode
	agg      spawnAggregate
}

// spawnAggregate has the counts rolled up over a subtree: waiting counts the subagents that wait to resume
type spawnAggregate struct {
	active, waiting, descendants, depth, tools int
	input, output                              int64
	duration                                   time.Duration
}

func (a *spawnAggregate) add(child spawnAggregate) {
	a.tools += child.tools
	a.duration += child.duration
	a.descendants += child.descendants + 1
	a.active += child.active
	a.waiting += child.waiting
	a.depth = max(a.depth, child.depth+1)
	a.input += child.input
	a.output += child.output
}

// spawnTree builds the subagent tree from the parent ID on each subagent and sorts siblings by depth and task index. A subagent with a
// parent outside the list sits at the top level, and a child that is already among its own ancestors is skipped
func spawnTree(agents []*agentv1.Subagent) []*spawnNode {
	known := map[string]bool{}
	for _, a := range agents {
		known[a.GetId()] = true
	}
	byParent := map[string][]*agentv1.Subagent{}
	for _, a := range agents {
		parent := ""
		if known[a.GetParentId()] {
			parent = a.GetParentId()
		}
		byParent[parent] = append(byParent[parent], a)
	}
	for _, bucket := range byParent {
		slices.SortStableFunc(bucket, func(x, y *agentv1.Subagent) int {
			return cmp.Or(cmp.Compare(x.GetDepth(), y.GetDepth()), cmp.Compare(x.GetTaskIndex(), y.GetTaskIndex()))
		})
	}
	path := map[string]bool{}
	var build func(a *agentv1.Subagent) *spawnNode
	build = func(a *agentv1.Subagent) *spawnNode {
		path[a.GetId()] = true
		node := &spawnNode{agent: a}
		node.agg = spawnAggregate{tools: int(a.GetToolCount()), duration: time.Duration(a.GetDurationSeconds() * float64(time.Second)),
			input: a.GetInputTokens(), output: a.GetOutputTokens()}
		switch status := a.GetStatus(); {
		case inFlight(status):
			node.agg.active = 1
		case status == subagentWaiting:
			node.agg.waiting = 1
		}
		for _, kid := range byParent[a.GetId()] {
			if !path[kid.GetId()] {
				child := build(kid)
				node.children = append(node.children, child)
				node.agg.add(child.agg)
			}
		}
		delete(path, a.GetId())
		return node
	}
	var out []*spawnNode
	for _, a := range byParent[""] {
		out = append(out, build(a))
	}
	return out
}

func spawnTotals(tree []*spawnNode) spawnAggregate {
	var totals spawnAggregate
	for _, node := range tree {
		totals.add(node.agg)
	}
	return totals
}

// flatten lists the nodes in tree order, each node after its parent
func flatten(tree []*spawnNode) []*spawnNode {
	var out []*spawnNode
	var walk func(nodes []*spawnNode)
	walk = func(nodes []*spawnNode) {
		for _, n := range nodes {
			out = append(out, n)
			walk(n.children)
		}
	}
	walk(tree)
	return out
}

// widths counts the subagents at each tree level, top level first
func widths(tree []*spawnNode) []int {
	var out []int
	var walk func(nodes []*spawnNode, depth int)
	walk = func(nodes []*spawnNode, depth int) {
		if len(nodes) == 0 {
			return
		}
		for len(out) <= depth {
			out = append(out, 0)
		}
		out[depth] += len(nodes)
		for _, n := range nodes {
			walk(n.children, depth+1)
		}
	}
	walk(tree, 0)
	return out
}

// sparkline draws one bar per level, scaled to the largest count. It returns an empty string when there are fewer than two levels
func sparkline(values []int) string {
	if len(values) < 2 {
		return ""
	}
	bars := []rune("▁▂▃▄▅▆▇█")
	peak := slices.Max(values)
	var out strings.Builder
	for _, v := range values {
		out.WriteRune(bars[min(len(bars)-1, int(math.Round(float64(v)/float64(max(peak, 1))*float64(len(bars)-1))))])
	}
	return out.String()
}

// elapsed returns how long the agent ran: its final duration, or the time since it started while it runs
func elapsed(a *agentv1.Subagent, now time.Time) (time.Duration, bool) {
	if seconds := a.GetDurationSeconds(); seconds > 0 {
		return time.Duration(seconds * float64(time.Second)), true
	}
	if start, ok := knownTime(a.GetStarted()); ok && inFlight(a.GetStatus()) {
		return max(0, now.Sub(start)), true
	}
	return 0, false
}

// activeWidths returns how many in-flight subagents work at each level of the tree, and the deepest level with one still working.
func activeWidths(tree []*spawnNode) ([]int, int) {
	var out []int
	deepest := 0
	var walk func(nodes []*spawnNode, depth int)
	walk = func(nodes []*spawnNode, depth int) {
		for _, n := range nodes {
			if inFlight(n.agent.GetStatus()) {
				for len(out) <= depth {
					out = append(out, 0)
				}
				out[depth]++
				deepest = max(deepest, depth+1)
			}
			walk(n.children, depth+1)
		}
	}
	walk(tree, 0)
	return out, deepest
}

// spawnHUD returns the subagent readout for the status line. It reports whether new subagents are held back, the nesting depth (against
// the depth cap when nesting is on), and the subagent count at the widest active level against the concurrency cap, and how many more
// subagents work outside that level. Without depth or concurrency figures it reports the subagent count. Then it reports how many
// subagents wait to resume by themselves. The readout starts with "at the limit" only when the active subagents reach a cap. It is empty
// when the session has no subagent and nothing is held back
func spawnHUD(agents []*agentv1.Subagent, limits *agentv1.SubagentsResponse) string {
	paused := limits.GetPaused()
	tree := spawnTree(agents)
	totals := spawnTotals(tree)
	if totals.descendants == 0 && !paused {
		return ""
	}
	others := totals.descendants - totals.waiting
	maxDepth, maxWidth := int(limits.GetMaxSpawnDepth()), int(limits.GetMaxConcurrentChildren())
	activeLevels, activeDepth := activeWidths(tree)
	widest := 0
	for _, width := range activeLevels {
		widest = max(widest, width)
	}
	var pieces []string
	if paused {
		pieces = append(pieces, "new subagents held back")
	}
	full := false
	if others > 0 {
		shownDepth := max(0, totals.depth)
		if totals.active > 0 {
			shownDepth = activeDepth
		}
		var sub []string
		switch {
		case maxDepth > 1:
			sub = append(sub, strconv.Itoa(shownDepth)+" of "+strconv.Itoa(maxDepth)+" deep")
			if totals.active > 0 && activeDepth >= maxDepth {
				full = true
			}
		case shownDepth > 1:
			sub = append(sub, strconv.Itoa(shownDepth)+" deep")
		}
		if totals.active > 0 {
			label := strconv.Itoa(widest) + " at once"
			if maxWidth > 0 {
				label = strconv.Itoa(widest) + " of " + strconv.Itoa(maxWidth) + " at once"
				if widest >= maxWidth {
					full = true
				}
			}
			if extra := totals.active - widest; extra > 0 {
				label += ", " + strconv.Itoa(extra) + " more working"
			}
			sub = append(sub, label)
		}
		if len(sub) > 0 {
			pieces = append(pieces, "subagents "+strings.Join(sub, ", "))
		} else {
			pieces = append(pieces, strs.Count(others, "subagent"))
		}
	}
	if totals.waiting > 0 {
		pieces = append(pieces, strs.Count(totals.waiting, "subagent")+" waiting to resume")
	}
	text := strings.Join(pieces, ", ")
	if full {
		text = "at the limit: " + text
	}
	return text
}

// relists reports whether a subagent event changes what the session's delegation state says: the first subagent the window hears of, which
// the status line compares with the caps, one that ended and may wait to resume now, and one the listing shows waiting that resumed
func (c *chat) relists(event *agentv1.Subagent) bool {
	switch kind := event.GetKind(); {
	case len(c.spawn.agents) == 0, kind == "complete":
		return true
	case kind == "start", kind == "spawn_requested":
		return c.waitsToResume(cmp.Or(event.GetId(), fmt.Sprintf("%s:%d", event.GetDelegationId(), event.GetTaskIndex()))) != nil
	}
	return false
}

// delegationLimits reads the session's delegation state: its caps and pause for the status line, and the subagents that wait to resume for
// the list of subagents. A read asked for while one runs is made again once that one answers, so the window never keeps a state older than
// the change that asked for it. Every card draws again once the state is in (tui.Async)
func (c *chat) delegationLimits() tea.Cmd {
	if c.id == "" {
		return nil
	}
	if c.limiting {
		c.relimit = true
		return nil
	}
	c.limiting = true
	kit, session, on := c.kit, c.id, c.on()
	return tui.Async(func() func() tea.Cmd {
		response, err := c.desk.agents.Subagents(kit.Env.Ctx, &agentv1.SubagentsRequest{SessionId: session, Profile: on})
		return func() tea.Cmd {
			c.limiting = false
			again := c.relimit
			c.relimit = false
			if err == nil && c.id == session {
				c.limits = response
				c.tree.refresh()
			}
			if again {
				return c.delegationLimits()
			}
			return nil
		}
	})
}

// reconcile updates the window's subagents from the server after its stream's opening, because the opening leaves the subagents out: a
// dropped stream missed their events in the meantime, and a window opened during a fan-out missed its start. Every subagent that the server
// runs takes its state, model, tool count and newest tool from the server, including a subagent new to the window. Every subagent that the
// window shows as working and the server no longer runs takes its session's last reply status, read off the UI loop, so no
// subagent shows as working with a growing running time after it ended (I4). The subagents that wait to resume come with the same
// listing, also for an idle session, as they wait across restarts of icebath.
func (c *chat) reconcile() tea.Cmd {
	if c.id == "" {
		return nil
	}
	known := map[string]string{}
	for _, a := range c.spawn.agents {
		if inFlight(a.GetStatus()) {
			known[a.GetId()] = a.GetSessionId()
		}
	}
	kit, id, on := c.kit, c.id, c.on()
	return tui.AsyncTo(c, func() func() tea.Cmd {
		ctx := kit.Env.Ctx
		response, err := c.desk.agents.Subagents(ctx, &agentv1.SubagentsRequest{SessionId: id, Profile: on})
		if err != nil {
			return nil
		}
		running := map[string]bool{}
		for _, s := range response.GetSubagents() {
			running[s.GetId()] = true
		}
		var ended []string
		for agent, session := range known {
			if !running[agent] && session != "" {
				ended = append(ended, session)
			}
		}
		outcomes := map[string]*sessionsv1.Session{}
		if len(ended) > 0 {
			if listed, err := c.desk.sessions.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Ids: ended, Profile: on, Status: true,
				Limit: int32(len(ended)), IncludeChildren: true, IncludeEmpty: true, IncludeHidden: true, IncludeArchived: true}}); err == nil {
				for _, session := range listed.GetSessions() {
					outcomes[session.GetId()] = session
				}
			}
		}
		return func() tea.Cmd {
			if c.id != id {
				return nil
			}
			c.limits = response
			var cmds []tea.Cmd
			for _, s := range response.GetSubagents() {
				kind := "start"
				if s.GetStatus() == "queued" {
					kind = "spawn_requested"
				}
				c.spawn.apply(&agentv1.Subagent{Kind: kind, Id: s.GetId(), ParentId: s.GetParentId(), Depth: s.GetDepth(), Goal: s.GetGoal(),
					DelegationId: s.GetDelegationId(), Model: s.GetModel(), Started: s.GetStarted(), ToolCount: s.GetToolCount(),
					Transcript: s.GetTranscript(), SessionId: s.GetSessionId(), TaskIndex: s.GetTaskIndex(), TaskCount: s.GetTaskCount()})
				if tool := s.GetLastTool(); tool != "" && c.spawn.latest(s.GetId()) == "" {
					c.spawn.apply(&agentv1.Subagent{Kind: "tool", Id: s.GetId(), Tool: tool})
				}
			}
			for agent, session := range known {
				if running[agent] {
					continue
				}
				outcome := outcomes[session]
				done := &agentv1.Subagent{Kind: "complete", Id: agent, Status: endedAs(outcome.GetStatus())}
				for _, a := range c.spawn.agents {
					if a.GetId() == agent {
						if start, set := knownTime(a.GetStarted()); set {
							if end, over := knownTime(cmp.Or(outcome.GetEnded(), outcome.GetUpdated())); over && end.After(start) {
								done.DurationSeconds = end.Sub(start).Seconds()
							}
						}
					}
				}
				if tree := c.spawn.apply(done); tree != nil {
					cmds = append(cmds, c.saveTree(tree))
				}
			}
			if !c.log.busy && len(c.spawn.agents) > 0 {
				if c.spawn.anyInFlight() {
					c.spawn.closing = true
				} else if tree := c.spawn.maybeFinish(c.id); tree != nil {
					cmds = append(cmds, c.saveTree(tree))
				}
			}
			c.tree.refresh()
			return tea.Batch(append(cmds, c.kit.WM.Touch(c), c.ticking())...)
		}
	})
}

// endedAs returns a subagent's status from its session's last reply status in a listing: done after a complete or empty reply, failed after
// a failed reply, and stopped after an interrupted reply or when the session could not be read.
func endedAs(status string) string {
	switch status {
	case "complete", "empty":
		return "completed"
	case "error":
		return "failed"
	}
	return "interrupted"
}

// ticking keeps the running times of the window's working subagents current: each second while a subagent works, the window is drawn again
// for the times in its dock and in its open subagent rows, and nothing else changes. So a window with an idle session and subagents that
// work in the background counts their times too. One ticker runs per window, and it stops once no subagent works or the window closed.
func (c *chat) ticking() tea.Cmd {
	if c.counting || !c.agentsWorking() {
		return nil
	}
	c.counting = true
	epoch := c.epoch
	var tick func() tea.Cmd
	tick = func() tea.Cmd {
		return tui.After(c.kit.Env.Ctx, time.Second, func() tea.Cmd {
			if epoch != c.epoch || !c.agentsWorking() {
				c.counting = false
				return nil
			}
			return tea.Batch(c.kit.WM.Touch(c), tick())
		})
	}
	return tick()
}

// agentsWorking reports whether a subagent in the window's session works or waits to start, by the window's and the server's knowledge.
func (c *chat) agentsWorking() bool {
	return slices.ContainsFunc(c.subagents(), func(a *agentv1.Subagent) bool { return inFlight(a.GetStatus()) })
}

// spawnSummary writes the totals on one line: the subagent count, how deep they go, tool calls, time, tokens, how many work now and how
// many wait to resume
func spawnSummary(totals spawnAggregate) string {
	pieces := []string{strs.Count(totals.descendants, "subagent"), strs.Count(max(0, totals.depth), "level") + " deep"}
	if totals.tools > 0 {
		pieces = append(pieces, strs.Count(totals.tools, "tool call"))
	}
	if totals.duration > 0 {
		pieces = append(pieces, render.Clock(totals.duration))
	}
	if tokens := totals.input + totals.output; tokens > 0 {
		pieces = append(pieces, render.Tokens(int(tokens))+" tokens")
	}
	if totals.active > 0 {
		pieces = append(pieces, strconv.Itoa(totals.active)+" working")
	}
	if totals.waiting > 0 {
		pieces = append(pieces, strconv.Itoa(totals.waiting)+" waiting to resume")
	}
	return strings.Join(pieces, " · ")
}

// statusGlyph returns the colored mark for a subagent status, which the rows show beside the status word
func statusGlyph(status string, t theme.Theme) string {
	switch status {
	case "running":
		return render.Cool(t.Glyphs.Live, t)
	case "queued":
		return render.Dim(t.Glyphs.Hollow, t)
	case subagentWaiting:
		return render.Warm(t.Glyphs.Hollow, t)
	case "completed":
		return render.Good(t.Glyphs.Done, t)
	case "interrupted", "timeout":
		return render.Warm(t.Glyphs.Warn, t)
	case "failed", "error":
		return render.Bad(t.Glyphs.Fail, t)
	}
	return render.Dim("?", t)
}

func (s *spawnState) live() []*agentv1.Subagent {
	out := make([]*agentv1.Subagent, len(s.agents))
	for i, a := range s.agents {
		out[i] = a.Subagent
	}
	return out
}

// subagents returns the single subagent list that every view reads: first the subagents from the session stream, then the subagent
// sessions that the server runs under this session and the stream did not report, for example subagents that keep working after their
// turn ended, then the subagents that wait to resume by themselves (waitingRows)
func (c *chat) subagents() []*agentv1.Subagent {
	agents := c.reported()
	for _, wait := range c.waitingRows() {
		switch at := slices.IndexFunc(agents, func(a *agentv1.Subagent) bool { return a.GetId() == wait.GetId() }); {
		case at < 0:
			agents = append(agents, wait)
		case !inFlight(agents[at].GetStatus()):
			// The listing is newer than the stream's last word of a subagent that ended, which now waits to resume. One the stream shows
			// working has resumed since the listing was read
			kept := proto.Clone(agents[at]).(*agentv1.Subagent)
			kept.Status = subagentWaiting
			agents[at] = kept
		}
	}
	return agents
}

// waitingRows returns the subagents the session's last listing shows waiting to resume, as rows of the list of subagents. They are made
// again only once a newer listing came, which moves agentsVersion
func (c *chat) waitingRows() []*agentv1.Subagent {
	if c.limits != c.listed {
		c.listed, c.relisted, c.waitRows = c.limits, c.relisted+1, nil
		for _, w := range c.limits.GetWaiting() {
			c.waitRows = append(c.waitRows, &agentv1.Subagent{Id: w.GetId(), Goal: w.GetGoal(), Model: w.GetModel(), Status: subagentWaiting})
		}
	}
	return c.waitRows
}

// waitsToResume returns the entry of the session's last listing for the subagent that waits to resume, nil for one that does not wait
func (c *chat) waitsToResume(id string) *agentv1.WaitingSubagent {
	for _, w := range c.limits.GetWaiting() {
		if w.GetId() == id {
			return w
		}
	}
	return nil
}

// waitingLine says when a subagent that waits to resume tries again, on this computer's clock or once icebath is back up, how many times it
// tried by itself so far, and when it gives up. The listing's own words stand in for an entry without the moment it tries again or gives
// up. Empty for no entry
func waitingLine(w *agentv1.WaitingSubagent, now time.Time) string {
	if w == nil {
		return ""
	}
	next, timed := knownTime(w.GetNextAttempt())
	ends, ending := knownTime(w.GetGivesUp())
	if note := strs.Line(w.GetNote()); !timed && !ending && note != "" {
		return safeLine(note)
	}
	parts := []string{"tries again once icebath is back up"}
	if timed {
		parts[0] = "tries again at " + clockAt(next, now)
	}
	if tried := int(w.GetAttempts()); tried > 0 {
		parts = append(parts, "tried "+times(tried)+" so far")
	}
	if ending {
		parts = append(parts, "gives up at "+clockAt(ends, now))
	}
	return strings.Join(parts, " · ")
}

// reported returns the subagents the session stream reported, then the subagent sessions that the server runs under this session and the
// stream did not report
func (c *chat) reported() []*agentv1.Subagent {
	agents := c.spawn.live()
	sessions := c.desk.registry.subagentsOf(c)
	// ran maps each session ID to the ID for the subagent that runs in that session, so a subagent in a child session gets its parent
	// subagent ID
	ran := map[string]string{}
	for _, a := range agents {
		if a.GetSessionId() != "" {
			ran[a.GetSessionId()] = a.GetId()
		}
	}
	for _, s := range sessions {
		if s.GetSubagentId() != "" {
			ran[s.GetSessionId()] = s.GetSubagentId()
		}
	}
	depth := map[string]int32{}
	for _, s := range sessions {
		id := cmp.Or(s.GetSubagentId(), s.GetSessionId())
		if parent, under := depth[s.GetParentId()]; under {
			depth[s.GetSessionId()] = parent + 1
		} else {
			depth[s.GetSessionId()] = 0
		}
		if slices.ContainsFunc(agents, func(a *agentv1.Subagent) bool { return a.GetId() == id || a.GetSessionId() == s.GetSessionId() }) {
			continue
		}
		status := "completed"
		switch {
		case s.GetBusy():
			status = "running"
		case s.GetFailed():
			status = "failed"
		}
		agents = append(agents, &agentv1.Subagent{Id: id, ParentId: ran[s.GetParentId()], SessionId: s.GetSessionId(),
			Goal: cmp.Or(s.GetGoal(), c.desk.nameOf(s)), Model: s.GetModel(), Status: status, Started: s.GetStarted(), Depth: depth[s.GetSessionId()],
			Tool: s.GetActivity()})
	}
	return agents
}

// agentsVersion returns a count that moves whenever the session subagents may have changed, a newer listing of those that wait to resume
// included. The cached subagent rows compare it to know when to draw again
func (c *chat) agentsVersion() int {
	c.waitingRows()
	return c.spawn.version + int(c.desk.registry.version) + c.relisted
}

// spawnDrawing has the running fan-out's last drawn rows and their inputs: the subagents, the width, the look, the fold, the density and,
// while a subagent still works, the second that its running time reached.
type spawnDrawing struct {
	version, width int
	look           theme.ID
	open, roomy    bool
	tick           int64
	rows           []row
}

// spawnReadout caches the last status line readout for the subagents, with the subagent version and the caps that produced it
type spawnReadout struct {
	version     int
	paused      bool
	depth, wide int32
	text        string
	read        bool
}

// hudText returns the subagent readout for the status line, and works it out again only after the subagents or the caps change
func (c *chat) hudText() string {
	limits := c.limits
	now := spawnReadout{version: c.agentsVersion(), paused: limits.GetPaused(), depth: limits.GetMaxSpawnDepth(), wide: limits.GetMaxConcurrentChildren(),
		read: true}
	if kept := c.hud; kept.read && kept.version == now.version && kept.paused == now.paused && kept.depth == now.depth && kept.wide == now.wide {
		return kept.text
	}
	now.text = spawnHUD(c.subagents(), limits)
	c.hud = now
	return now.text
}

// spawnRows returns the running fan-out's rows in the transcript: its head, then each subagent under its parent with its newest step.
func (c *chat) spawnRows(w int) []row {
	t := c.kit.Env.Theme
	agents := c.subagents()
	if len(agents) == 0 {
		return nil
	}
	open := c.open("spawn", true)
	if c.painted.opens != nil {
		c.painted.opens["spawn"] = open
	}
	var tick int64
	if open && slices.ContainsFunc(agents, func(a *agentv1.Subagent) bool { return inFlight(a.GetStatus()) }) {
		tick = spawnTick(time.Now())
	}
	version, roomy := c.agentsVersion(), (&drawer{c: c}).roomy()
	kept := c.spawned
	if kept.rows != nil && kept.version == version && kept.width == w && kept.look == t.ID() && kept.open == open && kept.tick == tick &&
		kept.roomy == roomy {
		return kept.rows
	}
	rows := c.spawnDrawn(agents, w, open, roomy)
	c.spawned = spawnDrawing{version: version, width: w, look: t.ID(), open: open, tick: tick, roomy: roomy, rows: rows}
	return rows
}

// spawnDrawn draws the session's subagent rows again: the fold's head, then while the fold is open the tree one nest step in, space.Gap
// rows under the head at the comfortable density.
func (c *chat) spawnDrawn(agents []*agentv1.Subagent, w int, open, roomy bool) []row {
	t := c.kit.Env.Theme
	tree := spawnTree(agents)
	totals := spawnTotals(tree)
	head := render.Heading("Subagents", t) + render.Dim(apart+spawnSummary(totals), t)
	if spark := sparkline(widths(tree)); spark != "" {
		head += render.Dim(apart+spark, t)
	}
	mark := t.Glyphs.Bullet
	if open {
		mark = t.Glyphs.Down
	}
	dim := func(text string) string { return render.Dim(text, t) }
	var rows []row
	for _, text := range atLead(dim(mark), head, w, nil) {
		rows = append(rows, row{text: text, fold: "spawn"})
	}
	if !open {
		return rows
	}
	if roomy {
		rows = append(rows, make([]row, space.Gap)...)
	}
	now := time.Now()
	for _, node := range flatten(tree) {
		a := node.agent
		// Each level of the tree sets its subagents' marks where the text of the level above starts
		nest := strings.Repeat(" ", space.Lead*(int(a.GetDepth())+1))
		var meta []string
		if word := statusWord(a.GetStatus()); word != "" {
			meta = append(meta, word)
		}
		// The goal and the model are a model's words, stored with the subagent
		if model := safeLine(a.GetModel()); model != "" {
			meta = append(meta, model)
		}
		if a.GetToolCount() > 0 {
			meta = append(meta, strs.Count(int(a.GetToolCount()), "tool call"))
		}
		if took, ok := elapsed(a, now); ok {
			meta = append(meta, render.Clock(took))
		}
		line := cmp.Or(strs.Opening(safe(a.GetGoal())), "Subagent") + dim(apart+strings.Join(meta, " · "))
		for _, text := range hanging(nest+markCell(statusGlyph(a.GetStatus(), t)), line, w, nil) {
			rows = append(rows, row{text: text})
		}
		// A working subagent's newest step, or when a waiting one tries again and gives up
		detail := ""
		switch {
		case inFlight(a.GetStatus()):
			detail = strs.Line(cmp.Or(c.spawn.latest(a.GetId()), toolLine(a.GetTool(), a.GetPreview())))
		case a.GetStatus() == subagentWaiting:
			detail = waitingLine(c.waitsToResume(a.GetId()), now)
		}
		if detail != "" {
			for _, text := range hanging(nest+indent, "↳ "+detail, w, dim) {
				rows = append(rows, row{text: text})
			}
		}
	}
	return rows
}

// latest returns what the subagent did last: its newest note, output or tool step, empty before its first. The notes and steps are kept
// safe to draw (apply, toolLine), and an output's preview quotes a tool's output, so it goes through safe.
func (s *spawnState) latest(id string) string {
	for _, a := range s.agents {
		if a.GetId() != id {
			continue
		}
		if a.latest != "" {
			return a.latest
		}
		switch tail := a.GetOutputTail(); {
		case len(a.notes) > 0:
			return a.notes[len(a.notes)-1]
		case len(tail) > 0 && strings.TrimSpace(safe(tail[len(tail)-1].GetPreview())) != "":
			return strings.TrimSpace(safe(tail[len(tail)-1].GetPreview()))
		case len(a.tools) > 0:
			return a.tools[len(a.tools)-1]
		}
		return ""
	}
	return ""
}

// agentDock returns the working subagents' dock: a head line, then two rows for each subagent with its running time and its newest step. As
// one line, which the dock is when folded or when it has no room under its head, the dock is only its head, with the first subagent's
// newest step while that fits in room rows. The rows are drawn again only once the subagents, the width, the line, the look or the keys
// changed, or once the running times reach the next tenth of a second.
func (c *chat) agentDock(w, room int, line bool) (head, items []string) {
	agents := c.subagents()
	if len(agents) == 0 {
		return nil, nil
	}
	t := c.kit.Env.Theme
	now := time.Now()
	key := spawnDock{ok: true, version: c.agentsVersion(), width: w, line: line, look: t.ID(), keys: c.kit.Env.Keys.Version()}
	// A folded dock does not count running time
	if !c.folded {
		key.tick = spawnTick(now)
	}
	if line {
		key.room = room
	}
	if kept := c.spawn.dock; kept.ok && kept.version == key.version && kept.width == key.width && kept.line == key.line &&
		kept.room == key.room && kept.look == key.look && kept.keys == key.keys && kept.tick == key.tick {
		return kept.head, kept.items
	}
	key.head, key.items = c.agentDrawn(agents, w, room, line, now)
	c.spawn.dock = key
	return key.head, key.items
}

// agentDrawn draws the working subagents' dock rows again: the head and each subagent's rows, or only the head as one line.
func (c *chat) agentDrawn(agents []*agentv1.Subagent, w, room int, line bool, now time.Time) (head, items []string) {
	t := c.kit.Env.Theme
	var working []*agentv1.Subagent
	for _, a := range agents {
		if inFlight(a.GetStatus()) {
			working = append(working, a)
		}
	}
	if len(working) == 0 {
		return nil, nil
	}
	cool := func(text string) string { return render.Cool(text, t) }
	dim := func(text string) string { return render.Dim(text, t) }
	count := strs.Count(len(working), "subagent") + " working"
	if line {
		// The first subagent's newest step joins the line while the line still fits in the dock's rows
		if detail := strs.Line(cmp.Or(c.spawn.latest(working[0].GetId()), toolLine(working[0].GetTool(), working[0].GetPreview()))); detail != "" {
			if rows := atLead(cool(t.Glyphs.Bullet), count+" · "+detail, w, cool); len(rows) <= room {
				return rows, nil
			}
		}
		return atLead(cool(t.Glyphs.Bullet), count, w, cool), nil
	}
	// Each subagent under the head gets a row with its goal, state, model and running time, then a row with its newest step. Both rows sit
	// one nest step in, with the mark where the head text starts. Every row wraps in full, so no detail is cut when the texts grow
	for _, a := range working {
		meta := []string{statusWord(a.GetStatus())}
		if model := safeLine(a.GetModel()); model != "" {
			meta = append(meta, model)
		}
		if ran, ok := elapsed(a, now); ok {
			meta = append(meta, render.Clock(ran))
		}
		goal := cmp.Or(strs.Opening(safe(a.GetGoal())), "Subagent")
		step := cmp.Or(c.spawn.latest(a.GetId()), toolLine(a.GetTool(), a.GetPreview()), "No step yet")
		items = append(items, atDepth(1, statusGlyph(a.GetStatus(), t), goal+dim(apart+strings.Join(meta, " · ")),
			w, nil)...)
		items = append(items, atDepth(1, "", "↳ "+strs.Line(step), w, dim)...)
	}
	return atLead(cool(t.Glyphs.Down), count, w, cool), items
}
