package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// listLimit bounds platform chat listing requests, listedFor caches results, and mirrorHead labels cross-session posts.
const (
	listLimit  = 5 * time.Second
	listedFor  = time.Minute
	mirrorHead = "[You posted this in this chat from another session. Included as context in case someone replies to it here.]"
)

// runs queries active session runs for pending deliveries and records cross-session notes.
type runs interface {
	Promised(session string) string
	Note(ctx context.Context, session, text string) error
}

// Place describes a messaging destination on a profile's chat app.
type Place struct {
	// App identifier and user-facing title.
	App, AppTitle string
	Chat          Chat
	// Home reports whether this is the default destination when only the app is specified.
	Home bool
	// Target is the tool address formatted as app:chat or app:chat:thread.
	Target string
}

// target formats a chat as an app:chat[:thread] target string, or empty if platform cannot round-trip it.
func target(platform Platform, chat Chat) string {
	rest := chat.ID
	if chat.Thread != "" {
		rest += ":" + chat.Thread
	}
	if platform.Address != nil {
		// Verify that custom address parsers round-trip the target back to the same chat and thread.
		if read := platform.Address(rest); read.ID != chat.ID || read.Thread != chat.Thread {
			if read = platform.Address(chat.ID); read.ID != chat.ID || chat.Thread != "" && read.Thread != chat.Thread {
				return ""
			}
			rest = chat.ID
		}
	}
	return platform.Name + ":" + rest
}

// connected returns active links for enabled and ready apps in cfg.
func (g *Gateway) connected(cfg *config.Config) []*Link {
	var out []*Link
	for _, platform := range g.Platforms(cfg) {
		if !g.wanted(cfg, platform) {
			continue
		}
		if link, ok := g.linked(cfg.Profile(), platform.Name); ok {
			if _, err := link.connection(); err == nil {
				out = append(out, link)
			}
		}
	}
	return out
}

// reachable collects the home chat, active routes, and platform-listed chats for link without duplicates.
func (g *Gateway) reachable(ctx context.Context, cfg *config.Config, link *Link) []Place {
	platform := link.Platform
	var out []Place
	add := func(chat Chat, home bool) {
		// A profile using another profile's bot lists only the chats it may reach through it (profiles.go borrows).
		if chat.ID == "" || !g.borrows(link, chat) {
			return
		}
		for i, known := range out {
			if known.Chat.ID == chat.ID && known.Chat.Thread == chat.Thread {
				out[i].Chat, out[i].Home = merged(known.Chat, chat), known.Home || home
				return
			}
		}
		named := target(platform, chat)
		if named == "" {
			return
		}
		out = append(out, Place{App: platform.Name, AppTitle: platform.Title, Chat: chat, Home: home, Target: named})
	}
	g.mu.Lock()
	routes := make([]*route, 0, len(g.routes))
	for _, r := range g.routes {
		routes = append(routes, r)
	}
	g.mu.Unlock()
	var talked []Chat
	for _, r := range routes {
		r.mu.Lock()
		if r.Profile == cfg.Profile() && r.Platform == platform.Name && r.moved == "" {
			talked = append(talked, r.Chat)
		}
		r.mu.Unlock()
	}
	slices.SortFunc(talked, func(a, b Chat) int {
		return cmp.Or(cmp.Compare(strings.ToLower(cmp.Or(a.Title, a.ID)), strings.ToLower(cmp.Or(b.Title, b.ID))), cmp.Compare(a.ID, b.ID),
			cmp.Compare(a.Thread, b.Thread))
	})
	listed := link.chats(ctx)
	if home := strings.TrimSpace(cfg.GetString(gatewayconfig.Home(platform.Name))); home != "" {
		if chat, err := g.address(cfg, platform, home); err == nil {
			for _, known := range slices.Concat(talked, listed) {
				if known.ID == chat.ID && known.Thread == chat.Thread {
					chat = merged(known, chat)
				} else if known.ID == chat.ID {
					chat.Title = cmp.Or(chat.Title, known.Title)
					chat.Scope = cmp.Or(chat.Scope, known.Scope)
					chat.Kind = cmp.Or(chat.Kind, known.Kind)
				}
			}
			add(chat, true)
		}
	}
	for _, chat := range talked {
		add(chat, false)
	}
	for _, chat := range listed {
		add(chat, false)
	}
	return out
}

// chats returns cached platform chats for link, refreshing from Lister after listedFor.
func (l *Link) chats(ctx context.Context) []Chat {
	conn, err := l.connection()
	if err != nil {
		return nil
	}
	lister, ok := conn.(Lister)
	if !ok {
		return nil
	}
	l.mu.Lock()
	known, fresh := l.listed, !l.listedAt.IsZero() && time.Since(l.listedAt) < listedFor
	l.mu.Unlock()
	if fresh {
		return known
	}
	listing, cancel := context.WithTimeout(ctx, listLimit)
	defer cancel()
	chats, err := lister.Chats(listing)
	if err != nil {
		// Keep the previous listing on failure so the next call retries.
		l.Log().Debug().Err(err).Msg("Could not list app chats for tool")
		return known
	}
	l.mu.Lock()
	l.listed, l.listedAt = chats, time.Now()
	l.mu.Unlock()
	return chats
}

// Places lists reachable destinations across all connected apps for profile in parallel.
func (g *Gateway) Places(ctx context.Context, profile string) []Place {
	cfg := g.settings(profile)
	links := g.connected(cfg)
	found := make([][]Place, len(links))
	var asks sync.WaitGroup
	for i, link := range links {
		asks.Go(func() {
			defer g.spared(link, "listing the chats a chat app reaches")
			found[i] = g.reachable(ctx, cfg, link)
		})
	}
	asks.Wait()
	var out []Place
	for _, places := range found {
		out = append(out, places...)
	}
	return out
}

// PlacesOf lists reachable destinations for platform in profile, or nil if disconnected.
func (g *Gateway) PlacesOf(ctx context.Context, profile string, platform Platform) []Place {
	cfg := g.settings(profile)
	if !g.wanted(cfg, platform) {
		return nil
	}
	link, ok := g.linked(cfg.Profile(), platform.Name)
	if !ok {
		return nil
	}
	if _, err := link.connection(); err != nil {
		return nil
	}
	return g.reachable(ctx, cfg, link)
}

// aimed resolves an app[:chat[:thread]] target string to its Link and Chat, refusing a chat that a profile using another profile's
// bot may not reach through it (profiles.go borrows).
func (g *Gateway) aimed(ctx context.Context, cfg *config.Config, aim string) (*Link, Chat, bool, error) {
	link, chat, home, err := g.aiming(ctx, cfg, aim)
	if err == nil && link != nil && !g.borrows(link, chat) {
		return nil, Chat{}, false, errBorrowed(link)
	}
	return link, chat, home, err
}

// aiming resolves an app[:chat[:thread]] target string to its Link and Chat.
func (g *Gateway) aiming(ctx context.Context, cfg *config.Config, aim string) (*Link, Chat, bool, error) {
	name, rest, _ := strings.Cut(strings.TrimSpace(aim), ":")
	name, rest = strings.TrimSpace(name), strings.TrimSpace(rest)
	platform, ok := g.Platform(cfg, name)
	if !ok || name == "" {
		var known []string
		for _, link := range g.connected(cfg) {
			known = append(known, link.Platform.Name)
		}
		if len(known) == 0 {
			return nil, Chat{}, false, fmt.Errorf("No chat app named %q exists, and none are connected.", name)
		}
		return nil, Chat{}, false, fmt.Errorf("No chat app named %q exists. Connected apps: %s.", name, strs.And(known))
	}
	link, ok := g.linked(cfg.Profile(), platform.Name)
	if !ok {
		if !Wanted(cfg, platform) {
			return nil, Chat{}, false, fmt.Errorf("%s is not configured or is disabled. Configure it in /settings chat apps.", platform.Title)
		}
		if carrier, carried := g.carrier(cfg); carried && carrier.Name != platform.Name {
			return nil, Chat{}, false, fmt.Errorf("%s carries every chat of %s, so %s stays off. Turn on Direct apps alongside in %s "+
				"settings to send there.", carrier.Title, cfg.Profile(), platform.Title, carrier.Title)
		}
		return nil, Chat{}, false, fmt.Errorf("%s is not connected in this icebath instance, so messages cannot be sent there.", platform.Title)
	}
	// Uses known chat metadata (title, kind, scope) when resolving a target, including the home chat.
	places := g.reachable(ctx, cfg, link)
	enrich := func(chat Chat) Chat {
		for _, place := range places {
			if place.Chat.ID == chat.ID && place.Chat.Thread == chat.Thread {
				return merged(place.Chat, chat)
			}
		}
		for _, place := range places {
			if place.Chat.ID == chat.ID {
				chat.Title = cmp.Or(chat.Title, place.Chat.Title)
				chat.Scope = cmp.Or(chat.Scope, place.Chat.Scope)
				chat.Kind = cmp.Or(chat.Kind, place.Chat.Kind)
			}
		}
		return chat
	}
	if rest == "" {
		chat, err := g.address(cfg, platform, "")
		if err != nil {
			return nil, Chat{}, true, err
		}
		return link, enrich(chat), true, nil
	}
	find := func(wanted string) (Chat, bool, error) {
		for _, place := range places {
			if strings.TrimPrefix(place.Target, platform.Name+":") == wanted || place.Chat.ID == wanted && place.Chat.Thread == "" {
				return place.Chat, true, nil
			}
		}
		title := strings.ToLower(strings.TrimPrefix(wanted, "#"))
		var called []Place
		for _, place := range places {
			if place.Chat.Title != "" && strings.ToLower(strings.TrimPrefix(place.Chat.Title, "#")) == title && place.Chat.Thread == "" {
				called = append(called, place)
			}
		}
		switch len(called) {
		case 0:
			return Chat{}, false, nil
		case 1:
			return called[0].Chat, true, nil
		}
		targets := make([]string, len(called))
		for i, place := range called {
			targets[i] = place.Target
		}
		return Chat{}, false, fmt.Errorf("%s has %d chats named %q: %s. Use the chat ID instead.", platform.Title, len(called), wanted,
			strs.And(targets))
	}
	chat, found, err := find(rest)
	if err != nil {
		return nil, Chat{}, false, err
	}
	// Support chat:thread suffixes after a chat title (prefixed with #) or when no custom parser is set.
	if !found && (platform.Address == nil || strings.HasPrefix(rest, "#")) {
		if head, thread, cut := strings.Cut(rest, ":"); cut {
			if chat, found, err = find(strings.TrimSpace(head)); err != nil {
				return nil, Chat{}, false, err
			}
			chat.Thread, chat.Topic = strings.TrimSpace(thread), ""
		}
	}
	if found {
		return link, chat, false, nil
	}
	if strings.HasPrefix(rest, "#") {
		return nil, Chat{}, false, fmt.Errorf("%s has no known chat named %q. List available targets and use one of them.", platform.Title,
			rest)
	}
	chat, err = g.address(cfg, platform, rest)
	if err != nil {
		return nil, Chat{}, false, err
	}
	return link, enrich(chat), false, nil
}

// Posted summarizes the result of Gateway.Post.
type Posted struct {
	// Destination chat and whether it is the app's home chat.
	Place Place
	Sent  Sent
	// Promised is true when the active run already delivers to this destination, so nothing was posted.
	Promised bool
	// Told reports whether other sessions on the same chat were notified.
	Told bool
	// Dropped says which attachments were not sent, one sentence each naming the file and why, while the text still went out.
	Dropped []string
}

// promised reports whether session's active run already targets platform and chat.
func (g *Gateway) promised(cfg *config.Config, session string, platform Platform, chat Chat) bool {
	if g.runs == nil || session == "" {
		return false
	}
	for _, address := range runner.Split(g.runs.Promised(session)) {
		kind, rest, _ := strings.Cut(address, ":")
		if !strings.EqualFold(strings.TrimSpace(kind), platform.Name) {
			continue
		}
		if to, err := g.address(cfg, platform, rest); err == nil && to.ID == chat.ID && to.Thread == chat.Thread {
			return true
		}
	}
	return false
}

// mirrored shares a cross-session post with other sessions on the same chat.
func (g *Gateway) mirrored(ctx context.Context, link *Link, chat Chat, session string, sent []string, text string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	if shared(chat) && remembered(link.Config) > 0 {
		g.note(ctx, link, chat, remark{IDs: slices.DeleteFunc(slices.Clone(sent), func(id string) bool { return id == "" }), Own: true, Text: text})
		return true
	}
	if g.runs == nil {
		return false
	}
	g.mu.Lock()
	routes := make([]*route, 0, len(g.routes))
	for _, r := range g.routes {
		routes = append(routes, r)
	}
	g.mu.Unlock()
	told := false
	for _, r := range routes {
		r.mu.Lock()
		there := r.Profile == link.Profile() && r.Platform == link.Platform.Name && r.Chat.ID == chat.ID && r.Chat.Thread == chat.Thread
		in := r.Session
		r.mu.Unlock()
		if !there || in == "" || in == session {
			continue
		}
		if err := g.runs.Note(ctx, in, mirrorHead+"\n\n"+text); err != nil {
			link.Log().Debug().Str("session", in).Err(err).Msg("Could not notify session of cross-session post")
			continue
		}
		told = true
	}
	return told
}

// Post sends markdown to aim from session, handling file attachments and mirroring to other sessions. An attachment that cannot be
// sent is listed in Posted.Dropped for the caller instead of being described in the chat, and the text still goes out.
func (g *Gateway) Post(ctx context.Context, profile, session, aim, markdown string) (Posted, error) {
	return g.posting(ctx, profile, session, aim, markdown, sending{aside: true})
}

// PostMentioning is Post with explicit participant mentions: each ID in mentions, a participant ID of the form "<user>@<server>",
// becomes a native mention written "@<user>" on the first message of the post, even when the gateway has never seen that participant.
func (g *Gateway) PostMentioning(ctx context.Context, profile, session, aim, markdown string, mentions []string) (Posted, error) {
	how := sending{aside: true}
	for _, id := range mentions {
		user, _, _ := strings.Cut(id, "@")
		if user == "" || slices.ContainsFunc(how.mentions, func(known Mention) bool { return known.Person.ID == id }) {
			continue
		}
		how.mentions = append(how.mentions, Mention{Person: Person{ID: id, Aliases: []string{id}}, Text: "@" + user})
	}
	return g.posting(ctx, profile, session, aim, markdown, how)
}

// posting sends markdown to aim from session as how says. With how.aside the attachments that were not sent are returned in
// Posted.Dropped; without it the chat is told about them, and Posted.Dropped lists only the files the chat app refused.
func (g *Gateway) posting(ctx context.Context, profile, session, aim, markdown string, how sending) (Posted, error) {
	cfg := g.settings(profile)
	link, chat, home, err := g.aimed(ctx, cfg, aim)
	if err != nil {
		return Posted{}, err
	}
	platform := link.Platform
	out := Posted{Place: Place{App: platform.Name, AppTitle: platform.Title, Chat: chat, Home: home, Target: target(platform, chat)}}
	if g.promised(cfg, session, platform, chat) {
		out.Promised = true
		return out, nil
	}
	if chat, err = g.named(ctx, link, chat); err != nil {
		return out, err
	}
	out.Place.Chat = chat
	fetched, unsent := g.fetchedApart(ctx, cfg, session, markdown)
	if !how.aside {
		fetched, unsent = withUnsent(fetched, unsent), nil
	}
	sent, made, err := g.posts(ctx, link, chat, fetched, how)
	out.Sent, out.Dropped = sent, append(unsent, made.missed...)
	if errors.Is(err, errNothingLeft) {
		return out, Refuse(fmt.Errorf("No text or attachment was left to send. %s", strings.Join(out.Dropped, " ")))
	}
	if err != nil {
		return out, err
	}
	// Adopt a newly created thread (for example, in a forum) as the resulting destination.
	if out.Sent.Thread != "" && chat.Thread == "" {
		chat.Thread = out.Sent.Thread
		out.Place.Chat, out.Place.Target = chat, target(platform, chat)
	}
	// Mirror the text the chat received, or a brief attachment summary, to other sessions.
	said, files, dropped := g.attachments(link.Config, fetched)
	if !how.aside {
		said = withUnsent(said, dropped)
	}
	if said = strings.TrimSpace(said); said == "" && len(files) > 0 {
		said = "[Sent " + strs.Count(len(files), "file") + "]"
	}
	out.Told = g.mirrored(ctx, link, chat, session, out.Sent.IDs, said)
	return out, nil
}

// ErrNoMarks indicates the target chat app does not support bot message reactions.
var ErrNoMarks = errors.New("This chat app does not support bot message reactions.")

// Mark adds or removes an emoji reaction on a message at aim, defaulting to the latest user message.
func (g *Gateway) Mark(ctx context.Context, profile, aim, message, emoji string, off bool) (Place, string, error) {
	cfg := g.settings(profile)
	link, chat, home, err := g.aimed(ctx, cfg, aim)
	if err != nil {
		return Place{}, "", err
	}
	platform := link.Platform
	place := Place{App: platform.Name, AppTitle: platform.Title, Chat: chat, Home: home, Target: target(platform, chat)}
	conn, err := link.connection()
	if err != nil {
		return place, "", fmt.Errorf("%s is not connected right now.", platform.Title)
	}
	reactor, ok := conn.(Reactor)
	if !ok {
		return place, "", ErrNoMarks
	}
	if message == "" {
		g.mu.Lock()
		routes := make([]*route, 0, len(g.routes))
		for _, r := range g.routes {
			routes = append(routes, r)
		}
		g.mu.Unlock()
		var newest time.Time
		for _, r := range routes {
			r.mu.Lock()
			if r.Profile == cfg.Profile() && r.Platform == platform.Name && r.Chat.ID == chat.ID && r.Chat.Thread == chat.Thread &&
				len(r.Taken) > 0 && !r.Updated.Before(newest) {
				message, newest = r.Taken[len(r.Taken)-1], r.Updated
			}
			r.mu.Unlock()
		}
		if message == "" {
			return place, "", fmt.Errorf("Provide a message ID to react to; no recent user message is known in that %s chat.", platform.Title)
		}
	}
	if off {
		err = reactor.Unreact(ctx, chat, message, emoji)
	} else {
		err = reactor.React(ctx, chat, message, emoji)
	}
	return place, message, err
}

// Conversation returns the session the chat at place talks to in profile and the chat's kind, or false when no chat of profile there
// has a session yet.
func (g *Gateway) Conversation(profile string, place Place) (session, kind string, ok bool) {
	g.mu.Lock()
	routes := make([]*route, 0, len(g.routes))
	for _, r := range g.routes {
		routes = append(routes, r)
	}
	g.mu.Unlock()
	var newest time.Time
	for _, r := range routes {
		r.mu.Lock()
		if r.Profile == profile && r.Platform == place.App && r.Chat.ID == place.Chat.ID && r.Chat.Thread == place.Chat.Thread &&
			r.Session != "" && r.moved == "" && !r.Updated.Before(newest) {
			session, kind, ok, newest = r.Session, cmp.Or(r.Chat.Kind, place.Chat.Kind, Direct), true, r.Updated
		}
		r.mu.Unlock()
	}
	return session, kind, ok
}
