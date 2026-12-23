package api

import (
	"context"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Subagent event bounds: the preview length, the tool results and file paths a completion lists, the characters kept from each tool
// result, and how many delegated child sessions are remembered while their runs are followed.
const (
	subagentPreview = 160
	subagentTail    = 8
	subagentFiles   = 40
	subagentTailLen = 600
	subagentKids    = 4096
)

// kid is a delegated child session a followed run reaches: the run session that delegated the chain and how deep the child sits in it.
type kid struct {
	root  string
	depth int
}

// Hooks forwards the start and end of subagents a run delegates to, at any depth, into that run's event stream, so a client following
// /v1/runs sees a delegated task begin and how it ended. Progress inside the subagent is left out of the stream.
func (a *API) Hooks(cfg *config.Config) []hooks.Hook {
	run := func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
		a.subagentEvent(ctx, cfg, event)
		return nil, nil
	}
	return []hooks.Hook{
		{Point: hooks.SubagentStart, Name: "api_run_subagent_start", Owner: Source, Run: run},
		{Point: hooks.SubagentStop, Name: "api_run_subagent_stop", Owner: Source, Run: run},
	}
}

// subagentEvent records a subagent lifecycle event on every started run of the session that delegated the chain. Free text such as the
// goal, summary and tool output may carry secrets, so it is masked before it reaches the stream.
func (a *API) subagentEvent(ctx context.Context, cfg *config.Config, event hooks.Event) {
	masked := func(text string) string { return redact.Text(cfg.Profile(), text, redact.Mode{Force: true}) }
	var name, parent, child string
	fields := map[string]any{}
	switch e := event.(type) {
	case hooks.SubagentStarted:
		name, parent, child = "subagent.start", strs.Deref(e.Parent), strs.Deref(e.ChildSession)
		goal := masked(e.Goal)
		fields["subagent_id"], fields["goal"], fields["preview"] = e.ChildAgent, goal, strs.Clip(strs.Line(goal), subagentPreview)
		batched(fields, e.Index, e.Count, e.Delegation)
		if e.ParentAgent != nil {
			fields["parent_id"] = *e.ParentAgent
		}
	case hooks.SubagentStopped:
		name, parent, child = "subagent.complete", strs.Deref(e.Parent), strs.Deref(e.ChildSession)
		summary := masked(strs.Deref(e.Summary))
		fields["subagent_id"], fields["goal"], fields["status"] = e.ChildAgent, masked(e.Goal), e.Status
		fields["tool_count"], fields["duration_seconds"] = len(e.Steps), math.Round(float64(e.Duration))/1000
		fields["preview"] = strs.Clip(strs.Line(summary), subagentPreview)
		batched(fields, e.Index, e.Count, e.Delegation)
		if e.Summary != nil {
			fields["summary"] = summary
		}
		if e.Failure != "" {
			fields["failure_reason"] = e.Failure
		}
		read, written := a.touched(cfg, e.Steps)
		fields["files_read"], fields["files_written"] = read, written
	default:
		return
	}
	if parent == "" {
		return
	}
	if child != "" {
		fields["child_session_id"] = child
	}
	a.mu.Lock()
	root, depth := parent, 1
	if known, ok := a.kids[parent]; ok {
		root, depth = known.root, known.depth+1
	}
	var following []*tracked
	for _, run := range a.live {
		run.mu.Lock()
		if run.profile == cfg.Profile() && run.session == root && run.recorded && !run.ended && run.status != runQueued {
			following = append(following, run)
		}
		run.mu.Unlock()
	}
	switch {
	case child == "":
	case name == "subagent.complete":
		delete(a.kids, child)
	case len(following) > 0 && len(a.kids) < subagentKids:
		a.kids[child] = kid{root: root, depth: depth}
	}
	a.mu.Unlock()
	if len(following) == 0 {
		return
	}
	fields["depth"] = depth
	if name == "subagent.complete" && child != "" {
		a.childFacts(ctx, cfg, child, fields, masked)
	}
	for _, run := range following {
		run.event(name, fields)
	}
}

// batched adds the subagent's place in its delegation batch when the batch is known.
func batched(fields map[string]any, index, count int, delegation string) {
	if count > 0 {
		fields["task_index"], fields["task_count"] = index, count
	}
	if delegation != "" {
		fields["delegation_id"] = delegation
	}
}

// childFacts adds what the child session spent and its last tool results to a subagent completion event.
func (a *API) childFacts(ctx context.Context, cfg *config.Config, child string, fields map[string]any, masked func(string) string) {
	store, err := a.runner.Store(cfg)
	if err != nil {
		return
	}
	if session, err := store.Get(ctx, child); err == nil {
		used := session.GetUsage()
		fields["input_tokens"] = used.GetInput() + used.GetCacheRead() + used.GetCacheWrite()
		fields["output_tokens"], fields["reasoning_tokens"], fields["api_calls"] = used.GetOutput(), used.GetReasoning(), used.GetApiCalls()
		if cost := max(used.GetActualCost(), used.GetEstimatedCost()); cost > 0 {
			fields["cost_usd"] = cost
		}
		if model := session.GetModel(); model != "" {
			fields["model"] = model
		}
	}
	messages, err := store.Messages(ctx, child, sessions.Model)
	if err != nil {
		return
	}
	named := map[string]string{}
	for _, message := range messages {
		for _, call := range message.GetToolCalls() {
			named[call.GetId()] = call.GetName()
		}
	}
	tail := []any{}
	for i := len(messages) - 1; i >= 0 && len(tail) < subagentTail; i-- {
		if message := messages[i]; message.GetRole() == sessionsv1.Role_ROLE_TOOL {
			tool := strs.Filled(message.GetToolName(), named[message.GetToolCallId()], "tool")
			tail = append(tail, map[string]any{"tool": tool, "preview": strs.Clip(masked(message.GetText()), subagentTailLen),
				"is_error": message.GetFailed()})
		}
	}
	slices.Reverse(tail)
	fields["output_tail"] = tail
}

// Tool argument keys whose targets name something other than a file the subagent read or wrote.
var notFiles = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"url": true, "urls": true, "endpoint": true, "cwd": true, "directory": true}
})

// touched lists the files a subagent's successful file tool calls read and wrote, from the targets its tool history kept.
func (a *API) touched(cfg *config.Config, steps []hooks.Step) (read, written []string) {
	read, written = []string{}, []string{}
	registry := a.registry()
	if registry == nil {
		return read, written
	}
	skipped := notFiles()
	for _, step := range steps {
		def, ok := registry.Def(step.Tool)
		if !ok || def.Paths == nil || step.Status != "ok" || def.Effect == tools.MayChange {
			continue
		}
		targets, _ := step.Input["targets"].(map[string]any)
		for key, value := range targets {
			if skipped[key] {
				continue
			}
			for _, path := range pathsOf(value) {
				if def.Effect == tools.Mutates {
					written = append(written, path)
				} else {
					read = append(read, path)
				}
			}
		}
	}
	slices.Sort(written)
	written = slices.Compact(written)
	slices.Sort(read)
	read = slices.Compact(read)
	return read[:min(len(read), subagentFiles)], written[:min(len(written), subagentFiles)]
}

// pathsOf returns the file paths a tool history target holds, skipping the marker that counts targets left out.
func pathsOf(value any) []string {
	var out []string
	switch v := value.(type) {
	case string:
		if v != "" && !strings.HasPrefix(v, "... ") {
			out = append(out, v)
		}
	case []any:
		for _, item := range v {
			out = append(out, pathsOf(item)...)
		}
	case []string:
		for _, item := range v {
			out = append(out, pathsOf(item)...)
		}
	}
	return out
}
