package server

import (
	"context"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/transport"
)

// Scope of the provider's caches a session's requests share, with the session it was read for. A subagent's is the scope it shares with
// the other subagents of the session that delegated to it, stamped as it was made
type scoping struct {
	session, scope string
	// Root of the subagent's own chain of summaries and the session it was read for, which its requests take in place of the shared scope
	// while its route keeps one cache slot for each conversation
	root, rooted string
	// Compactions the engine of the session's context had counted when a fork first read its scope, past which the fork's requests no
	// longer extend those of the session it came from. counted is false before that read
	compacted int
	counted   bool
}

// Scope of the provider's caches the requests of the session the run serves share, its helper calls' too. A subagent keeps the scope
// stamped on it as it was made, which it shares with the other subagents of the session that delegated to it, through every summary that
// continues its conversation, except while its route keeps one cache slot for each conversation: two conversations under one key evict
// each other there, so it takes the root of its own chain. Any other session takes the first session of the chain of summaries it goes on
// from, read from the store once for each session the run serves, so a summary that continues the conversation in a new session keeps the
// provider's cache of the system prompt and the tools. The session itself while the store can't say. A fork an extension started takes
// its tag after the scope on such a route once a compaction since its first request rewrote what it sends, so it no longer evicts the
// slot of the session it came from, and before that reads the cache the session wrote. The route is read on every call, as a fallback can
// move the session onto or off such a route
func (a *Agent) cacheScope(ctx context.Context, r *run) string {
	session := r.sessionID()
	if session == "" {
		return ""
	}
	r.mu.Lock()
	kept, tag := r.scoped, r.forkTag
	r.mu.Unlock()
	// Whether the route of the session's next call keeps one cache slot for each conversation, read once for the call and only when needed
	slotted, read := false, false
	slot := func() bool {
		if !read {
			slotted, read = a.slotKeyed(ctx, r), true
		}
		return slotted
	}
	var scope string
	switch shared := transport.IsSibling(kept.scope); {
	case shared && !slot():
		scope = kept.scope
	case shared && kept.rooted == session:
		scope = kept.root
	case !shared && kept.session == session && kept.scope != "":
		scope = kept.scope
	default:
		scope = a.chainRoot(ctx, r, session)
	}
	if tag == "" {
		return scope
	}
	count := a.compactionCount(r)
	r.mu.Lock()
	if !r.scoped.counted {
		r.scoped.compacted, r.scoped.counted = count, true
	}
	since := r.scoped.compacted
	r.mu.Unlock()
	if count > since && slot() {
		scope = transport.Forked(scope, tag)
	}
	return scope
}

// Root of the chain of summaries the session goes on from, kept on the run for the session once the store told it, beside the scope a
// subagent shares. The session itself while the store can't say, read again on the next call
func (a *Agent) chainRoot(ctx context.Context, r *run, session string) string {
	store, err := a.store()
	if err != nil {
		return session
	}
	lineage, err := store.Lineage(ctx, session)
	if err != nil {
		log.Debug().Str("session", session).Err(err).Msg("The chain of summaries of the session could not be read, so its requests share the provider's caches as the session alone")
		return session
	}
	if len(lineage) == 0 {
		// The store holds no row of the session: the session itself serves this call and the chain is read again on the next, so the scope
		// does not stay the session's own once its row lands
		return session
	}
	root := transport.Root(lineage, session)
	r.mu.Lock()
	if transport.IsSibling(r.scoped.scope) {
		r.scoped.root, r.scoped.rooted = root, session
	} else {
		r.scoped.session, r.scoped.scope = session, root
	}
	r.mu.Unlock()
	log.Debug().Str("session", session).Str("scope", root).Msg("The session's requests share the provider's caches under this scope")
	return root
}

// Whether the route the session's next model call takes keeps one cache slot for each conversation, as the kind of the route, the kind
// claiming its address or, on an aggregator, the kind of the model's maker declares
func (a *Agent) slotKeyed(ctx context.Context, r *run) bool {
	_, route, err := a.currentBy(r, a.viewing(r))
	if err != nil {
		return false
	}
	return a.transports.SlotKeyed(route, a.facts(ctx, a.settings(r), route)) != ""
}

// Compactions of the session's context in this process, as the engine that keeps its context counts them. 0 while no engine keeps it
func (a *Agent) compactionCount(r *run) int {
	if a.contexts == nil {
		return 0
	}
	if engine := a.contexts.Engine(r.sessionID()); engine != nil {
		return engine.Status().Compressions
	}
	return 0
}
