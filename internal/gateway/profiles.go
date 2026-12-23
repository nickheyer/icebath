package gateway

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// profileRoute routes messages from an account to another profile. Empty fields match any value. Routes live in the settings of the
// profile whose account receives the messages, so a route only ever applies to messages that profile's own bot received.
type profileRoute struct {
	app, chat, thread, user, scope, profile string
	// off turns the route off without deleting it.
	off bool
}

// Specificity a matching field adds to a route: a person outranks a thread, a thread a chat, a chat a server, and naming the app
// breaks ties between otherwise equal routes.
const (
	fitsUser   = 16
	fitsThread = 8
	fitsChat   = 4
	fitsScope  = 2
	fitsApp    = 1
)

// profileRoutes returns the configured profile routing rules in declaration order.
func profileRoutes(cfg *config.Config) []profileRoute {
	records, _ := cfg.Get(gatewayconfig.ProfileRoutes).([]any)
	var out []profileRoute
	for _, record := range records {
		fields, ok := record.(map[string]any)
		if !ok {
			continue
		}
		field := func(name string) string { return strings.TrimSpace(cast.ToString(fields[name])) }
		rule := profileRoute{app: strings.ToLower(field(gatewayconfig.RouteApp)), chat: field(gatewayconfig.RouteChat),
			thread: field(gatewayconfig.RouteThread), user: field(gatewayconfig.RouteUser), scope: field(gatewayconfig.RouteScope),
			// Profile names are lowercase, so a route naming a profile in another case still reaches it.
			profile: strings.ToLower(field(gatewayconfig.RouteProfile))}
		if on, set := fields[gatewayconfig.RouteOn]; set && on != nil {
			rule.off = !cast.ToBool(on)
		}
		if rule.profile != "" {
			out = append(out, rule)
		}
	}
	return out
}

// person reports whether the route's user names the sender by their ID or any alias the chat app reported (a phone number, handle,
// or alternate address of the same account).
func (r profileRoute) person(from Person) bool {
	return strings.EqualFold(r.user, from.ID) || access.Names(r.user, append([]string{from.ID}, from.Aliases...)...)
}

// place reports whether the route's chat names message's chat: its ID, the thread when the chat app addresses a thread as a chat of
// its own, or in a direct chat addressed by its person, that person under any of their identities.
func (r profileRoute) place(message Message) bool {
	chat := message.Chat
	switch {
	case strings.EqualFold(r.chat, chat.ID), chat.Thread != "" && strings.EqualFold(r.chat, chat.Thread):
		return true
	case cmp.Or(chat.Kind, Direct) != Direct:
		return false
	}
	who := append([]string{message.From.ID}, message.From.Aliases...)
	if access.Names(r.chat, chat.ID) {
		return true
	}
	return message.From.ID != "" && access.Names(chat.ID, who...) && access.Names(r.chat, who...)
}

// fits returns the route's specificity for message on app, or -1 when the route is off or a field it sets does not match.
func (r profileRoute) fits(app string, message Message) int {
	if r.off {
		return -1
	}
	checks := []struct {
		set     bool
		matches func() bool
		weight  int
	}{
		{r.app != "", func() bool { return strings.EqualFold(r.app, app) }, fitsApp},
		{r.user != "", func() bool { return r.person(message.From) }, fitsUser},
		{r.thread != "", func() bool { return strings.EqualFold(r.thread, message.Chat.Thread) }, fitsThread},
		{r.chat != "", func() bool { return r.place(message) }, fitsChat},
		{r.scope != "", func() bool { return strings.EqualFold(r.scope, message.Chat.Scope) }, fitsScope},
	}
	score := 0
	for _, check := range checks {
		if !check.set {
			continue
		}
		if !check.matches() {
			return -1
		}
		score += check.weight
	}
	return score
}

// routeTarget returns the profile message routes to from link: the profile the transport chose, else the most specific matching
// route's profile (first on ties), or empty when it stays with link's own profile.
func routeTarget(link *Link, message Message) string {
	if message.Profile != "" {
		if message.Profile == link.Profile() {
			return ""
		}
		return message.Profile
	}
	best, target := -1, ""
	for _, rule := range profileRoutes(link.Config) {
		if score := rule.fits(link.Platform.Name, message); score > best {
			best, target = score, rule.profile
		}
	}
	if target == link.Profile() {
		return ""
	}
	return target
}

// stray reports whether message names a profile its transport routed it to that link cannot serve, such as one that does not exist
// here. Such a message is dropped and never falls back to the transport's own profile or a profile route, which would hand another
// agent's chat to the wrong sessions. The first drop for each profile is logged.
func (g *Gateway) stray(link *Link, message Message) bool {
	target := message.Profile
	if target == "" || target == link.Profile() || link.parent == nil && link.Config.Exists(target) {
		return false
	}
	link.mu.Lock()
	told := link.strays[target]
	if !told {
		if link.strays == nil {
			link.strays = map[string]bool{}
		}
		link.strays[target] = true
	}
	link.mu.Unlock()
	if !told {
		link.Log().Warn().Str("target", target).Str("chat", message.Chat.ID).
			Msg("Dropped messages that " + link.Platform.Title + " routed to profile " + target + ", which this icebath cannot serve. " +
				"Create that profile or change where the chat app routes these chats.")
	}
	return true
}

// routed returns the link that handles message: the profile the transport routed it to when it names one that exists, else the most
// specific matching profile route (first on ties). A message whose route leads to a profile that cannot take it is refused before it
// reaches a session (stray, parked.go), so falling back to link's own profile only serves callers that record context.
func (g *Gateway) routed(link *Link, message Message) *Link {
	if lent := g.lend(link, routeTarget(link, message)); lent != nil {
		return lent
	}
	return link
}

// lend returns a child link for profile that shares link's transport while using profile's settings and sessions.
// It returns nil if profile is empty, matches link's profile, does not exist, or link is already a child link.
func (g *Gateway) lend(link *Link, profile string) *Link {
	if profile == "" || link.parent != nil || profile == link.Profile() {
		return nil
	}
	if !link.Config.Exists(profile) {
		log.Warn().Str("app", link.Platform.Name).Str("profile", link.Profile()).Str("target", profile).
			Msg("Profile route targets a missing profile")
		return nil
	}
	link.mu.Lock()
	defer link.mu.Unlock()
	if lent := link.lent[profile]; lent != nil {
		return lent
	}
	cfg := link.Config.In(profile)
	// Synthetic messages for this chat arrive on the child link and queue in its lanes (errand.go).
	lent := &Link{Config: cfg, Settings: cfg.View(gatewayconfig.Platform(link.Platform.Name)), Platform: link.Platform, host: link.host,
		ctx: link.ctx, cancel: func() {}, state: Connected, since: link.since, parent: link, lanes: map[string][]Message{}}
	if link.lent == nil {
		link.lent = map[string]*Link{}
	}
	link.lent[profile] = lent
	return lent
}

// lends returns all unique child links routed from link for link.Platform.Name.
func (g *Gateway) lends(link *Link) []*Link {
	var out []*Link
	for _, rule := range profileRoutes(link.Config) {
		if rule.off || rule.app != "" && rule.app != link.Platform.Name {
			continue
		}
		if lent := g.lend(link, rule.profile); lent != nil && !slices.Contains(out, lent) {
			out = append(out, lent)
		}
	}
	return out
}

// borrows reports whether a profile using another profile's bot through a route may send to chat through it: only a chat the bot's
// routes send to that profile for anyone in it, or a chat that already talks to that profile here (its replies already go there). A
// link that is not borrowed may send anywhere its bot can.
func (g *Gateway) borrows(link *Link, chat Chat) bool {
	if link.parent == nil {
		return true
	}
	profile := link.Profile()
	if routeTarget(link.parent, Message{Chat: chat}) == profile {
		return true
	}
	g.mu.Lock()
	routes := make([]*route, 0, len(g.routes))
	for _, r := range g.routes {
		routes = append(routes, r)
	}
	g.mu.Unlock()
	return slices.ContainsFunc(routes, func(r *route) bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.Profile == profile && r.Platform == link.Platform.Name && r.Chat.ID == chat.ID && r.Chat.Thread == chat.Thread
	})
}

// errBorrowed is the permanent refusal for a profile using another profile's bot that aims at a chat the bot's routes do not send to it.
func errBorrowed(link *Link) error {
	owner := link.Profile()
	if link.parent != nil {
		owner = link.parent.Profile()
	}
	return &Refusal{Err: fmt.Errorf("Profile %s uses the %s account of profile %s, which only reaches chats that profile's routes send to "+
		"%s. Send to one of those chats, or connect %s in %s's own settings to reach others.", link.Profile(), link.Platform.Title, owner,
		link.Profile(), link.Platform.Title, link.Profile())}
}
