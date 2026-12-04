package server

import (
	"context"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/transport"
)

// Scope of the provider's caches a session's requests share, with the session it was read for
type scoping struct {
	session, scope string
}

// Scope of the provider's caches the requests of the session the run serves share, its helper calls' too: the first session of the chain of
// summaries it goes on from, read from the store once for each session the run serves, so a summary that continues the conversation in a
// new session keeps the provider's cache of the system prompt and the tools. The session itself while the store can't say. A subagent's
// session starts a chain of its own, as a chat reset does
func (a *Agent) cacheScope(ctx context.Context, r *run) string {
	session := r.sessionID()
	if session == "" {
		return ""
	}
	r.mu.Lock()
	kept := r.scoped
	r.mu.Unlock()
	if kept.session == session {
		return kept.scope
	}
	store, err := a.store()
	if err != nil {
		return session
	}
	lineage, err := store.Lineage(ctx, session)
	if err != nil {
		log.Debug().Str("session", session).Err(err).Msg("The chain of summaries of the session could not be read, so its requests share the provider's caches as the session alone")
		return session
	}
	scope := transport.Root(lineage, session)
	r.mu.Lock()
	r.scoped = scoping{session: session, scope: scope}
	r.mu.Unlock()
	log.Debug().Str("session", session).Str("scope", scope).Msg("The session's requests share the provider's caches under this scope")
	return scope
}
