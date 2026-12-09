package gateway

import (
	"errors"
	"fmt"

	"github.com/nickheyer/icebath/v2/internal/gateway/access"
)

// The live connection for the profile account on an app, for app plugin features besides chatting, for example a tool the agent uses to
// look up group members. The plugin knows what else its connection can do, and the host does not
func (g *Gateway) Connection(profile, name string) (Connection, error) {
	cfg := g.settings(profile)
	platform, ok := g.Platform(cfg, name)
	if !ok {
		return nil, fmt.Errorf("There is no chat app named %s.", name)
	}
	link, ok := g.linked(cfg.Profile(), platform.Name)
	if !ok {
		if !Wanted(cfg, platform) {
			return nil, fmt.Errorf("%s is not set up or is turned off. Set it up in /settings chat apps.", platform.Title)
		}
		return nil, fmt.Errorf("%s is not connected in this icebath.", platform.Title)
	}
	conn, err := link.connection()
	if err != nil {
		return nil, fmt.Errorf("%s is not connected right now.", platform.Title)
	}
	return conn, nil
}

// The chat route a session in the profile talks to, nil when no profile chat talks to the session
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
		found := r.Profile == profile && r.Session == session
		r.mu.Unlock()
		if found {
			return r
		}
	}
	return nil
}

// The route details the host keeps for the chat a session in the profile talks to. False when no profile chat talks to the session
func (g *Gateway) talking(profile, session string) (app string, chat Chat, user Person, found bool) {
	r := g.routeOf(profile, session)
	if r == nil {
		return "", Chat{}, Person{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Platform, r.Chat, r.User, true
}

// Error for a chat command typed in a session without a linked chat in this icebath
var ErrNoChat = errors.New("That only works in a chat app, and this session is not linked to a chat.")

// The chat route a session in the profile talks to and the connection that answers it in this icebath. False when no chat here talks
// to the session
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

// The chat a session talks to: the app and the chat there. False when no profile chat talks to the session
func (g *Gateway) Where(profile, session string) (string, Chat, bool) {
	app, chat, _, found := g.talking(profile, session)
	return app, chat, found
}

// Who last wrote in the chat a session talks to. False when no profile chat talks to the session
func (g *Gateway) Who(profile, session string) (Person, bool) {
	_, _, user, found := g.talking(profile, session)
	return user, found
}

// Key for the chat a session talks to, in the form chat app hooks use. False when no profile chat talks to the session
func (g *Gateway) KeyOf(profile, session string) (string, bool) {
	r := g.routeOf(profile, session)
	if r == nil {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Key, true
}

// Whether the profile lets the user talk to the agent in the chat, with nothing kept, counted or said: what a feature that writes to
// someone on its own asks before it does, such as a tool the agent sends a person a message with
func (g *Gateway) Lets(profile, name string, chat Chat, person Person) bool {
	cfg := g.settings(profile)
	platform, ok := g.Platform(cfg, name)
	if !ok {
		return false
	}
	return g.access.Trusts(cfg, trusting(platform, chat, person))
}

// Whether the profile lets the user talk to the agent in this connection app chat, judged the way the access engine judges a message
// from them there, with nothing kept, counted or said: what a connection asks before it does something for a person outside a message,
// for example picking whom to listen to in a room or accepting a room invitation. False for a connection that no host keeps
func (l *Link) Lets(chat Chat, person Person) bool {
	if l.host == nil {
		return false
	}
	return l.host.access.Trusts(l.Config, trusting(l.Platform, chat, person))
}

// The request the access engine weighs for a person in an app chat, outside any message
func trusting(platform Platform, chat Chat, person Person) access.Request {
	return access.Request{Platform: platform.Name, Chat: chat.ID, Kind: kindOf(chat.Kind), Thread: chat.Thread, User: person.ID,
		Aliases: person.Aliases, Name: person.Name, Bot: person.Bot, Roles: person.Roles, Trusted: platform.Access.Trusted}
}
