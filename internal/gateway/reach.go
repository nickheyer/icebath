package gateway

import (
	"errors"
	"fmt"

	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// Connection returns the live connection for profile and app, for plugin features outside message delivery.
func (g *Gateway) Connection(profile, name string) (Connection, error) {
	cfg := g.settings(profile)
	platform, ok := g.Platform(cfg, name)
	if !ok {
		return nil, fmt.Errorf("There is no chat app named %s.", name)
	}
	link, ok := g.linked(cfg.Profile(), platform.Name)
	if !ok {
		if !Wanted(cfg, platform) {
			return nil, fmt.Errorf("%s is not configured or is disabled. Configure it in /settings chat apps.", platform.Title)
		}
		if carrier, carried := g.carrier(cfg); carried && carrier.Name != platform.Name {
			return nil, fmt.Errorf("%s carries every chat of %s, so %s stays off. Turn on Direct apps alongside in %s settings to use it.",
				carrier.Title, cfg.Profile(), platform.Title, carrier.Title)
		}
		return nil, fmt.Errorf("%s is not connected in this icebath instance.", platform.Title)
	}
	conn, err := link.connection()
	if err != nil {
		return nil, fmt.Errorf("%s is currently disconnected.", platform.Title)
	}
	return conn, nil
}

// routeOf returns the route linked to session in profile, or nil if none exists.
func (g *Gateway) routeOf(profile, session string) *route {
	if session == "" {
		return nil
	}
	profile = g.settings(profile).Profile()
	g.mu.Lock()
	routes := make([]*route, 0, len(g.routes))
	for _, r := range g.routes {
		routes = append(routes, r)
	}
	g.mu.Unlock()
	for _, r := range routes {
		r.mu.Lock()
		found := r.Profile == profile && r.Session == session && r.moved == ""
		r.mu.Unlock()
		if found {
			return r
		}
	}
	return nil
}

// talking returns the platform, chat, and most recent sender for session in profile.
func (g *Gateway) talking(profile, session string) (app string, chat Chat, user Person, found bool) {
	r := g.routeOf(profile, session)
	if r == nil {
		return "", Chat{}, Person{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Platform, r.Chat, r.User, true
}

// ErrNoChat is returned when a chat-only command runs in a session without a linked chat.
var ErrNoChat = errors.New("This command only works in a chat app, and this session is not linked to a chat.")

// chatting returns the link and route for session in profile, or false if unavailable.
func (g *Gateway) chatting(profile, session string) (*Link, *route, bool) {
	r := g.routeOf(profile, session)
	if r == nil {
		return nil, nil, false
	}
	r.mu.Lock()
	owner, platform := r.Profile, r.Platform
	r.mu.Unlock()
	link, ok := g.linked(owner, platform)
	return link, r, ok
}

// Where returns the platform name and chat linked to session in profile.
func (g *Gateway) Where(profile, session string) (string, Chat, bool) {
	app, chat, _, found := g.talking(profile, session)
	return app, chat, found
}

// Who returns the most recent sender in the chat linked to session in profile.
func (g *Gateway) Who(profile, session string) (Person, bool) {
	_, _, user, found := g.talking(profile, session)
	return user, found
}

// KeyOf returns the hook-format route key for session in profile.
func (g *Gateway) KeyOf(profile, session string) (string, bool) {
	r := g.routeOf(profile, session)
	if r == nil {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Key, true
}

// Lets reports whether profile permits person to reach the agent in chat without recording state or emitting notices.
func (g *Gateway) Lets(profile, name string, chat Chat, person Person) bool {
	cfg := g.settings(profile)
	platform, ok := g.Platform(cfg, name)
	if !ok {
		return false
	}
	return g.access.Trusts(cfg, trusting(platform, chat, person))
}

// Lets reports whether link's profile permits person in chat without recording state or emitting notices.
func (l *Link) Lets(chat Chat, person Person) bool {
	if l.host == nil {
		return false
	}
	return l.host.access.Trusts(l.Config, trusting(l.Platform, chat, person))
}

// Event runs the chat event hooks for an event named name that the platform observed outside a message, such as a thread created
// or renamed, when the chat's access rules allow person, the event's actor. fields carries the event's own values; chat_id, thread_id
// and user_id are filled from chat and person when fields leaves them out. The hooks run in the profile a profile route sends the
// chat to, as for reactions.
func (l *Link) Event(chat Chat, person Person, name string, fields map[string]any) {
	if l.host == nil || name == "" || !l.Lets(chat, person) {
		return
	}
	payload := make(map[string]any, len(fields)+3)
	payload["chat_id"], payload["thread_id"], payload["user_id"] = chat.ID, chat.Thread, person.ID
	for key, value := range fields {
		payload[key] = value
	}
	answering := l.host.routed(l, Message{Chat: chat, From: person})
	ctx := lang.With(l.ctx, l.host.language(l.ctx, answering.Config, "", person))
	l.host.event(ctx, answering, name, payload)
}

// trusting builds an access.Request for evaluating out-of-band actions by person in chat.
func trusting(platform Platform, chat Chat, person Person) access.Request {
	return access.Request{Platform: platform.Name, Chat: chat.ID, Kind: kindOf(chat.Kind), Thread: chat.Thread, User: person.ID,
		Aliases: person.Aliases, Name: person.Name, Bot: person.Bot, Roles: person.Roles, Trusted: platform.Access.Trusted}
}
