package server

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// What asks for the summary of a chat grown too long before a reply there, as the record of compressions and the hooks name it
const cleanupTrigger = "cleanup"

// How long the session is, as the host of the chat apps weighs whether to shorten it before a reply: the messages the model is sent, the
// tokens they take by the provider's own count where one holds, the window of its model, whether it works now, and whether long sessions
// are shortened for it, which they are not where the profile turned that off, nothing summarizes here, or the provider keeps the
// conversation itself and compacts it on its own side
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

// Summarizes the older messages of the session in their place beside whatever else the session does, within the limits, and sends what
// came of it once it ended. It runs in the background, where Close waits for it. No channel once the agent is closing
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

// The summary of a chat grown too long, made beside the session's own work so a reply that starts meanwhile is not held by it: on an
// engine of its own, as the session's engine is the reply's, under the session's compression lock, which keeps the reply's own summaries
// out, and stored in the session's place up to the last message it saw, what the reply stored meanwhile kept after it. The session's
// engine is told of a summary stored, so it awaits the provider's count of what is left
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
		idle: limits.Idle, ceiling: limits.Ceiling})
	out := gateway.Tidied{Stored: done.stored, Messages: len(done.before), Left: len(done.after), Tokens: limits.Tokens, Remaining: limits.Tokens}
	switch {
	case ctx.Err() != nil:
		out.Cut = true
	case err != nil:
		out.Failure = maskedFailure(settings.Profile(), err.Error())
	case done.stored:
		counter := r.counted()
		out.Tokens = requestTokens(counter, nil, sent(done.before), nil)
		out.Remaining = requestTokens(counter, nil, sent(done.after), nil)
		if held := a.contexts.Engine(env.Session); held != nil {
			held.Settled(contexts.Outcome{Stored: true, Tokens: out.Remaining})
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

// The messages a reply of the session is sent, bounded for a session of a chat app as the cleanup of long chats bounds a chat it could
// not shorten. As they are for any other session
func (a *Agent) bounded(settings *config.Config, surface string, messages []*sessionsv1.Message) []*sessionsv1.Message {
	if a.chats == nil {
		return messages
	}
	return gateway.Newest(messages, a.chats.Most(settings, surface))
}
