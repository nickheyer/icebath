package api

import (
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

// Names of the events a stream carries beside the pieces of the reply
const (
	toolProgressEvent = "icebath.tool.progress"
	statusEvent       = "icebath.status"
	approvalEvent     = "approval.request"
)

// Most characters of what a call works on that a program is told
const subjectLimit = 120

// What a program shows of a call of a tool: the name people know the tool by, what the call works on where the tool says which of its
// arguments names that, otherwise the name again, and a sign for the kind of tool it is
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
			label = strs.Clip(subject, subjectLimit)
		}
	}
	return title, label, sign
}

// What a stream tells of a tool the agent starts or ends, none for a step that is neither
func (a *API) toolProgress(step runner.Step) []map[string]any {
	message := step.Message
	if message == nil {
		return nil
	}
	var out []map[string]any
	switch message.GetRole() {
	case sessionsv1.Role_ROLE_ASSISTANT:
		for _, call := range message.GetToolCalls() {
			// A call through tool search shows as a call of the tool it runs
			call = tools.Shown(call)
			title, label, sign := a.shown(call.GetName(), call.GetArguments())
			out = append(out, map[string]any{"tool": call.GetName(), "title": title, "label": label, "emoji": sign, "toolCallId": call.GetId(),
				"status": "running", "arguments": call.GetArguments()})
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

// The approval prompts waiting, as a program is told them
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

// Answers a request of chat completions as the agent writes: each piece of the reply as it comes, what the agent does besides writing
// where the profile tells that, and at the end how the reply ended and what it used. The reply stops when the program stops listening
func (a *API) chatStream(w http.ResponseWriter, r *http.Request, cfg *config.Config, ask asking, id, model string, created int64,
	headers map[string]string, conversation string) error {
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
			// The program is gone, so nobody reads what the agent would write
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
				// What streamed so far was dropped: a program that shows the stream is told, as it can't take text back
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
	a.moved(cfg, conversation, reply.Session)
	reason, completed := finished(reply)
	// A reply that never streamed is sent whole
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
