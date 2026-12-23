package server

import (
	"context"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// scoping tracks the prompt-cache key scope and fork compaction baseline for a run.
type scoping struct {
	session, scope string
	// Subagent's own lineage root used on slot-keyed routes to avoid cross-sibling cache eviction.
	root, rooted string
	// Compaction count when a fork first read its scope (forks diverge once compaction advances).
	compacted int
	counted   bool
}

// cacheScope returns the prompt-cache scope key for r, using lineage root (or sibling scope) and separating forks after compaction.
func (a *Agent) cacheScope(ctx context.Context, r *run) string {
	session := r.sessionID()
	if session == "" {
		return ""
	}
	r.mu.Lock()
	kept, tag := r.scoped, r.forkTag
	r.mu.Unlock()
	// Lazily check whether the current route keys cache slots per conversation.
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

// chainRoot resolves and caches the root session ID from lineage, falling back to session on store errors.
func (a *Agent) chainRoot(ctx context.Context, r *run, session string) string {
	store, err := a.store()
	if err != nil {
		return session
	}
	lineage, err := store.Lineage(ctx, session)
	if err != nil {
		log.Debug().Str("session", session).Err(err).Msg("Failed to read session lineage, so the session ID is the prompt-cache scope")
		return session
	}
	if len(lineage) == 0 {
		// Retry lineage lookup on the next call if the session has no stored rows yet.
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
	log.Debug().Str("session", session).Str("scope", root).Msg("Cached session prompt-cache scope")
	return root
}

// slotKeyed reports whether the session's next route keys prompt caches per conversation.
func (a *Agent) slotKeyed(ctx context.Context, r *run) bool {
	_, route, err := a.currentBy(r, a.viewing(r))
	if err != nil {
		return false
	}
	return a.transports.SlotKeyed(route, a.facts(ctx, a.settings(r), route)) != ""
}

// compactionCount returns the number of compactions recorded by the session's context engine.
func (a *Agent) compactionCount(r *run) int {
	if a.contexts == nil {
		return 0
	}
	if engine := a.contexts.Engine(r.sessionID()); engine != nil {
		return engine.Status().Compressions
	}
	return 0
}
