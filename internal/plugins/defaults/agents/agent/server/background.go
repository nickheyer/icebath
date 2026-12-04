package server

import (
	"cmp"
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	runs "github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Source of the sessions /bg starts
const backgroundSource = "background"

// Starts the prompt through the runner host in a session of its own on the same profile, model and folder, which works on it without
// anyone watching: it waits for a place under the profile's limit of runs, shows in Runs while it goes and can be stopped there. When it
// ends its answer, or why it did not finish, is noted in this session with the session to open for the rest
func (a *Agent) Background(ctx context.Context, id, prompt string) (string, error) {
	if prompt = strings.TrimSpace(prompt); prompt == "" {
		return "", connect.NewError(connect.CodeInvalidArgument, "Type what the background agent should do after /bg, such as /bg run the tests and fix what fails.")
	}
	if a.runner == nil {
		return "", connect.NewError(connect.CodeUnavailable, runs.ErrNoDriver.Error())
	}
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	store, err := a.store()
	if err != nil {
		return "", err
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return "", err
	}
	// The task runs on the session's own model, effort and speed, never on a fallback or a model picked for one reply
	route, effort := a.own(r)
	speed := a.ownSettings(r).GetString(agentconfig.ServiceTier)
	if route.Model == "" && route.Provider == "" {
		if _, _, err := a.route(r); err != nil {
			return "", err
		}
	}
	shown := steerPreview(prompt)
	request := runs.Request{Profile: r.profileName(), Source: backgroundSource, Origin: id, Parent: id, Title: "Background: " + steerPreview(prompt),
		Directory: session.GetDirectory(), Text: prompt, Model: route.Model, Provider: route.Provider, Effort: effort, Speed: speed, Unattended: true}
	// The task counts among those the session runs from before it is handed on, as it may end before the hand-over returns
	a.backgrounding(r, 1)
	_, err = a.runner.Dispatch(ctx, request, func(run *runs.Run) {
		a.backgrounded(run, id, shown)
		a.backgrounding(r, -1)
	})
	if err != nil {
		a.backgrounding(r, -1)
		return "", connect.NewError(connect.CodeFailedPrecondition, strs.Full(err.Error()))
	}
	return "Started a background task: “" + shown + "”. Its answer is noted here when it ends, and Runs shows it meanwhile.", nil
}

// Counts a background task of the session in or out, its windows told the count its status line says
func (a *Agent) backgrounding(r *run, by int) {
	r.mu.Lock()
	r.background = max(r.background+by, 0)
	r.mu.Unlock()
	a.changed(r)
}

// Notes in the session that started the background task what it answered, or why it did not finish, and the session to open for the rest
func (a *Agent) backgrounded(run *runs.Run, chat, shown string) {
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
	if reply.Session != "" {
		// The session is named by its title, its id only while it has none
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
