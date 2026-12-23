package gateway

import (
	"maps"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// movedAway notifies a chat when its linked session moves to another profile.
const movedAway = "This chat's session moved to another profile, so your next message will start a session in this chat's " +
	"profile."

// Moved evicts routes and stops following sessions moved from profile from to profile to, notifying affected chats.
// Safe to invoke inside store move hooks without holding gateway locks across external calls.
func (g *Gateway) Moved(from, to string, ids []string) {
	if from == to || len(ids) == 0 {
		return
	}
	moving := make(map[string]bool, len(ids))
	for _, id := range ids {
		moving[id] = true
	}
	g.mu.Lock()
	g.moves++
	held := maps.Clone(g.routes)
	g.mu.Unlock()
	for key, r := range held {
		r.mu.Lock()
		left := r.Profile == from && moving[r.Session]
		session := r.Session
		if left {
			r.moved = to
		}
		r.mu.Unlock()
		if !left {
			continue
		}
		g.mu.Lock()
		if g.routes[key] == r {
			delete(g.routes, key)
		}
		// Only stop followers bound to from; a chat in the target profile may already follow the session.
		f := g.follows[session]
		if f != nil && f.route != nil && f.route.Profile == from {
			delete(g.follows, session)
		} else {
			f = nil
		}
		g.mu.Unlock()
		if f != nil {
			f.cancel()
		}
		g.tellMoved(r)
	}
}

// tellMoved notifies r's chat in the background that its session moved to another profile.
func (g *Gateway) tellMoved(r *route) {
	link, ok := g.linked(r.Profile, r.Platform)
	if !ok || link.ctx.Err() != nil {
		return
	}
	g.background(func() { g.tell(link.ctx, link, r, movedAway) })
}

// hygieneKey returns the store key for the route's cleanup failure streak, translating namespaces if the session moved.
// Caller must hold r.mu.
func (r *route) hygieneKey() string {
	if r.moved == "" {
		return r.Key
	}
	if rest, ok := strings.CutPrefix(r.Key, sessions.ChatNamespace(r.Profile)); ok {
		return sessions.ChatNamespace(r.moved) + rest
	}
	return r.Key
}
