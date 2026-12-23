package server

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// cleanupTrigger identifies pre-reply background cleanup compactions in telemetry and hooks.
const cleanupTrigger = "cleanup"

// SessionLength reports the session's message count, token estimate, context window, active engine availability, and whether compaction is enabled.
func (c Chats) Length(ctx context.Context, session string) (gateway.Length, error) {
	a := c.Agent
	r, err := a.run(session)
	if err != nil {
		return gateway.Length{}, err
	}
	store, err := a.store()
	if err != nil {
		return gateway.Length{}, err
	}
	history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
	if err != nil {
		return gateway.Length{}, err
	}
	settings := a.settings(r)
	out := gateway.Length{Messages: len(history)}
	r.mu.Lock()
	out.Busy = r.busy || len(r.queue) > 0 || r.cx.running
	r.mu.Unlock()
	out.Tokens, _ = a.occupancy(ctx, r, history)
	if _, route, err := a.current(r); err == nil {
		out.Window = a.window(ctx, settings, route)
		out.Shortens = settings.GetBool(contextsconfig.Enabled) && a.contexts != nil && !a.transports.Holds(route)
	}
	return out, nil
}

// TidySession summarizes older messages in the background under the session compression lock and delivers the result to reply.
// Returns nil without sending if the agent is shutting down.
func (c Chats) Tidy(_ context.Context, session string, limits gateway.Limits) (<-chan gateway.Tidied, error) {
	a := c.Agent
	r, err := a.run(session)
	if err != nil {
		return nil, err
	}
	done := make(chan gateway.Tidied, 1)
	if !a.aside(func() { done <- a.tidy(r, limits) }) {
		return nil, nil
	}
	return done, nil
}

// runCleanup compacts the session using a dedicated engine under the session compression lock, preserving messages appended during compaction.
func (a *Agent) tidy(r *run, limits gateway.Limits) gateway.Tidied {
	ctx := a.ctx
	settings := a.settings(r)
	instance, route, err := a.current(r)
	if err != nil {
		return gateway.Tidied{Failure: err.Error()}
	}
	if a.contexts == nil || a.transports.Holds(route) {
		return gateway.Tidied{}
	}
	kind, _ := a.contexts.Selected(settings)
	if kind.New == nil {
		return gateway.Tidied{}
	}
	env := a.contextEnv(ctx, r, settings, instance, route, a.helpers(r, settings, route))
	engine := kind.New()
	engine.Bind(env)
	engine.Start(env)
	defer engine.End(nil)
	done, err := a.compress(ctx, r, settings, env, engine, compressing{trigger: cleanupTrigger, tokens: limits.Tokens, beside: true,
		idle: limits.Idle, ceiling: limits.Ceiling, reported: true})
	out := gateway.Tidied{Stored: done.stored, Messages: len(done.before), Left: len(done.after), Tokens: limits.Tokens, Remaining: limits.Tokens}
	switch {
	case ctx.Err() != nil:
		out.Cut = true
	case err != nil:
		out.Failure = maskedFailure(settings.Profile(), err.Error())
	case done.stored:
		p := r.pricing()
		left := p.sized(sent(done.after))
		out.Tokens = requestTokens(p, nil, sent(done.before), nil)
		out.Remaining = left.Tokens
		if held := a.contexts.Engine(env.Session); held != nil {
			held.Settled(contexts.Outcome{Stored: true, Size: left, Elsewhere: true})
		}
		// The configured summary model failed and the main model made the summary: only the chat's owner can fix that setting.
		if result := done.result; result != nil && result.Failure == "" && result.AuxModel != "" {
			out.Helper, out.HelperWhy = result.AuxModel, maskedFailure(settings.Profile(), result.AuxFailure)
		}
	case done.reason == "timeout":
		out.Stalled, out.Overran = !done.overran, done.overran
	case done.reason == "aborted" || done.reason == "empty" || done.reason == "failed":
		out.Failure = "The summary came to nothing."
		if done.result != nil && done.result.Failure != "" {
			out.Failure = maskedFailure(settings.Profile(), done.result.Failure)
		}
	}
	return out
}

// cleanupMessages returns the session messages included in the next prompt under normal turn limits.
func (a *Agent) bounded(settings *config.Config, surface string, messages []*sessionsv1.Message) []*sessionsv1.Message {
	if a.chats == nil {
		return messages
	}
	return gateway.Newest(messages, a.chats.Most(settings, surface))
}
