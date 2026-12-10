package turns

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/runner"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// maxTold is the character limit for a tool call's arguments or result in one event the hooks hear, a cut ending in "...". It bounds what is
// piped to every hook process for each event, and the member's session keeps the full call
const maxTold = 4000

// Told each thing the session of the run does, from what drives the run, so it returns at once: prompts that changed and a session
// the run goes on in are kept for the worker of the room, which is woken for them, and the hooks hear what the member does
func (a *attempt) watch(step runner.Step) {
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

// Tells the hooks of the member's profile what the step is of what a member does: the text and the reasoning its reply grows by, what
// it says between its steps, each tool it calls, how far one got and what it gave back, an approval or a question it stops for, and
// what its session tells beside the reply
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

// Tells the hooks that the member stopped for the user, once for each prompt
func (a *attempt) open(id, text string) {
	a.mu.Lock()
	again := a.opened == id
	a.opened = id
	a.mu.Unlock()
	if !again {
		a.tell("request.opened", text, "")
	}
}

// Queues one event of what the member does for the hooks of its profile, counted from 1 within the try. Nothing when none listens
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

// Answers a room offers for an approval: once and deny, of those the prompt takes, both when it names neither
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

// Takes the approvals of a running try to the room and their answers back: the oldest prompt its session waits on is what the room
// shows, in place of the one before, nothing once it waits on none. And an answer given in the room, from whichever icebath, is given
// to the session that asked, here where it runs, and the prompt let go, while the member check of the room lets the member take it: an
// answer the check keeps, or that it could not be run for, waits in the room for the next look
func (w *worker) asks(ctx context.Context, a *attempt) {
	r := w.runtime
	a.mu.Lock()
	prompts, changed := a.prompts, a.prompted
	a.prompted = false
	a.mu.Unlock()
	if changed && !w.shown(ctx, a, prompts) {
		// What could not be written is written at the next look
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
			r.troubled(ctx, err, "The approvals a room waits on could not be read")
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

// Whether the member check of the room lets the member of the try take the answer the room holds for its approval. A member the check
// refuses keeps the answer waiting in the room, which is logged once for the approval, and so does a check that could not run
func (w *worker) approves(ctx context.Context, a *attempt, ask room.Ask) bool {
	r := w.runtime
	_, allowed, err := r.allowed(ctx, a.found, a.member, nil, 0, guardApprove)
	switch {
	case err != nil:
		if !w.fenced(err) {
			r.troubled(ctx, err, "The room could not check that a member may take the answer to its approval")
		}
		return false
	case !allowed:
		if a.withheld != ask.Request {
			a.withheld = ask.Request
			log.Warn().Str("room", a.found.ID).Str("member", a.member.ID).Str("task", a.task.Task).Str("approval", ask.Request).
				Msg("The room no longer lets a member take the answer to its approval, so the answer waits in the room")
		}
		return false
	}
	return true
}

// Has the room show what the try waits on now. false when that could not be written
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
	// A try that is being stopped shows no prompt any more
	case errors.Is(err, room.ErrStaleTask) || w.fenced(err):
	default:
		w.runtime.troubled(ctx, err, "An approval a member of a room asks for could not be shown in the room")
		return false
	}
	return true
}

// The prompt as the room keeps it for the try
func (a *attempt) ask(prompt runner.Approval) room.Ask {
	// A prompt that names no time to stop waiting at comes with the start of the count of times, which is none
	until := prompt.Deadline
	if until.Unix() <= 0 {
		until = time.Time{}
	}
	return room.Ask{Room: a.found.ID, Member: a.member.ID, Task: a.task.Task, Generation: a.try.Generation, Session: cmp.Or(a.session(),
		a.elsewhere),
		Request: prompt.ID, Command: prompt.Command, Reason: prompt.Reason, Title: prompt.Title, Choices: choices(prompt), Deadline: until}
}

// Lets go of the prompt in the room, as long as the reply of its member still waits on it for this try. false when that failed
func (w *worker) took(ctx context.Context, ask room.Ask) bool {
	err := w.runtime.store.Unwait(ctx, ask)
	if err != nil && !w.fenced(err) {
		w.runtime.troubled(ctx, err, "A room approval could not be released")
	}
	return err == nil
}
