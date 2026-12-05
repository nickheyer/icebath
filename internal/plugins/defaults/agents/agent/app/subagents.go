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
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

const (
	// Newest lines of thinking, progress notes and tool steps each subagent keeps
	thinkingTail = 6
	notesTail    = 6
	toolsTail    = 8
	// Finished spawn trees a window keeps for /replay
	treesKept = 10
)

// What a window knows of one subagent: the fields its events carried, merged, and the newest of its thinking, notes and tool steps
type agentProgress struct {
	*agentv1.Subagent
	thinking, notes, tools []string
}

// Subagents of the fan-out the session runs now, in tree order, and the finished trees, newest first
type spawnState struct {
	agents []*agentProgress
	trees  []*agentv1.SpawnTree
	// Count that moves with every change of the subagents, so what is drawn of them is drawn again only then
	version int
	// Dock rows of the subagents working now as last drawn, which the dock asks for on every frame
	dock spawnDock
}

// Dock rows of the subagents working now as last drawn, with what they were drawn for: the subagents, the room, the fold, the look, the
// keys and the tenth of a second their running times were counted at
type spawnDock struct {
	ok                    bool
	version, width, limit int
	folded                bool
	look                  theme.ID
	keys                  uint64
	tick                  int64
	rows                  []string
}

// Tenth of a second running times are counted at, which render.Elapsed shows them to under a minute: what is drawn of subagents that work
// is drawn again only as it moves on
func spawnTick(now time.Time) int64 { return now.UnixMilli() / 100 }

// Moves one subagent by its lifecycle event. The tree finished, when the event completes a subagent of a tree already kept, so it is saved
// again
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
	switch kind {
	case "spawn_requested", "start":
		if !finalStatus(base.GetStatus()) {
			next.Status = map[bool]string{true: "running", false: "queued"}[kind == "start"]
		}
	case "thinking", "progress":
		if text == "" {
			return nil
		}
		next.Status = keptStatus(base.GetStatus())
		if kind == "thinking" {
			base.thinking = pushTail(base.thinking, text, thinkingTail)
		} else {
			base.notes = pushTail(base.notes, text, notesTail)
		}
	case "tool":
		next.Status = keptStatus(base.GetStatus())
		base.tools = pushTail(base.tools, toolLine(cmp.Or(event.GetTool(), "Delegate"), cmp.Or(event.GetPreview(), text)), toolsTail)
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

// The fields of the event over what was known, a field the event leaves at its zero kept as it was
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
	if event.GetTranscript() != "" {
		next.Transcript = event.GetTranscript()
	}
	next.Kind = event.GetKind()
	return next
}

// The fan-out of the turn that ended kept as a finished tree, newest first. nil when it started no subagent
func (s *spawnState) finish(session string) *agentv1.SpawnTree {
	if len(s.agents) == 0 {
		return nil
	}
	tree := &agentv1.SpawnTree{SessionId: session, Finished: timestamppb.Now(), Label: spawnLabel(s.agents)}
	for _, a := range s.agents {
		if tree.Started == nil || a.GetStarted() != nil && a.GetStarted().AsTime().Before(tree.Started.AsTime()) {
			tree.Started = a.GetStarted()
		}
		tree.Subagents = append(tree.Subagents, a.Subagent)
	}
	s.agents = nil
	s.trees = append([]*agentv1.SpawnTree{tree}, s.trees...)[:min(len(s.trees)+1, treesKept)]
	s.version++
	return tree
}

// Label of a fan-out: its first two goals at the top, otherwise how many agents it ran
func spawnLabel(agents []*agentProgress) string {
	known := map[string]bool{}
	for _, a := range agents {
		known[a.GetId()] = true
	}
	var top []string
	for _, a := range agents {
		if len(top) < 2 && (a.GetParentId() == "" || !known[a.GetParentId()]) {
			top = append(top, cmp.Or(strs.Line(a.GetGoal()), "Subagent"))
		}
	}
	if len(top) > 0 {
		return strings.Join(top, " · ")
	}
	return strs.Count(len(agents), "subagent")
}

func pushTail(list []string, text string, keep int) []string {
	if len(list) > 0 && list[len(list)-1] == text {
		return list
	}
	list = append(list, text)
	return list[max(0, len(list)-keep):]
}

// Line of a subagent's tool step: the tool and what it was given
func toolLine(tool, preview string) string {
	if preview = strs.Line(preview); preview == "" {
		return tool
	}
	return tool + "  " + preview
}

var subagentStatuses = []string{"completed", "error", "failed", "interrupted", "queued", "running", "timeout"}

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

// Status of a subagent in words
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
	}
	return status
}

// One subagent with the subagents it started and the counts of its subtree
type spawnNode struct {
	agent    *agentv1.Subagent
	children []*spawnNode
	agg      spawnAggregate
}

// Counts rolled up over a subtree
type spawnAggregate struct {
	active, descendants, depth, tools int
	input, output                     int64
	duration                          time.Duration
}

func (a *spawnAggregate) add(child spawnAggregate) {
	a.tools += child.tools
	a.duration += child.duration
	a.descendants += child.descendants + 1
	a.active += child.active
	a.depth = max(a.depth, child.depth+1)
	a.input += child.input
	a.output += child.output
}

// Tree of the subagents by the parent each names, those whose parent is not among them at the top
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
		if inFlight(a.GetStatus()) {
			node.agg.active = 1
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

// Nodes in the order the tree shows them, each after its parent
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

// Agents at each level of the tree, the top level first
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

// Bars of the counts, one per level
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

// How long the agent ran: its final duration, or the time since it started while it runs
func elapsed(a *agentv1.Subagent, now time.Time) (time.Duration, bool) {
	if seconds := a.GetDurationSeconds(); seconds > 0 {
		return time.Duration(seconds * float64(time.Second)), true
	}
	if a.GetStarted() != nil && inFlight(a.GetStatus()) {
		return max(0, now.Sub(a.GetStarted().AsTime())), true
	}
	return 0, false
}

// Read-out of the subagents for the status line: whether new ones are held back, how deep they go against the most allowed, and how many
// work at once at the widest level against the most allowed with any working beyond it, led by "at the limit" once a cap is reached; empty
// with no subagent and nothing held back
func spawnHUD(agents []*agentv1.Subagent, limits *agentv1.SubagentsResponse) string {
	paused := limits.GetPaused()
	tree := spawnTree(agents)
	totals := spawnTotals(tree)
	if totals.descendants == 0 && !paused {
		return ""
	}
	maxDepth, maxWidth := int(limits.GetMaxSpawnDepth()), int(limits.GetMaxConcurrentChildren())
	depth, widest := max(0, totals.depth), 0
	for _, width := range widths(tree) {
		widest = max(widest, width)
	}
	var pieces []string
	if paused {
		pieces = append(pieces, "new subagents held back")
	}
	full := false
	if totals.descendants > 0 {
		label := "subagents " + strconv.Itoa(depth) + " deep"
		if maxDepth > 0 {
			label = "subagents " + strconv.Itoa(depth) + " of " + strconv.Itoa(maxDepth) + " deep"
			full = depth >= maxDepth
		}
		pieces = append(pieces, label)
		if totals.active > 0 {
			label = strconv.Itoa(widest) + " at once"
			if maxWidth > 0 {
				label = strconv.Itoa(widest) + " of " + strconv.Itoa(maxWidth) + " at once"
				full = full || widest >= maxWidth
			}
			if extra := totals.active - widest; extra > 0 {
				label += ", " + strconv.Itoa(extra) + " more working"
			}
			pieces = append(pieces, label)
		}
	}
	text := strings.Join(pieces, ", ")
	if full {
		text = "at the limit: " + text
	}
	return text
}

// Reads the session's delegation caps and pause for the status line, as a fan-out starts
func (c *chat) delegationLimits() tea.Cmd {
	if c.id == "" || c.limiting {
		return nil
	}
	c.limiting = true
	kit, session, on := c.kit, c.id, c.on()
	return tui.Async(func() func() tea.Cmd {
		response, err := c.desk.agents.Subagents(kit.Env.Ctx, &agentv1.SubagentsRequest{SessionId: session, Profile: on})
		return func() tea.Cmd {
			c.limiting = false
			if err == nil {
				c.limits = response
			}
			return nil
		}
	})
}

// Totals as one line: how deep, how many subagents, tool calls, time, tokens and how many work now
func spawnSummary(totals spawnAggregate) string {
	pieces := []string{strs.Count(totals.descendants, "subagent"), strs.Count(max(0, totals.depth), "level") + " deep"}
	if totals.tools > 0 {
		pieces = append(pieces, strs.Count(totals.tools, "tool call"))
	}
	if totals.duration > 0 {
		pieces = append(pieces, render.Elapsed(totals.duration))
	}
	if tokens := totals.input + totals.output; tokens > 0 {
		pieces = append(pieces, render.Tokens(int(tokens))+" tokens")
	}
	if totals.active > 0 {
		pieces = append(pieces, strconv.Itoa(totals.active)+" working")
	}
	return strings.Join(pieces, " · ")
}

// Mark of a status and the words it is shown with
func statusGlyph(status string, t theme.Theme) string {
	switch status {
	case "running":
		return render.Cool(t.Glyphs.Live, t)
	case "queued":
		return render.Dim(t.Glyphs.Hollow, t)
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

// The one list of the session's subagents every view reads: those its stream told of, then those the server runs under it that the stream
// did not name, such as subagents still at work after their turn ended
func (c *chat) subagents() []*agentv1.Subagent {
	agents := c.spawn.live()
	sessions := c.desk.registry.subagentsOf(c)
	// Id of the subagent that runs in each session, which a subagent under it names as its parent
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
			Goal: cmp.Or(s.GetGoal(), s.GetTitle()), Model: s.GetModel(), Status: status, Started: s.GetStarted(), Depth: depth[s.GetSessionId()]})
	}
	return agents
}

// Count that moves whenever the subagents of the session may have changed, which what is drawn of them is kept by
func (c *chat) agentsVersion() int { return c.spawn.version + int(c.desk.registry.version) }

// Rows of the fan-out running now as last drawn, with what they were drawn for: kept until the subagents change, and while one of them
// still works until the tenth of a second its time is counted at moves on
type spawnDrawing struct {
	version, width int
	look           theme.ID
	open           bool
	tick           int64
	rows           []row
}

// Read-out of the subagents for the status line as last worked out, with the subagents and the caps it was worked out for
type spawnReadout struct {
	version     int
	paused      bool
	depth, wide int32
	text        string
	read        bool
}

// What the status line says of the subagents, worked out again only once they or the caps changed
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

// Rows of the fan-out running now in the transcript: its headline, then each subagent under its parent with its newest step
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
	version := c.agentsVersion()
	kept := c.spawned
	if kept.rows != nil && kept.version == version && kept.width == w && kept.look == t.ID() && kept.open == open && kept.tick == tick {
		return kept.rows
	}
	rows := c.spawnDrawn(agents, w, open)
	c.spawned = spawnDrawing{version: version, width: w, look: t.ID(), open: open, tick: tick, rows: rows}
	return rows
}

// Rows of the subagents of the session, drawn again
func (c *chat) spawnDrawn(agents []*agentv1.Subagent, w int, open bool) []row {
	t := c.kit.Env.Theme
	tree := spawnTree(agents)
	totals := spawnTotals(tree)
	head := render.Heading("Subagents", t) + render.Dim("  "+spawnSummary(totals), t)
	if spark := sparkline(widths(tree)); spark != "" {
		head += render.Dim("  "+spark, t)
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
	now := time.Now()
	for _, node := range flatten(tree) {
		a := node.agent
		// Each level of the tree sets its subagents' marks where the text of the level above starts
		nest := strings.Repeat(" ", space.Lead*(int(a.GetDepth())+1))
		var meta []string
		if word := statusWord(a.GetStatus()); word != "" {
			meta = append(meta, word)
		}
		if a.GetToolCount() > 0 {
			meta = append(meta, strs.Count(int(a.GetToolCount()), "tool call"))
		}
		if took, ok := elapsed(a, now); ok {
			meta = append(meta, render.Elapsed(took))
		}
		line := cmp.Or(strs.Line(a.GetGoal()), "Subagent") + dim("  "+strings.Join(meta, " · "))
		for _, text := range hanging(nest+markCell(statusGlyph(a.GetStatus(), t)), line, w, nil) {
			rows = append(rows, row{text: text})
		}
		if detail := c.spawn.latest(a.GetId()); detail != "" && inFlight(a.GetStatus()) {
			for _, text := range hanging(nest+indent, "↳ "+detail, w, dim) {
				rows = append(rows, row{text: text})
			}
		}
	}
	return rows
}

// What the subagent did last: its newest note, output or tool step
func (s *spawnState) latest(id string) string {
	for _, a := range s.agents {
		if a.GetId() != id {
			continue
		}
		switch tail := a.GetOutputTail(); {
		case len(a.notes) > 0:
			return a.notes[len(a.notes)-1]
		case len(tail) > 0 && tail[len(tail)-1].GetPreview() != "":
			return tail[len(tail)-1].GetPreview()
		case len(a.tools) > 0:
			return a.tools[len(a.tools)-1]
		}
		return "starting"
	}
	return ""
}

// Dock rows of the subagents working now, at most limit of them: a head line, then each with how long it runs and what it does in two rows;
// one line when folded or where the room holds no subagent under the head. Drawn again only once the subagents, the room, the fold, the
// look or the keys changed, or the tenth of a second their times are counted at moved on
func (c *chat) agentDock(w, limit int) []string {
	agents := c.subagents()
	if len(agents) == 0 {
		return nil
	}
	t := c.kit.Env.Theme
	now := time.Now()
	key := spawnDock{ok: true, version: c.agentsVersion(), width: w, limit: limit, folded: c.folded, look: t.ID(), keys: c.kit.Env.Keys.Version()}
	// Folded, the dock counts no time
	if !c.folded {
		key.tick = spawnTick(now)
	}
	if kept := c.spawn.dock; kept.ok && kept.version == key.version && kept.width == key.width && kept.limit == key.limit &&
		kept.folded == key.folded && kept.look == key.look && kept.keys == key.keys && kept.tick == key.tick {
		return kept.rows
	}
	key.rows = c.agentDrawn(agents, w, limit, now)
	c.spawn.dock = key
	return key.rows
}

// Dock rows of the subagents working now, drawn again
func (c *chat) agentDrawn(agents []*agentv1.Subagent, w, limit int, now time.Time) []string {
	t := c.kit.Env.Theme
	var working []*agentv1.Subagent
	for _, a := range agents {
		if inFlight(a.GetStatus()) {
			working = append(working, a)
		}
	}
	if len(working) == 0 {
		return nil
	}
	cool := func(text string) string { return render.Cool(text, t) }
	dim := func(text string) string { return render.Dim(text, t) }
	count := strs.Count(len(working), "subagent") + " working"
	if c.folded || limit < 3 {
		// The first subagent's newest step joins the line while the line still fits in the dock's rows
		if detail := c.spawn.latest(working[0].GetId()); detail != "" {
			if rows := atLead(cool(t.Glyphs.Bullet), count+" · "+detail, w, cool); len(rows) <= limit {
				return rows
			}
		}
		return atLead(cool(t.Glyphs.Bullet), count, w, cool)
	}
	// Each subagent under the head takes its goal and its newest step, at space.Lead, its mark in the mark column
	items := make([][]string, len(working))
	for i, a := range working {
		took := ""
		if ran, ok := elapsed(a, now); ok {
			took = " " + dim(render.Elapsed(ran))
		}
		items[i] = append(atLead(statusGlyph(a.GetStatus(), t), cmp.Or(strs.Line(a.GetGoal()), "Subagent")+took, w, nil),
			atLead("", "↳ "+c.spawn.latest(a.GetId()), w, dim)...)
	}
	return docked(atLead(cool(t.Glyphs.Down), count, w, cool), items, limit, func(more int) []string {
		return atLead("", fmt.Sprintf("and %d more", more), w, dim)
	})
}
