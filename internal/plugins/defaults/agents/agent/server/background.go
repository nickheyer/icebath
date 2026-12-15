package server

import (
	"cmp"
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	runs "github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// backgroundSource is the session source tag for /bg tasks.
const backgroundSource = "background"

// Background handles /bg by launching prompt as an unattended run on the same profile, model, and directory, delivering its result back to the session.
func (a *Agent) Background(ctx context.Context, id, prompt string) (string, error) {
	shown, _, err := a.startBackground(ctx, id, prompt)
	if err != nil {
		return "", err
	}
	return "Started a background task: “" + shown + "”. Its answer is noted here when it ends, and Runs shows it meanwhile.", nil
}

// startBackground launches prompt as a background task of session id and returns the prompt as shown and the task's run ID. The task
// runs on the session's own model, folder, settings and loaded skills, as the session's next turn would, in a session of its own.
func (a *Agent) startBackground(ctx context.Context, id, prompt string) (string, string, error) {
	if prompt = strings.TrimSpace(prompt); prompt == "" {
		return "", "", connect.NewError(connect.CodeInvalidArgument, "Type what the background agent should do after /bg, such as /bg run the tests and fix what fails.")
	}
	if a.runner == nil {
		return "", "", connect.NewError(connect.CodeUnavailable, runs.ErrNoDriver.Error())
	}
	r, err := a.run(id)
	if err != nil {
		return "", "", err
	}
	store, err := a.store()
	if err != nil {
		return "", "", err
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return "", "", err
	}
	// Run using the session's own model, effort, and speed rather than temporary overrides.
	route, effort := a.own(r)
	speed := a.ownSettings(r).GetString(agentconfig.ServiceTier)
	if route.Model == "" && route.Provider == "" {
		if _, _, err := a.route(r); err != nil {
			return "", "", err
		}
	}
	// The session's own settings (its launch choices and the baseline it started with) and loaded skills go with the task.
	settings, skills := r.frozen()
	shown := strs.Line(prompt)
	// Run the task under the requester's author identity so chat-triggered work stays within their chat permissions and cannot
	// relax session protections (drive.go).
	request := runs.Request{Profile: r.profileName(), Source: backgroundSource, Origin: id, Parent: id, Title: "Background: " + strs.Line(prompt),
		Directory: session.GetDirectory(), Text: prompt, Author: tools.AuthorOf(ctx), Asked: id, Model: route.Model, Provider: route.Provider,
		Effort: effort, Speed: speed, Unattended: true, Settings: settings, Skills: skills}
	// Counting before dispatch avoids missing tasks that finish before Dispatch returns, and refuses a task past the session's or
	// the profile's bound on side work (sides.go).
	if err := a.takeSide(r, sideBackground); err != nil {
		return "", "", err
	}
	run, err := a.runner.Dispatch(ctx, request, func(run *runs.Run) {
		a.backgrounded(run, id, prompt, shown)
		a.backgrounding(r, -1)
		// A session its last client left ends once its last background task finished (closes.go).
		a.settleRun(r)
	})
	if err != nil {
		a.backgrounding(r, -1)
		return "", "", connect.NewError(connect.CodeFailedPrecondition, strs.Full(err.Error()))
	}
	return shown, run.ID, nil
}

// requestSource returns the surface a session's model requests name. A /bg task runs for the session it came from, so its requests name
// that session's surface: a provider that keeps an account program to the owner's own terminal, desktop and command line sessions
// treats the task like the session that started it, and a task a chat app started stays a chat's.
func (a *Agent) requestSource(ctx context.Context, store sessions.Store, session *sessionsv1.Session) string {
	surface := surfaceOf(session)
	if session.GetSource() != backgroundSource || session.GetParentId() == "" {
		return surface
	}
	parent, err := store.Get(ctx, session.GetParentId())
	if err != nil {
		return surface
	}
	return cmp.Or(surfaceOf(parent), surface)
}

// backgrounding adjusts the session's active background task count and publishes a state update.
func (a *Agent) backgrounding(r *run, by int) {
	r.mu.Lock()
	r.background = max(r.background+by, 0)
	r.mu.Unlock()
	a.changed(r)
}

// backgrounded delivers the result or failure from /bg back to the originating session, and tells its watchers which task it was.
func (a *Agent) backgrounded(run *runs.Run, chat, prompt, shown string) {
	reply := run.Reply
	var text string
	switch {
	case reply.Waiting:
		text = "It stopped to ask a question while nobody was available. Open its session to answer and continue."
	case run.State == runs.Done:
		text = cmp.Or(strings.TrimSpace(reply.Text), "It ended without an answer.")
	default:
		text = strs.Full(cmp.Or(reply.Failure, "It was stopped."))
	}
	// The delivery below notes the result in the session; the side event lets a client match it to the task it started (sides.go).
	if r := a.here(chat); r != nil {
		a.sided(r, &agentv1.SideResult{TaskId: run.ID, Kind: sideBackground, Question: prompt, Text: text, SessionId: reply.Session,
			Failed: run.State != runs.Done || reply.Waiting}, "")
	}
	if reply.Session != "" {
		// The session title is preferred over its ID when available.
		name := reply.Session
		if store, err := a.store(); err == nil {
			if session, err := store.Get(a.ctx, reply.Session); err == nil && session.GetTitle() != "" {
				name = session.GetTitle()
			}
		}
		text += "\n\nOpen its session with /resume " + name + "."
	}
	cfg := a.runner.Settings(run.Profile)
	a.runner.Deliver(run, cfg, "session:"+chat, runs.Delivery{Title: "Background task “" + shown + "”", Text: text, Source: backgroundSource,
		Origin: chat, Session: reply.Session, Failure: run.State != runs.Done}, func(problems string) {
		if problems == "" {
			return
		}
		a.mu.Lock()
		r := a.runs[chat]
		a.mu.Unlock()
		if r != nil {
			a.tell(r, problems)
		}
	})
}
