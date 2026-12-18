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

// agentProgress tracks one subagent in a window, preserving every thinking, note, and tool step line in order (I4).
type agentProgress struct {
	*agentv1.Subagent
	thinking, notes, tools []string
	// latest stores the most recent note or tool step so newer tool calls are not shadowed by older notes.
	latest string
}

// spawnState tracks active subagents in tree order and completed trees in the window (newest first) for /replay (I4).
type spawnState struct {
	agents []*agentProgress
	trees  []*agentv1.SpawnTree
	// closing marks a turn that ended with background subagents still running, so they stay live until all finish and then archive.
	closing bool
	// version increments on subagent changes so rows redraw only when needed.
	version int
	// dock caches the last drawn dock rows for working subagents across frames.
	dock spawnDock
}

// spawnDock caches the subagent dock rows and the inputs used to render them.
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

// spawnTick returns the current Unix second used to invalidate running-time displays.
func spawnTick(now time.Time) int64 { return now.Unix() }

// apply updates a subagent from a lifecycle event and returns the enclosing SpawnTree if it completes a subagent in an archived tree.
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
	// Sanitize subagent thinking and progress text for safe terminal display.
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

// merged clones base and applies non-zero fields from event, preserving the first Started timestamp and using event's Kind.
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

// finish archives the active fan-out into a SpawnTree at the front of trees, or sets closing if background subagents are still running.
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

// spawnLabel formats a fan-out's label from its top-level goals, falling back to the subagent count.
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

// toolLine formats a subagent's tool call and preview, sanitized onto single lines.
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

// subagentWaiting marks a subagent paused and waiting to auto-resume, returned separately from active rows (waitingRows).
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

// statusWord returns the display label for a subagent status.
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
	// Preserve any custom status string written by the server or stored in an archive.
	return safeLine(status)
}

// spawnNode represents a subagent, its direct children, and aggregated subtree metrics.
type spawnNode struct {
	agent    *agentv1.Subagent
	children []*spawnNode
	agg      spawnAggregate
}

// spawnAggregate stores rolled-up metrics for a subagent subtree.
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

// spawnTree builds a subagent forest from ParentId, sorting siblings by depth and task index and skipping cycles.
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

// flatten returns tree nodes in depth-first pre-order.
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

// widths returns the node count at each tree depth, starting at the root.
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

// sparkline renders a bar chart of level widths, or "" when fewer than two levels exist.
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

// elapsed returns the subagent's recorded duration or elapsed wall time while running.
func elapsed(a *agentv1.Subagent, now time.Time) (time.Duration, bool) {
	if seconds := a.GetDurationSeconds(); seconds > 0 {
		return time.Duration(seconds * float64(time.Second)), true
	}
	if start, ok := knownTime(a.GetStarted()); ok && inFlight(a.GetStatus()) {
		return max(0, now.Sub(start)), true
	}
	return 0, false
}

// activeWidths returns the count of in-flight subagents per depth level and the deepest active level.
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

// spawnHUD formats the status-line summary for subagents (paused state, nesting depth, concurrency caps, and waiting count).
// Returns "" when idle and unpaused.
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

// relists reports whether an event may change delegation limits or waiting-to-resume status.
func (c *chat) relists(event *agentv1.Subagent) bool {
	switch kind := event.GetKind(); {
	case len(c.spawn.agents) == 0, kind == "complete":
		return true
	case kind == "start", kind == "spawn_requested":
		return c.waitsToResume(cmp.Or(event.GetId(), fmt.Sprintf("%s:%d", event.GetDelegationId(), event.GetTaskIndex()))) != nil
	}
	return false
}

// delegationLimits fetches the session's delegation limits and waiting subagents asynchronously, coalescing concurrent requests.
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

// reconcile syncs live and waiting subagents from the server after a stream reconnect and resolves statuses for subagents that finished while disconnected (I4).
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

// endedAs maps a session's final status to a subagent completion status.
func endedAs(status string) string {
	switch status {
	case "complete", "empty":
		return "completed"
	case "error":
		return "failed"
	}
	return "interrupted"
}

// ticking schedules a 1-second redraw loop while any subagent in the session is in flight.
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

// agentsWorking reports whether any subagent in the session is currently running or queued.
func (c *chat) agentsWorking() bool {
	return slices.ContainsFunc(c.subagents(), func(a *agentv1.Subagent) bool { return inFlight(a.GetStatus()) })
}

// spawnSummary formats rolled-up subagent totals into a single summary line.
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

// statusGlyph returns the themed glyph for a subagent status.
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

// subagents merges live stream subagents, server-tracked child sessions, and waiting-to-resume entries.
func (c *chat) subagents() []*agentv1.Subagent {
	agents := c.reported()
	for _, wait := range c.waitingRows() {
		switch at := slices.IndexFunc(agents, func(a *agentv1.Subagent) bool { return a.GetId() == wait.GetId() }); {
		case at < 0:
			agents = append(agents, wait)
		case !inFlight(agents[at].GetStatus()):
			// Prefer the listing's waiting state over a non-active stream status, since active stream entries have already resumed.
			kept := proto.Clone(agents[at]).(*agentv1.Subagent)
			kept.Status = subagentWaiting
			agents[at] = kept
		}
	}
	return agents
}

// waitingRows converts waiting entries from the latest server listing into Subagent rows, cached until limits change.
func (c *chat) waitingRows() []*agentv1.Subagent {
	if c.limits != c.listed {
		c.listed, c.relisted, c.waitRows = c.limits, c.relisted+1, nil
		for _, w := range c.limits.GetWaiting() {
			c.waitRows = append(c.waitRows, &agentv1.Subagent{Id: w.GetId(), Goal: w.GetGoal(), Model: w.GetModel(), Status: subagentWaiting})
		}
	}
	return c.waitRows
}

// waitsToResume looks up a waiting entry by subagent ID.
func (c *chat) waitsToResume(id string) *agentv1.WaitingSubagent {
	for _, w := range c.limits.GetWaiting() {
		if w.GetId() == id {
			return w
		}
	}
	return nil
}

// waitingLine formats the retry schedule and attempt count for a waiting subagent.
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

// reported combines live stream subagents with server-tracked child sessions missing from the stream.
func (c *chat) reported() []*agentv1.Subagent {
	agents := c.spawn.live()
	sessions := c.desk.registry.subagentsOf(c)
	// ran maps each child session ID to its subagent ID for parent lookup.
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

// agentsVersion returns a monotonically increasing version covering stream, registry, and waiting-list updates.
func (c *chat) agentsVersion() int {
	c.waitingRows()
	return c.spawn.version + int(c.desk.registry.version) + c.relisted
}

// spawnDrawing caches rendered transcript rows for subagents and their invalidation inputs.
type spawnDrawing struct {
	version, width int
	look           theme.ID
	open, roomy    bool
	tick           int64
	rows           []row
}

// spawnReadout caches the status-line readout for subagents.
type spawnReadout struct {
	version     int
	paused      bool
	depth, wide int32
	text        string
	read        bool
}

// hudText returns the cached status-line readout for subagents, recomputing when subagents or limits change.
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

// spawnRows returns rendered transcript rows for the subagent tree, caching across frames.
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

// spawnDrawn renders the subagent section header and expanded tree rows.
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
		// Indent each depth level to align with the parent's text column.
		nest := strings.Repeat(" ", space.Lead*(int(a.GetDepth())+1))
		var meta []string
		if word := statusWord(a.GetStatus()); word != "" {
			meta = append(meta, word)
		}
		// Sanitize model-provided goal and model fields.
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
		head := nest + markCell(statusGlyph(a.GetStatus(), t))
		for _, text := range hanging(head, line, w, nil) {
			rows = append(rows, row{text: text, lead: headed(head, w)})
		}
		// Show the latest step for active subagents, or the retry schedule for waiting subagents.
		detail := ""
		switch {
		case inFlight(a.GetStatus()):
			detail = strs.Line(cmp.Or(c.spawn.latest(a.GetId()), toolLine(a.GetTool(), a.GetPreview())))
		case a.GetStatus() == subagentWaiting:
			detail = waitingLine(c.waitsToResume(a.GetId()), now)
		}
		if detail != "" {
			for _, text := range hanging(nest+indent, "↳ "+detail, w, dim) {
				rows = append(rows, row{text: text, lead: headed(nest+indent, w)})
			}
		}
	}
	return rows
}

// latest returns the subagent's most recent sanitized note, output preview, or tool step.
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

// agentDock returns the cached header and item rows for the working-subagents dock.
func (c *chat) agentDock(w, room int, line bool) (head, items []string) {
	agents := c.subagents()
	if len(agents) == 0 {
		return nil, nil
	}
	t := c.kit.Env.Theme
	now := time.Now()
	key := spawnDock{ok: true, version: c.agentsVersion(), width: w, line: line, look: t.ID(), keys: c.kit.Env.Keys.Version()}
	// Omit the per-second tick when the dock is folded.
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

// agentDrawn renders the working-subagents dock header and detail rows.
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
		// Append the first subagent's latest step on a single-line dock if it fits within room.
		if detail := strs.Line(cmp.Or(c.spawn.latest(working[0].GetId()), toolLine(working[0].GetTool(), working[0].GetPreview()))); detail != "" {
			if rows := atLead(cool(t.Glyphs.Bullet), count+" · "+detail, w, cool); len(rows) <= room {
				return rows, nil
			}
		}
		return atLead(cool(t.Glyphs.Bullet), count, w, cool), nil
	}
	// Render each working subagent with a status row and a wrapped latest-step row.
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
