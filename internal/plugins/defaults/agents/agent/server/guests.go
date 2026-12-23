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

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/delegation"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Unanswerable is returned when a session cannot accept interactive clarification questions.
type Unanswerable string

func (u Unanswerable) Error() string { return string(u) }

// Ask prompts the user in an active session surface on behalf of an external caller such as an extension.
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
		return tools.Reply{}, Unanswerable("This session handles a single query and cannot answer questions.")
	case r.subagent() != nil:
		return tools.Reply{}, Unanswerable("This session belongs to a subagent and cannot answer questions.")
	case !a.approvals.Answerable(approvals.Context{Session: id, Config: settings, Source: surfaceOf(session), Finite: r.finite.Load(),
		Launched: r.launched.Load(), Started: started, Fork: forkContext(ctx)}):
		return tools.Reply{}, Unanswerable("This session runs unattended (for example, a scheduled job) and cannot answer questions.")
	}
	// This ensures the session's chat surface listens for out-of-turn questions.
	if a.chats != nil && a.chats.Host() != nil {
		a.chats.Host().Attend(r.profile, id)
	}
	r.mu.Lock()
	shown := len(r.watchers) > 0
	kinds := questionKinds(questions)
	answerable := shown && a.canAnswerLocked(r, kinds...)
	r.mu.Unlock()
	if !shown {
		return tools.Reply{}, Unanswerable("This session is not open in any window, chat app, or editor, so questions would not be visible.")
	}
	if !answerable {
		return tools.Reply{}, Unanswerable(undeliverableQuestionNotice(kinds))
	}
	return a.questioned(ctx, r, questions, from, 0)
}

// Tool invokes a tool inside a session environment bound by Bind for an external caller.
func (a *Agent) Tool(ctx context.Context, cfg *config.Config, id, cwd, from, name, args string) string {
	env, done, err := a.Bind(ctx, cfg, id, cwd, from)
	if err != nil {
		return tools.ErrorResult(err)
	}
	defer done()
	return a.tools.Invoke(ctx, &tools.Call{Name: name, RawArgs: args, SessionID: id, Env: env})
}

// Bind builds a tools.Env for an external caller in a session (or directory when id is empty) and returns a cleanup callback.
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
	env.Worked = a.worked(r, env.Cwd)
	if a.terminal != nil {
		env.Visible = func(host string) string { return a.terminal.Visible(settings, host) }
		env.Sandbox = a.terminal.Sandbox(settings, id, env.Cwd)
	}
	r.mu.Lock()
	started, asker, viewer := r.started, r.asker, r.viewer
	r.mu.Unlock()
	asking := approvals.Context{Session: id, Config: settings, Source: surfaceOf(session), Finite: r.finite.Load(), Launched: r.launched.Load(),
		Started: started, Asker: asker, Viewer: viewer, Viewing: func() bool { return a.viewed(r) }, Fork: forkContext(ctx)}
	env.Clarify = func(ctx context.Context, questions []tools.Question) (tools.Reply, error) {
		// Nobody answers a single query, so its question is never shown and the caller decides (finite.go).
		if r.finite.Load() {
			return finiteClarify(), nil
		}
		return a.questioned(ctx, r, questions, from, 0)
	}
	if !r.finite.Load() {
		// Deliver delayed notifications (such as background subagent results) as new session turns.
		env.Notify = func(notice tools.Notice) error { return a.deliver(r, notice, env.Author) }
	}
	if c := r.subagent(); c != nil {
		// Route subagent notifications and approval prompts through the parent session (turn.go).
		env.Platform, env.Peer, env.Delegated, env.Clarify, env.Notify = c.platform, c.peer, c.delegated(), nil, c.notice
		c.asks(&asking)
	}
	if _, route, err := a.current(r); err == nil {
		env.Aux = a.helpers(r, settings, route)
		asking.Aux = env.Aux
	}
	a.approvals.Bind(env, asking)
	return env, func() {
		// Defer tool cleanup when a turn is active so stateful tools (for example, browsers) remain open.
		r.mu.Lock()
		busy := r.busy
		r.mu.Unlock()
		if !busy {
			a.tools.Ended(env, id)
		}
	}, nil
}

// Spawning configures a background subagent launched by an external caller such as an extension.
type Spawning struct {
	Goal, Context string
	// Allowed toolsets from those offered to the session, or empty for all subagent-eligible toolsets.
	Toolsets []string
	// Provider and model overrides, or empty to use delegation defaults.
	Provider, Model string
	// Role ("leaf" or "orchestrator").
	Role string
	// Optional JSON Schema required for the final response.
	Schema map[string]any
	// If true, deliver the subagent result into the session, or otherwise keep it only for the caller.
	Report bool
}

// Spawned describes the status and result of a subagent launched by an external caller.
type Spawned struct {
	// Subagent identifiers, goal, role, and model.
	ID, Delegation, Session, Goal, Role, Model string
	// Current state: queued, running, completed, failed, error, timeout, or interrupted.
	State string
	// Active progress fields while running.
	Calls       int
	Tool, Doing string
	Started     time.Time
	// Completion fields once finished.
	Done          bool
	Summary       string
	Error         string
	APICalls      int
	Duration      float64
	Input, Output int64
	Cost          *float64
}

// spawned snapshots the current status of a running child subagent.
func (c *child) spawned() Spawned {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Spawned{ID: c.id, Delegation: c.delegation, Session: c.session(), Goal: strings.TrimSpace(c.goal), Role: c.role, Model: c.model,
		State: c.status, Calls: c.tools, Tool: c.tool, Doing: c.doing, Started: c.started}
}

// ErrNoSubagent is returned when a subagent ID was not started by the caller in the given session.
var ErrNoSubagent = errors.New("You did not start a subagent with that ID in this session.")

// Spawn starts a background subagent for an external caller subject to delegation guards, approvals, and budgets.
func (a *Agent) Spawn(ctx context.Context, cfg *config.Config, session, by, from string, s Spawning) (Spawned, error) {
	r, err := a.run(session)
	if err != nil {
		return Spawned{}, err
	}
	if r.subagent() != nil {
		return Spawned{}, errors.New("This session belongs to a subagent. Only top-level sessions can start subagents for an extension.")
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
		return Spawned{}, errors.New("Delegation rejected the subagent request.")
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
		return Spawned{}, errors.New("This session cannot receive background results (for example, in a scheduled job). Disable reporting to keep the result local.")
	}
	b.unit = cmp.Or(b.delegation, "deleg_"+strs.Random(4))
	if err := a.async.start(b); err != nil {
		release()
		return Spawned{}, fmt.Errorf("Cannot start another background subagent now: %s. Try again once one finishes.", err)
	}
	for _, c := range b.children {
		if c != nil {
			return c.spawned(), nil
		}
	}
	return Spawned{}, errors.New("Delegation did not start a subagent.")
}

// Subagent returns the current or completed state of a subagent started by `by` in `session` (including post-compaction continuations).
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
	// Match by conversation ID when the originating session was compacted into a continuation.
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

// spawned builds a Spawned summary for subagent id if it was started by caller `by` in this delegation record.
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

// Await waits until the subagent completes, ctx is cancelled, or the agent shuts down.
func (a *Agent) Await(ctx context.Context, session, by, id string) (Spawned, error) {
	for {
		// Subscribe before querying state so completions between check and select are not missed.
		changed := a.async.changes()
		s, err := a.Subagent(session, by, id)
		if err != nil || s.Done {
			return s, err
		}
		select {
		case <-ctx.Done():
			return s, nil
		case <-a.ctx.Done():
			return s, nil
		case <-changed:
		}
	}
}

// SteerSubagent sends guidance text to a running subagent for its next step.
func (a *Agent) SteerSubagent(session, by, id, text string) (bool, string) {
	if text = strings.TrimSpace(text); text == "" {
		return false, "Enter guidance text to send."
	}
	c := a.tree.find(id)
	if c == nil || c.by != by || c.parent.sessionID() != session {
		return false, "That subagent is not running in this session, or was started by another caller."
	}
	return a.steerOne(c.parent, c, text)
}

// StopSubagent interrupts a running subagent and returns whether it was still active.
func (a *Agent) StopSubagent(session, by, from, id string) bool {
	c := a.tree.find(id)
	if c == nil || c.by != by || c.parent.sessionID() != session {
		return false
	}
	return c.interrupt(strs.Capital(from) + " stopped subagent \"" + c.named() + "\".")
}
