package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Usage of /replay and /replay-diff, as the agent's slash facet declares them.
const (
	replayUsage     = "[N | last | list | all | load <path>]"
	replayDiffUsage = "<A> <B>"
)

// spawnNode is a subagent of a saved fan-out with the subagents it started and the sums over its subtree.
type spawnNode struct {
	agent    *agentv1.Subagent
	children []*spawnNode
	sums     spawnSums
}

// spawnSums sums a subtree of a fan-out: its subagents below the root, how deep it goes, its tool calls, time and tokens.
type spawnSums struct {
	descendants, depth, tools int
	tokens                    int64
	took                      time.Duration
}

// add adds the sums of a child subtree to s.
func (s *spawnSums) add(child spawnSums) {
	s.descendants += child.descendants + 1
	s.depth = max(s.depth, child.depth+1)
	s.tools += child.tools
	s.tokens += child.tokens
	s.took += child.took
}

// spawnForest builds the subagents of a fan-out into trees by parent ID, siblings by depth and task index, skipping a cycle.
func spawnForest(agents []*agentv1.Subagent) []*spawnNode {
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
		node := &spawnNode{agent: a, sums: spawnSums{tools: int(a.GetToolCount()), tokens: a.GetInputTokens() + a.GetOutputTokens(),
			took: time.Duration(a.GetDurationSeconds() * float64(time.Second))}}
		for _, kid := range byParent[a.GetId()] {
			if !path[kid.GetId()] {
				child := build(kid)
				node.children = append(node.children, child)
				node.sums.add(child.sums)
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

// spawnTotals sums every tree of a fan-out.
func spawnTotals(forest []*spawnNode) spawnSums {
	var totals spawnSums
	for _, node := range forest {
		totals.add(node.sums)
	}
	return totals
}

// statusWord says a subagent status in words.
func statusWord(status string) string {
	switch status {
	case subagentRunning:
		return "working"
	case subagentQueued:
		return "waiting to start"
	case subagentCompleted:
		return "done"
	case subagentFailed, subagentError:
		return "failed"
	case subagentTimeout:
		return "ran out of time"
	case subagentInterrupted:
		return "stopped"
	case subagentWaiting:
		return "waiting to resume"
	}
	return strs.Line(status)
}

// treeLines writes a saved fan-out as text: its label and when it ended, its totals, then each subagent indented by its depth.
func treeLines(title string, tree *agentv1.SpawnTree) []string {
	forest := spawnForest(tree.GetSubagents())
	totals := spawnTotals(forest)
	head := title + ": " + cmp.Or(strs.Line(tree.GetLabel()), "Subagents")
	if finished := tree.GetFinished(); finished != nil {
		head += ", " + finished.AsTime().UTC().Format("2006-01-02 15:04 UTC")
	}
	lines := []string{head, fmt.Sprintf("%s, depth %d, %s, %s, %s.", strs.Count(totals.descendants, "subagent"), totals.depth,
		strs.Count(totals.tools, "tool call"), strs.Elapsed(treeTook(tree)), strs.Count(int(totals.tokens), "token"))}
	var walk func(nodes []*spawnNode, depth int)
	walk = func(nodes []*spawnNode, depth int) {
		for _, node := range nodes {
			lines = append(lines, strings.Repeat("  ", depth+1)+"- "+cmp.Or(strs.Line(node.agent.GetGoal()), "Subagent")+" ("+
				statusWord(node.agent.GetStatus())+")")
			walk(node.children, depth+1)
		}
	}
	walk(forest, 0)
	return lines
}

// treeTook returns how long a saved fan-out ran, from its first start to its end, or 0 when either is unknown.
func treeTook(tree *agentv1.SpawnTree) time.Duration {
	if tree.GetStarted() == nil || tree.GetFinished() == nil {
		return 0
	}
	return max(tree.GetFinished().AsTime().Sub(tree.GetStarted().AsTime()), 0)
}

// savedTree returns the saved fan-out of session id that ref names: a path Trees lists, or the 1-based place of a reply among the
// session's saved fan-outs, 1 being the last.
func (a *Agent) savedTree(ctx context.Context, profile, id, ref string) (*agentv1.SpawnTree, error) {
	ref = strings.TrimSpace(ref)
	if n, err := strconv.Atoi(ref); err == nil {
		r, err := a.look(ctx, profile, id)
		if err != nil {
			return nil, err
		}
		trees, _ := a.treesOf(r, r.sessionID(), false, math.MaxInt32)
		if n < 1 || n > len(trees) {
			if len(trees) == 0 {
				return nil, connect.NewError(connect.CodeNotFound, "No subagents are saved for this session yet. They are saved when "+
					"their reply ends.")
			}
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("Pick a reply from 1 to %d, where 1 is the last.",
				len(trees)))
		}
		ref = trees[n-1].GetPath()
	}
	name, err := a.profileOf(ctx, profile)
	if err != nil {
		return nil, err
	}
	return a.LoadTree(name, ref)
}

// Replay handles /replay: the subagents of the session's last reply that had any, or of reply N counting back from the last, the list
// of the session's saved fan-outs, every saved fan-out of the profile, or the fan-out in a saved file.
func (a *Agent) Replay(ctx context.Context, id, argument string) (string, error) {
	raw := strings.TrimSpace(argument)
	lower := strings.ToLower(raw)
	r, err := a.readRun(ctx, id)
	if err != nil {
		return "", err
	}
	every := lower == "all" || lower == "list all" || lower == "ls all"
	switch {
	case lower == "list" || lower == "ls" || every:
		trees, counts := a.treesOf(r, r.sessionID(), every, math.MaxInt32)
		if len(trees) == 0 {
			return "No subagents are saved yet. They are saved when their reply ends.", nil
		}
		lines := []string{"Saved subagents, newest first:"}
		for i, tree := range trees {
			count := 0
			if i < len(counts) {
				count = int(counts[i])
			}
			lines = append(lines, fmt.Sprintf("%d. %s, %s, %s", i+1, cmp.Or(strs.Line(tree.GetLabel()), "Subagents"),
				strs.Count(count, "subagent"), tree.GetPath()))
		}
		return strings.Join(lines, "\n"), nil
	case strings.HasPrefix(lower, "load"):
		path := strings.TrimSpace(raw[len("load"):])
		if path == "" {
			return "", errors.New("Usage: /replay load <path>. /replay list names the saved files.")
		}
		tree, err := a.LoadTree(r.profileName(), path)
		if err != nil {
			return "", err
		}
		return strings.Join(treeLines("Saved subagents", tree), "\n"), nil
	}
	place := "1"
	if raw != "" && lower != "last" {
		if _, err := strconv.Atoi(raw); err != nil {
			return "", errors.New("Usage: /replay " + replayUsage + ". N counts replies back from the last.")
		}
		place = raw
	}
	tree, err := a.savedTree(ctx, r.profileName(), r.sessionID(), place)
	if err != nil {
		return "", err
	}
	return strings.Join(treeLines("Reply "+place, tree), "\n"), nil
}

// treeMetrics measures two saved fan-outs side by side.
func treeMetrics(baseline, candidate *agentv1.SpawnTree) []*agentv1.TreeMetric {
	a, b := spawnTotals(spawnForest(baseline.GetSubagents())), spawnTotals(spawnForest(candidate.GetSubagents()))
	metric := func(name, title string, x, y float64) *agentv1.TreeMetric {
		return &agentv1.TreeMetric{Name: name, Title: title, Baseline: x, Candidate: y, Change: y - x}
	}
	return []*agentv1.TreeMetric{
		metric("subagents", "Subagents", float64(a.descendants), float64(b.descendants)),
		metric("depth", "Depth", float64(a.depth), float64(b.depth)),
		metric("tool_calls", "Tool calls", float64(a.tools), float64(b.tools)),
		metric("seconds", "Time in seconds", treeTook(baseline).Seconds(), treeTook(candidate).Seconds()),
		metric("tokens", "Tokens", float64(a.tokens), float64(b.tokens)),
	}
}

// compared writes the comparison of two saved fan-outs as text: a line per measure with its change, then both fan-outs.
func compared(first, second string, baseline, candidate *agentv1.SpawnTree, metrics []*agentv1.TreeMetric) string {
	lines := []string{"Subagents of " + first + " and " + second + " compared:"}
	for _, m := range metrics {
		sign := "+"
		if m.GetChange() < 0 {
			sign = "-"
		}
		lines = append(lines, fmt.Sprintf("- %s: %s, then %s (%s%s)", m.GetTitle(), strconv.FormatFloat(m.GetBaseline(), 'f', -1, 64),
			strconv.FormatFloat(m.GetCandidate(), 'f', -1, 64), sign, strconv.FormatFloat(math.Abs(m.GetChange()), 'f', -1, 64)))
	}
	lines = append(append(append(lines, ""), treeLines(first, baseline)...), "")
	return strings.Join(append(lines, treeLines(second, candidate)...), "\n")
}

// ReplayDiff handles /replay-diff A B: it compares the subagents of replies A and B, each counted back from the last.
func (a *Agent) ReplayDiff(ctx context.Context, id, argument string) (string, error) {
	words := strings.Fields(argument)
	if len(words) != 2 {
		return "", errors.New("Usage: /replay-diff " + replayDiffUsage + ". Each is a reply's place, and 1 is the last reply.")
	}
	r, err := a.readRun(ctx, id)
	if err != nil {
		return "", err
	}
	response, err := a.compareTrees(ctx, r.profileName(), r.sessionID(), words[0], words[1])
	if err != nil {
		return "", err
	}
	return response.GetText(), nil
}

// compareTrees compares the saved fan-outs baseline and candidate of session id, each a path or a reply's place.
func (a *Agent) compareTrees(ctx context.Context, profile, id, baseline, candidate string) (*agentv1.CompareTreesResponse, error) {
	first, err := a.savedTree(ctx, profile, id, baseline)
	if err != nil {
		return nil, err
	}
	second, err := a.savedTree(ctx, profile, id, candidate)
	if err != nil {
		return nil, err
	}
	name := func(ref string) string {
		if _, err := strconv.Atoi(strings.TrimSpace(ref)); err == nil {
			return "reply " + strings.TrimSpace(ref)
		}
		return "the saved file " + strings.TrimSpace(ref)
	}
	metrics := treeMetrics(first, second)
	return &agentv1.CompareTreesResponse{Baseline: first, Candidate: second, Metrics: metrics,
		Text: compared(name(baseline), name(candidate), first, second, metrics)}, nil
}

// CompareTrees compares two saved spawn trees of a session, measure by measure, as /replay-diff does.
func (s *service) CompareTrees(ctx context.Context, request *agentv1.CompareTreesRequest) (*agentv1.CompareTreesResponse, error) {
	id, err := s.agent.scopedTip(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	return s.agent.compareTrees(ctx, request.GetProfile(), id, request.GetBaseline(), request.GetCandidate())
}
