package api

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/spf13/cast"

	apiconfig "github.com/nickheyer/icebath/v2/internal/api/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// SSE event names emitted alongside standard chat completion chunks.
const (
	toolProgressEvent = "icebath.tool.progress"
	statusEvent       = "icebath.status"
	approvalEvent     = "approval.request"
)

// shown returns the display title, subject label, and icon for a tool call.
func (a *API) shown(tool, arguments string) (title, label, sign string) {
	title, label, sign = tool, tool, tools.Def{}.Sign()
	if a.tools == nil {
		return title, label, sign
	}
	def, ok := a.tools.Def(tool)
	if !ok {
		return title, label, sign
	}
	title, label, sign = def.Label(), def.Label(), def.Sign()
	var given map[string]any
	if def.Subject != "" && json.Unmarshal([]byte(arguments), &given) == nil {
		if subject := strs.Line(cast.ToString(given[def.Subject])); subject != "" {
			label = subject
		}
	}
	return title, label, sign
}

// toolProgress converts assistant tool calls and tool results into SSE progress payloads.
func (a *API) toolProgress(step runner.Step) []map[string]any {
	message := step.Message
	if message == nil {
		return nil
	}
	var out []map[string]any
	switch message.GetRole() {
	case sessionsv1.Role_ROLE_ASSISTANT:
		for _, call := range message.GetToolCalls() {
			// Unwrap tool_search proxy calls to display the underlying tool.
			call = tools.Shown(call)
			arguments := cmp.Or(call.GetShown(), call.GetArguments())
			title, label, sign := a.shown(call.GetName(), arguments)
			out = append(out, map[string]any{"tool": call.GetName(), "title": title, "label": label, "emoji": sign, "toolCallId": call.GetId(),
				"status": "running", "arguments": arguments})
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
				for _, tool := range a.toolProgress(step) {
					out.send(toolProgressEvent, tool)
				}
			}
		}
	}
	reply := t.run.Reply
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
