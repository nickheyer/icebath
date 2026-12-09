package gateway

import (
	"maps"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// What a chat is told once the session it talked to moved to another profile, which the chats of its own profile reach no more
const movedAway = "This chat's session moved to another profile, so the next message here goes on in a session of the profile this chat " +
	"belongs to."

// Moved forgets the chats of the profile from that talk to sessions moved to the profile to, stops following those sessions for them and
// tells each such chat, because the store carried each route into such a session into the chat namespace of the profile it moved to. A
// forgotten chat is never kept or followed again, so no late save writes its old route back, and a chat that was finding its session
// while the move ran finds it again. The next message of such a chat finds its session again in its own profile. A move that keeps the
// sessions on their profile forgets nothing. It runs inside the store's move, so it takes each lock only briefly, never the lock of a chat
// while it holds the lock of the host, holds no lock while it calls out, and tells the chats in the background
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
		// Only a follower for a chat of the profile left stops: a chat of the profile the session moved to may follow it already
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

// Tells the chat in the background that its session moved to another profile, through the connection that answers the chat in this
// icebath. Nothing is told while no connection answers it
func (g *Gateway) tellMoved(r *route) {
	link, ok := g.linked(r.Profile, r.Platform)
	if !ok || link.ctx.Err() != nil {
		return
	}
	g.background(func() { g.tell(link.ctx, link, r, movedAway) })
}

// hygieneKey returns the key the store keeps the cleanup streak of the chat's session under: the key of the chat, or, once the session
// moved to another profile, that key in the chat namespace of that profile, where the move carried the streak. A key outside the namespace
// of the chat's profile stays as it is, as the move leaves it. Called while r.mu is held
func (r *route) hygieneKey() string {
	if r.moved == "" {
		return r.Key
	}
	if rest, ok := strings.CutPrefix(r.Key, sessions.ChatNamespace(r.Profile)); ok {
		return sessions.ChatNamespace(r.moved) + rest
	}
	return r.Key
}
