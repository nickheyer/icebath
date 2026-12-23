package api

import (
	"cmp"
	"context"
	"net/http"
	"strings"

	apiconfig "github.com/lotekrelay/icebath/v2/internal/api/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// SSE event names emitted alongside standard chat completion chunks.
const (
	toolProgressEvent = "icebath.tool.progress"
	statusEvent       = "icebath.status"
	approvalEvent     = "approval.request"
)

// toolShown stores canonical display metadata for an SSE tool event.
type toolShown struct {
	title    string
	label    string
	emoji    string
	icon     string
	badge    string
	viewKind string
	viewHint string
	origin   string
	group    string
}

// toolIndex holds the registered tool definitions by name and the group title of each toolset, read once to label the calls of one
// message.
type toolIndex struct {
	defs   map[string]tools.Def
	groups map[string]string
}

// indexTools reads the registered tool definitions once, keeping the first definition of each name as the registry's lookup does, or
// returns nil when no tool registry is attached.
func (a *API) indexTools() *toolIndex {
	if a.tools == nil {
		return nil
	}
	defs := a.tools.Tools()
	byName := make(map[string]tools.Def, len(defs))
	for _, def := range defs {
		if _, taken := byName[def.Name]; !taken {
			byName[def.Name] = def
		}
	}
	return &toolIndex{defs: byName, groups: tools.Groups(defs)}
}

// shownTool derives display metadata for a tool call from the tool definitions in index and canonical display helpers.
func (a *API) shownTool(ctx context.Context, index *toolIndex, tool, arguments string) toolShown {
	out := toolShown{
		title: tool,
		label: tool,
		emoji: tools.IconSign(""),
		badge: tools.IconBadge(""),
	}
	if index == nil {
		return out
	}
	def, ok := index.defs[tool]
	if !ok {
		return out
	}
	said := lang.Of(ctx)
	title := safetext.CleanText(said.Copy("tool:"+def.Name+":title", def.Label()))
	if def.MCP != "" && def.Title == "" && def.Action != "" {
		title = safetext.CleanText(def.MCP) + " · " + safetext.CleanText(def.Action)
	}
	label := cmp.Or(safetext.CleanText(def.SubjectOf(arguments)), title)
	iconName := def.Icon
	origin := sessionsv1.ToolOrigin_TOOL_ORIGIN_BUILTIN
	switch {
	case def.MCP != "":
		origin = sessionsv1.ToolOrigin_TOOL_ORIGIN_MCP
		iconName = cmp.Or(iconName, tools.IconServer)
	case def.Extension != "":
		origin = sessionsv1.ToolOrigin_TOOL_ORIGIN_EXTENSION
	}
	group := def.Group
	if group == "" && def.Toolset != "" {
		group = index.groups[def.Toolset]
	}
	display := def.ProtoDisplay()
	return toolShown{
		title:    title,
		label:    label,
		emoji:    tools.IconSign(iconName),
		icon:     enumName(tools.IconProto(iconName).String(), "TOOL_ICON_"),
		badge:    tools.IconBadge(iconName),
		viewKind: enumName(display.GetViewKind().String(), "TOOL_VIEW_KIND_"),
		viewHint: display.GetViewHint(),
		origin:   enumName(origin.String(), "TOOL_ORIGIN_"),
		group:    safetext.CleanText(group),
	}
}

// shown returns the display title, subject label, and emoji for a tool call.
func (a *API) shown(tool, arguments string) (title, label, sign string) {
	info := a.shownTool(context.Background(), a.indexTools(), tool, arguments)
	return info.title, info.label, info.emoji
}

// toolProgress converts assistant tool calls and tool results into SSE progress payloads.
func (a *API) toolProgress(ctx context.Context, cfg *config.Config, step runner.Step) []map[string]any {
	message := step.Message
	if message == nil {
		return nil
	}
	var out []map[string]any
	switch message.GetRole() {
	case sessionsv1.Role_ROLE_ASSISTANT:
		if registry := a.registry(); registry != nil {
			message = registry.Show(cfg, message)
		}
		var index *toolIndex
		if len(message.GetToolCalls()) > 0 {
			index = a.indexTools()
		}
		for _, call := range message.GetToolCalls() {
			// Unwrap tool_search proxy calls to display the underlying tool.
			call = tools.Shown(call)
			arguments := cmp.Or(call.GetShown(), call.GetArguments())
			info := a.shownTool(ctx, index, call.GetName(), arguments)
			out = append(out, map[string]any{
				"tool":       call.GetName(),
				"title":      info.title,
				"label":      info.label,
				"emoji":      info.emoji,
				"icon":       info.icon,
				"badge":      info.badge,
				"view_kind":  info.viewKind,
				"view_hint":  info.viewHint,
				"origin":     info.origin,
				"group":      info.group,
				"toolCallId": call.GetId(),
				"status":     "running",
				"arguments":  arguments,
			})
		}
	case sessionsv1.Role_ROLE_TOOL:
		status := "completed"
		if message.GetFailed() {
			status = "failed"
		}
		out = append(out, map[string]any{"tool": message.GetToolName(), "toolCallId": message.GetToolCallId(), "status": status})
	}
	return out
}

// approvalsOf formats pending approval prompts for SSE payloads.
func approvalsOf(run string, waiting []runner.Approval) map[string]any {
	prompts := make([]any, 0, len(waiting))
	for _, approval := range waiting {
		choices := make([]any, 0, len(approval.Choices))
		for _, choice := range approval.Choices {
			choices = append(choices, map[string]any{"value": choice.Value, "label": choice.Label})
		}
		prompt := map[string]any{"id": approval.ID, "command": approval.Command, "reason": approval.Reason, "title": approval.Title,
			"choices": choices}
		if !approval.Deadline.IsZero() && approval.Deadline.Unix() > 0 {
			prompt["deadline"] = approval.Deadline.Unix()
		}
		prompts = append(prompts, prompt)
	}
	return map[string]any{"run_id": run, "approvals": prompts}
}

// chatStream streams chat completion deltas, reasoning, tool progress, and approvals until the turn finishes or the client disconnects.
func (a *API) chatStream(w http.ResponseWriter, r *http.Request, cfg *config.Config, ask asking, id, model string, created int64,
	headers map[string]string) error {
	ctx := r.Context()
	t, err := a.begin(ctx, cfg, ask)
	if err != nil {
		return err
	}
	out := events(w, headers)
	chunk := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
	}
	out.send("", chunk(map[string]any{"role": "assistant"}, nil))
	progress := cfg.GetBool(apiconfig.ToolProgress)
	wrote := false
	for {
		taken, over, err := t.steps.next(ctx, keepalive)
		if err != nil {
			// Stop the run if the client disconnects.
			t.stop()
			return nil
		}
		if over {
			break
		}
		if len(taken) == 0 && !out.beat() {
			t.stop()
			return nil
		}
		for _, step := range taken {
			switch {
			case step.Restart:
				// Notify the client that prior streamed content was discarded due to a retry.
				out.send(statusEvent, map[string]any{"status": "restarted"})
			case step.Delta != "":
				wrote = true
				out.send("", chunk(map[string]any{"content": step.Delta}, nil))
			case step.Reasoning != "":
				out.send("", chunk(map[string]any{"reasoning_content": step.Reasoning}, nil))
			case step.Prompted && len(step.Approvals) > 0:
				out.send(approvalEvent, approvalsOf(t.tracked.id, step.Approvals))
			case step.Progress != nil && progress:
				out.send(toolProgressEvent, map[string]any{"tool": step.Progress.Tool, "toolCallId": step.Progress.Call, "status": "running",
					"label": strs.Filled(step.Progress.Message, step.Progress.Tool)})
			case step.Notice != "":
				out.send(statusEvent, map[string]any{"status": "notice", "message": step.Notice})
			case step.Message != nil && progress:
				for _, tool := range a.toolProgress(ctx, cfg, step) {
					out.send(toolProgressEvent, tool)
				}
			}
		}
	}
	reply := t.reply()
	reason, completed := finished(reply)
	// Send the complete reply text if nothing was streamed incrementally.
	if text := a.inlined(cfg, reply.Text); !wrote && strings.TrimSpace(text) != "" {
		out.send("", chunk(map[string]any{"content": text}, nil))
	}
	last := chunk(map[string]any{}, reason)
	last["usage"] = chatUsage(t.used(context.WithoutCancel(ctx)))
	if !completed {
		if reply.Failure != "" {
			last["error"] = map[string]any{"message": reply.Failure, "type": "agent_error"}
		}
		last["icebath"] = extras(reply, reason, completed)
	}
	out.send("", last)
	out.send("", "[DONE]")
	return nil
}
