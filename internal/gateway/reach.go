package gateway

import (
	"errors"
	"fmt"

	"github.com/nickheyer/icebath/v2/internal/gateway/access"
)

// The live connection of the profile's account on an app, for what the app's own plugin does beside chatting, such as a tool the
// agent looks up the members of a group with: the plugin knows what else its connection can do, which the host does not
func (g *Gateway) Connection(profile, name string) (Connection, error) {
	cfg := g.settings(profile)
	platform, ok := g.Platform(cfg, name)
	if !ok {
		return nil, fmt.Errorf("There is no chat app named %s.", name)
	}
	link, ok := g.linked(cfg.Profile(), platform.Name)
	if !ok {
		if !g.wanted(cfg, platform) {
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

// The chat a session of the profile talks to, nil for a session no chat of the profile talks to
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

// What the host keeps of the chat a session of the profile talks to, false for a session no chat of the profile talks to
func (g *Gateway) talking(profile, session string) (app string, chat Chat, user Person, found bool) {
	r := g.routeOf(profile, session)
	if r == nil {
		return "", Chat{}, Person{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Platform, r.Chat, r.User, true
}

// A command of a chat typed in a session no chat talks to in this icebath
var ErrNoChat = errors.New("That is done in a chat of a chat app, and no chat talks to this session here.")

// The chat a session of the profile talks to and the connection it is answered through in this icebath, false for a session no chat talks
// to here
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

// The chat a session talks to: the app and the chat there, false for a session no chat of the profile talks to
func (g *Gateway) Where(profile, session string) (string, Chat, bool) {
	app, chat, _, found := g.talking(profile, session)
	return app, chat, found
}

// Who last wrote in the chat a session talks to, false for a session no chat of the profile talks to
func (g *Gateway) Who(profile, session string) (Person, bool) {
	_, _, user, found := g.talking(profile, session)
	return user, found
}

// Key of the chat a session talks to, as the hooks of the chat apps name it, false for a session no chat of the profile talks to
func (g *Gateway) KeyOf(profile, session string) (string, bool) {
	r := g.routeOf(profile, session)
	if r == nil {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Key, true
}

// Whether the profile lets the person talk to the agent in the chat, with nothing kept, counted or said: what a feature that writes to
// someone on its own asks before it does, such as a tool the agent sends a person a message with
func (g *Gateway) Lets(profile, name string, chat Chat, person Person) bool {
	cfg := g.settings(profile)
	platform, ok := g.Platform(cfg, name)
	if !ok {
		return false
	}
	return g.access.Trusts(cfg, trusting(platform, chat, person))
}

// Whether the profile lets the person talk to the agent in the chat of the connection's app, as the engine that decides who may write
// weighs a message of theirs there, with nothing kept, counted or said: what a connection asks before it does something for a person
// outside a message, such as picking whom to listen to in a room or taking up an invitation into a room. False for a connection no host
// keeps
func (l *Link) Lets(chat Chat, person Person) bool {
	if l.host == nil {
		return false
	}
	return l.host.access.Trusts(l.Config, trusting(l.Platform, chat, person))
}

// What the engine that decides who may write weighs of a person in a chat of the app, outside any message
func trusting(platform Platform, chat Chat, person Person) access.Request {
	return access.Request{Platform: platform.Name, Chat: chat.ID, Kind: kindOf(chat.Kind), Thread: chat.Thread, User: person.ID,
		Aliases: person.Aliases, Name: person.Name, Bot: person.Bot, Roles: person.Roles, Trusted: platform.Access.Trusted}
}
