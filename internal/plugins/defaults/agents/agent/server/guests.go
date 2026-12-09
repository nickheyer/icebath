package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/delegation"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Why nobody can answer questions in a session, a whole sentence a user reads
type Unanswerable string

func (u Unanswerable) Error() string { return string(u) }

// Asks the user of the session questions another than the agent puts, such as an extension, as the clarify tool asks them and shown as
// asked by from (the extension Foo) wherever the session is shown: the app, the chat app it talks to, an editor, a run of the HTTP API.
// Questions the session waits on already are answered first, the wait counting against the context. Refused with an Unanswerable where
// nobody can answer: a run of one query, a scheduled job or another run nobody attends, a subagent's session, a session nothing shows
func (a *Agent) Ask(ctx context.Context, id, from string, questions []tools.Question) (tools.Reply, error) {
	store, err := a.store()
	if err != nil {
		return tools.Reply{}, err
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return tools.Reply{}, err
	}
	r, err := a.runOf(store, session)
	if err != nil {
		return tools.Reply{}, err
	}
	settings := a.settings(r)
	r.mu.Lock()
	started := r.started
	r.mu.Unlock()
	switch {
	case r.oneshot:
		return tools.Reply{}, Unanswerable("The session runs one query and ends, so nobody answers questions in it.")
	case r.subagent() != nil:
		return tools.Reply{}, Unanswerable("The session belongs to a subagent, and questions can't be answered in a subagent session.")
	case !a.approvals.Answerable(approvals.Context{Session: id, Config: settings, Source: surfaceOf(session), Finite: r.finite.Load(),
		Started: started, Fork: forkContext(ctx)}):
		return tools.Reply{}, Unanswerable("The session runs with nobody to answer it, such as a scheduled job, so nobody answers questions in it.")
	}
	// The chat app the session talks to follows it, so the questions reach it outside a reply too
	if a.chats != nil && a.chats.Host() != nil {
		a.chats.Host().Attend(r.profile, id)
	}
	r.mu.Lock()
	shown := len(r.watchers) > 0
	r.mu.Unlock()
	if !shown {
		return tools.Reply{}, Unanswerable("The session is not open in any window, chat app or editor, so the questions would not be seen.")
	}
	return a.questioned(ctx, r, questions, from, 0)
}

// Runs a tool for a session of the profile as the agent's own call would run in it, for another than the agent, such as an extension, in
// the environment Bind gives
func (a *Agent) Tool(ctx context.Context, cfg *config.Config, id, cwd, from, name, args string) string {
	env, done, err := a.Bind(ctx, cfg, id, cwd, from)
	if err != nil {
		return tools.ErrorResult(err)
	}
	defer done()
	return a.tools.Invoke(ctx, &tools.Call{Name: name, RawArgs: args, SessionID: id, Env: env})
}

// Environment of a tool another than the agent runs in a session of the profile, such as an extension, as the agent's own call gets it
// there: the session's folder unless one is named, its approvals and rules deciding what the tool may do and asking the user where they
// would, its questions shown as asked by from, its helper models. With no session, the folder named under the settings given, where nobody
// is asked, so what would be asked is refused. Its second answer lets go of what the tools kept for the run, left to the reply of the
// session where one runs
func (a *Agent) Bind(ctx context.Context, cfg *config.Config, id, cwd, from string) (*tools.Env, func(), error) {
	if strings.TrimSpace(id) == "" {
		env := &tools.Env{Cwd: cwd, Config: cfg}
		a.approvals.Bind(env, approvals.Context{Config: cfg, Fork: forkContext(ctx)})
		return env, func() { a.tools.Ended(env, "") }, nil
	}
	store, err := a.store()
	if err != nil {
		return nil, nil, err
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	r, err := a.runOf(store, session)
	if err != nil {
		return nil, nil, err
	}
	settings := a.settings(r)
	env := &tools.Env{Cwd: cmp.Or(cwd, session.GetDirectory()), Config: settings, OneShot: r.oneshot, Client: r.shell(),
		Platform: platformOf(session), Peer: session.GetPeer()}
	if a.terminal != nil {
		env.Visible = func(host string) string { return a.terminal.Visible(settings, host) }
	}
	r.mu.Lock()
	started, asker, viewer := r.started, r.asker, r.viewer
	r.mu.Unlock()
	asking := approvals.Context{Session: id, Config: settings, Source: surfaceOf(session), Finite: r.finite.Load(), Started: started,
		Asker: asker, Viewer: viewer, Viewing: r.viewed, Fork: forkContext(ctx)}
	env.Clarify = func(ctx context.Context, questions []tools.Question) (tools.Reply, error) {
		return a.questioned(ctx, r, questions, from, 0)
	}
	if !r.finite.Load() {
		// What ends later, such as a subagent in the background, reaches the session as a turn of its own
		env.Notify = func(notice tools.Notice) error { return a.deliver(r, notice) }
	}
	if c := r.subagent(); c != nil {
		// A subagent's session answers what it would ask as the subagent's own calls are answered: a background subagent holding a lease on
		// the session that delegated asks in that session's windows and chats, any other answers by the delegation settings, and nobody is
		// asked in the subagent's own session. It asks as the session at the top of its tree runs: on its surface, and as a run of one query
		// when that session is one
		env.Platform, env.Delegated, env.Clarify = c.platform, c.delegated(), nil
		asking.Source, asking.Finite = c.platform, c.root().finite.Load()
		asking.Started, asking.Asker = c.origin.now()
		if !c.approve && c.lease != nil {
			asking.Session, asking.Lease = c.owner, c.lease
		} else {
			asking.Answer = c.answer
		}
	}
	if _, route, err := a.current(r); err == nil {
		env.Aux = a.helpers(r, settings, route)
		asking.Aux = env.Aux
	}
	a.approvals.Bind(env, asking)
	return env, func() {
		// A reply of the session that runs lets go of what the tools keep for the session as it ends, so what it works with, such as its
		// browser, is not closed under it
		r.mu.Lock()
		busy := r.busy
		r.mu.Unlock()
		if !busy {
			a.tools.Ended(env, id)
		}
	}, nil
}

// What another than the agent, such as an extension, asks of a subagent it starts in a session
type Spawning struct {
	Goal, Context string
	// Toolsets it may use, of those the session is offered. Every one a subagent may use for none
	Toolsets []string
	// Provider of the profile and model it runs on, the delegation's own placement for neither
	Provider, Model string
	// leaf, or orchestrator to start subagents of its own where the settings allow
	Role string
	// JSON Schema its final answer must satisfy, nil for free text
	Schema map[string]any
	// Its result goes into the session too, as the agent's own background subagents' results do, so the agent goes on from it. To the one
	// who started it alone otherwise
	Report bool
}

// A subagent another than the agent started, as it stands
type Spawned struct {
	// Its id, the delegation it is of, its own session while it runs, its goal, role and model
	ID, Delegation, Session, Goal, Role, Model string
	// queued, running, completed, failed, error, timeout or interrupted
	State string
	// Tool calls it started, the one it runs now and what it does, while it runs
	Calls       int
	Tool, Doing string
	Started     time.Time
	// It ended, and what it came to: its own final report or why it failed, its model calls, seconds, tokens and dollars
	Done          bool
	Summary       string
	Error         string
	APICalls      int
	Duration      float64
	Input, Output int64
	Cost          *float64
}

// A subagent of the session another than the agent started, as it stands now
func (c *child) spawned() Spawned {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Spawned{ID: c.id, Delegation: c.delegation, Session: c.session(), Goal: strings.TrimSpace(c.goal), Role: c.role, Model: c.model,
		State: c.status, Calls: c.tools, Tool: c.tool, Doing: c.doing, Started: c.started}
}

// ErrNoSubagent refuses a subagent id that the caller did not start in the session.
var ErrNoSubagent = errors.New("You did not start a subagent with that id in this session.")

// Starts a subagent for a session of the profile on behalf of by (the extension foo), its questions and approvals shown as from's, through
// the delegation's own door: its pause, depth and budget, the placement of its route on the profile's providers, the session's approvals
// and rules, never a tool the session is not offered. It runs in the background: its result goes into the session too when Report asks,
// and stays with the one who started it in any case, which Subagent and Await read. Refused in the delegation's words
func (a *Agent) Spawn(ctx context.Context, cfg *config.Config, session, by, from string, s Spawning) (Spawned, error) {
	r, err := a.run(session)
	if err != nil {
		return Spawned{}, err
	}
	if r.subagent() != nil {
		return Spawned{}, errors.New("The session belongs to a subagent, and only a top-level session's agent can start subagents for an extension.")
	}
	env, done, err := a.Bind(ctx, cfg, session, "", from)
	if err != nil {
		return Spawned{}, err
	}
	defer done()
	task := map[string]any{"goal": s.Goal, "context": s.Context}
	if len(s.Toolsets) > 0 {
		toolsets := make([]any, len(s.Toolsets))
		for i, name := range s.Toolsets {
			toolsets[i] = name
		}
		task["toolsets"] = toolsets
	}
	if s.Schema != nil {
		task["output_schema"] = s.Schema
	}
	var route *delegation.Route
	if s.Provider != "" || s.Model != "" {
		route = &delegation.Route{Provider: s.Provider, Model: s.Model}
	}
	call := &tools.Call{Name: "delegate_task", SessionID: session, Env: env, Args: map[string]any{"tasks": []any{task}, "role": s.Role}}
	b, refusal := a.prepared(ctx, r, call, delegating{route: route, background: true, by: by, quiet: !s.Report})
	if b == nil {
		var said map[string]any
		if json.Unmarshal([]byte(refusal), &said) == nil {
			if reason, _ := said["error"].(string); reason != "" {
				return Spawned{}, errors.New(strs.Full(reason))
			}
		}
		return Spawned{}, errors.New("The delegation refused the subagent.")
	}
	release := func() {
		for _, c := range b.children {
			if c != nil {
				c.cleanup()
			}
		}
	}
	if !a.laterResults(b) {
		release()
		return Spawned{}, errors.New("The session can't receive a later result, for example in a scheduled job, so keep the result to " +
			"yourself by not asking it to report.")
	}
	b.unit = cmp.Or(b.delegation, "deleg_"+strs.Random(4))
	if err := a.async.start(b); err != nil {
		release()
		return Spawned{}, fmt.Errorf("No more subagents start in the background now: %s. Try again once one ended.", err)
	}
	for _, c := range b.children {
		if c != nil {
			return c.spawned(), nil
		}
	}
	return Spawned{}, errors.New("The delegation did not start a subagent.")
}

// Subagent returns the subagent that by started in the session, with its current state: running, or ended with the result from its
// delegation's record. The record is found in the ledger, and after the delegation owes its session nothing, in the session's records in
// the store, for as long as the session exists. A session that continued the starting session after a compression finds it too.
func (a *Agent) Subagent(session, by, id string) (Spawned, error) {
	if c := a.tree.find(id); c != nil {
		if c.by != by || c.parent.sessionID() != session {
			return Spawned{}, ErrNoSubagent
		}
		return c.spawned(), nil
	}
	records := a.async.read()
	for _, kept := range records {
		if kept.Session == session {
			if out, ok := kept.spawned(by, id); ok {
				return out, nil
			}
		}
	}
	// A session that continued the starting session after a compression has another id, so the conversation is matched next
	if store, err := a.store(); err == nil {
		if read, err := store.Get(a.ctx, session); err == nil && read.GetConversationId() != "" {
			for _, kept := range records {
				if kept.Session != session && kept.Conversation == read.GetConversationId() {
					if out, ok := kept.spawned(by, id); ok {
						return out, nil
					}
				}
			}
		}
	}
	for _, kept := range a.async.kept(a.ctx, []string{session}, by, false) {
		if out, ok := kept.spawned(by, id); ok {
			return out, nil
		}
	}
	return Spawned{}, ErrNoSubagent
}

// spawned returns the subagent with the id that by started in the record's delegation, with its result when it ended. It returns false
// when the delegation did not start that subagent for by.
func (r *record) spawned(by, id string) (Spawned, bool) {
	at := slices.Index(r.Subagents, id)
	if r.By != by || at < 0 || at >= len(r.Goals) || at >= len(r.Indexes) {
		return Spawned{}, false
	}
	out := Spawned{ID: id, Delegation: r.ID, Goal: r.Goals[at], Role: r.Role, Model: r.Model, State: r.State, Started: r.Dispatched}
	for _, e := range r.Results {
		if e.TaskIndex != r.Indexes[at] {
			continue
		}
		out.Done, out.State, out.Error, out.APICalls, out.Duration, out.Cost = true, e.Status, e.Error, e.APICalls, e.Duration, e.Cost
		out.Model = cmp.Or(e.Model, out.Model)
		if e.Summary != nil {
			out.Summary = cmp.Or(e.forced, *e.Summary)
		}
		if e.Tokens != nil {
			out.Input, out.Output = e.Tokens.Input, e.Tokens.Output
		}
	}
	return out, true
}

// Waits until the subagent by started in the session ended or the context did, then gives it as it stands
func (a *Agent) Await(ctx context.Context, session, by, id string) (Spawned, error) {
	for {
		s, err := a.Subagent(session, by, id)
		if err != nil || s.Done {
			return s, err
		}
		select {
		case <-ctx.Done():
			return s, nil
		case <-time.After(subagentWait):
		}
	}
}

// How often a wait for a subagent looks whether it ended
const subagentWait = 500 * time.Millisecond

// Sends guidance to the subagent by started in the session, which it reads at its next step. Why it was not taken when it was not
func (a *Agent) SteerSubagent(session, by, id, text string) (bool, string) {
	if text = strings.TrimSpace(text); text == "" {
		return false, "Write the guidance to send first."
	}
	c := a.tree.find(id)
	if c == nil || c.by != by || c.parent.sessionID() != session {
		return false, "That subagent is not running in this session, or another started it."
	}
	return a.steerOne(c.parent, c, text)
}

// Stops the subagent by started in the session, what it did so far kept as its result. Whether it still ran
func (a *Agent) StopSubagent(session, by, from, id string) bool {
	c := a.tree.find(id)
	if c == nil || c.by != by || c.parent.sessionID() != session {
		return false
	}
	return c.interrupt(strs.Capital(from) + " stopped subagent “" + c.named() + "”.")
}
