package turns

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// maxTold is the character limit for tool arguments or results emitted to profile hooks, bounding per-event payload size.
const maxTold = 4000

// watch receives live runner steps, notifies the worker of prompt or session updates, and forwards activity events to hooks.
func (a *attempt) watch(step runner.Step) {
	if a.tally.Note(step) {
		a.runtime.budge()
	}
	if step.Prompted || step.Continued != "" {
		a.mu.Lock()
		if step.Prompted {
			a.prompts, a.prompted = slices.Clone(step.Approvals), true
		}
		a.mu.Unlock()
		select {
		case a.changed <- struct{}{}:
		default:
		}
	}
	if a.observed {
		a.mu.Lock()
		a.uses = slices.Compact(slices.Sorted(slices.Values(slices.Concat(a.uses, step.DataUse, step.Message.GetDataUse()))))
		a.mu.Unlock()
		a.told(step)
	}
}

// told emits hook events for deltas, reasoning, interim messages, tool calls, tool progress, prompts, questions, and notices.
func (a *attempt) told(step runner.Step) {
	if step.Delta != "" {
		a.tell("message.delta", step.Delta, "")
	}
	if step.Reasoning != "" {
		a.tell("reasoning.delta", step.Reasoning, "")
	}
	if said := step.Message; said != nil {
		switch said.GetRole() {
		case sessionsv1.Role_ROLE_ASSISTANT:
			if text := strings.TrimSpace(said.GetText()); text != "" && len(said.GetToolCalls()) > 0 {
				a.tell("message.interim", text, "")
			}
			for _, call := range said.GetToolCalls() {
				a.tell("tool.started", strs.Clip(cmp.Or(call.GetShown(), call.GetArguments()), maxTold), call.GetName())
			}
		case sessionsv1.Role_ROLE_TOOL:
			a.tell("tool.completed", strs.Clip(said.GetText(), maxTold), said.GetToolName())
		}
	}
	if step.Progress != nil {
		a.tell("tool.progress", step.Progress.Message, step.Progress.Tool)
	}
	if step.Prompted && len(step.Approvals) > 0 {
		a.open(step.Approvals[0].ID, strs.Filled(step.Approvals[0].Command, step.Approvals[0].Title, step.Approvals[0].Reason))
	}
	if step.Asked && step.Questions != nil && len(step.Questions.Questions) > 0 {
		asked := make([]string, 0, len(step.Questions.Questions))
		for _, question := range step.Questions.Questions {
			asked = append(asked, strs.Line(question.Text))
		}
		a.open(step.Questions.ID, strings.Join(asked, "\n"))
	}
	if step.Notice != "" {
		a.tell("turn.notice", step.Notice, "")
	}
}

// open emits a request.opened hook event once per prompt ID.
func (a *attempt) open(id, text string) {
	a.mu.Lock()
	again := a.opened == id
	a.opened = id
	a.mu.Unlock()
	if !again {
		a.tell("request.opened", text, "")
	}
}

// tell dispatches a sequential RoomActivity hook event if hooks are subscribed.
func (a *attempt) tell(kind, text, tool string) {
	if !a.observed {
		return
	}
	a.mu.Lock()
	a.seq++
	seq, uses := a.seq, slices.Clone(a.uses)
	a.mu.Unlock()
	a.runtime.fire.Stream(context.Background(), a.settings, hooks.RoomActivity{Room: a.task.Room, Thread: a.task.Thread,
		Member: a.member.ID, Turn: a.task.Turn, Task: a.task.Task, Generation: a.try.Generation, Kind: kind, Seq: seq, Text: text,
		Tool: tool, DataUse: uses})
}

// choices filters prompt options to once and deny, defaulting to both if neither is present.
func choices(prompt runner.Approval) []string {
	var out []string
	for _, choice := range prompt.Choices {
		if choice.Value == approvals.Once || choice.Value == approvals.Deny {
			out = append(out, choice.Value)
		}
	}
	if len(out) == 0 {
		return []string{approvals.Once, approvals.Deny}
	}
	return out
}

// asks syncs active session approval prompts to the room and resolves prompts answered in the room while member authorization permits.
func (w *worker) asks(ctx context.Context, a *attempt) {
	r := w.runtime
	a.mu.Lock()
	prompts, changed := a.prompts, a.prompted
	a.prompted = false
	a.mu.Unlock()
	if changed && !w.shown(ctx, a, prompts) {
		// Retry writing the prompt update on the next poll.
		a.mu.Lock()
		a.prompted = true
		a.mu.Unlock()
	}
	if a.asked == "" || w.lost {
		return
	}
	waiting, err := r.store.Waiting(ctx, a.found.ID)
	if err != nil {
		if !w.fenced(err) {
			r.troubled(ctx, err, "Failed to read pending room approvals")
		}
		return
	}
	for _, ask := range waiting {
		if ask.Member != a.member.ID || ask.Task != a.task.Task || ask.Generation != a.try.Generation || ask.Request != a.asked ||
			ask.Choice == "" {
			continue
		}
		if !w.approves(ctx, a, ask) {
			return
		}
		r.gate.Resolve(ask.Session, approvals.Answer{ID: ask.Request, Choice: ask.Choice})
		if !w.took(ctx, ask) {
			return
		}
		a.asked = ""
	}
}

// approves verifies that the room's member guard still authorizes the member to accept an approval answer.
func (w *worker) approves(ctx context.Context, a *attempt, ask room.Ask) bool {
	r := w.runtime
	_, allowed, err := r.allowed(ctx, a.found, a.member, nil, 0, guardApprove)
	switch {
	case err != nil:
		if !w.fenced(err) {
			r.troubled(ctx, err, "Failed to check member authorization for approval answer")
		}
		return false
	case !allowed:
		if a.withheld != ask.Request {
			a.withheld = ask.Request
			log.Warn().Str("room", a.found.ID).Str("member", a.member.ID).Str("task", a.task.Task).Str("approval", ask.Request).
				Msg("Member no longer authorized to accept approval answer; keeping answer pending in room")
		}
		return false
	}
	return true
}

// shown updates the room's displayed approval prompt for the running attempt, returning false on write failure.
func (w *worker) shown(ctx context.Context, a *attempt, prompts []runner.Approval) bool {
	if len(prompts) == 0 {
		if a.asked == "" || w.took(ctx, a.ask(runner.Approval{ID: a.asked})) {
			a.asked = ""
			return true
		}
		return false
	}
	if prompts[0].ID == a.asked {
		return true
	}
	err := w.runtime.store.Wait(ctx, a.ask(prompts[0]))
	switch {
	case err == nil:
		a.asked = prompts[0].ID
	// Stopping tasks no longer display prompts.
	case errors.Is(err, room.ErrStaleTask) || w.fenced(err):
	default:
		w.runtime.troubled(ctx, err, "Failed to record room approval prompt")
		return false
	}
	return true
}

// ask converts a runner approval prompt into a room.Ask record.
func (a *attempt) ask(prompt runner.Approval) room.Ask {
	// Normalize unset or epoch-zero deadlines to time.Time{}.
	until := prompt.Deadline
	if until.Unix() <= 0 {
		until = time.Time{}
	}
	return room.Ask{Room: a.found.ID, Member: a.member.ID, Task: a.task.Task, Generation: a.try.Generation, Session: cmp.Or(a.session(),
		a.elsewhere),
		Request: prompt.ID, Command: prompt.Command, Reason: prompt.Reason, Title: prompt.Title, Choices: choices(prompt), Deadline: until}
}

// took removes an answered or cleared approval prompt from the room store, returning false on failure.
func (w *worker) took(ctx context.Context, ask room.Ask) bool {
	err := w.runtime.store.Unwait(ctx, ask)
	if err != nil && !w.fenced(err) {
		w.runtime.troubled(ctx, err, "Failed to clear room approval prompt")
	}
	return err == nil
}
