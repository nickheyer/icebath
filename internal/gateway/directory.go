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

// How long an app may take to list its chats for a tool, how long a listing stays valid, and the header a session sees above a post
// that reached its chat from another session
const (
	listLimit  = 5 * time.Second
	listedFor  = time.Minute
	mirrorHead = "[You posted this in this chat from one of your other sessions. It is background, in case someone answers it here.]"
)

// Session run queries the host makes: where the answer from the current run in a session goes once the run ends, and notes in the
// session transcript
type runs interface {
	Promised(session string) string
	Note(ctx context.Context, session, text string) error
}

// A destination for messages on a profile app, in the form a messaging tool lists and addresses it
type Place struct {
	// App name and the title a user knows the app by
	App, AppTitle string
	Chat          Chat
	// The chat is the home chat, which receives results when a delivery gives only the app
	Home bool
	// The address a tool gives for the place: the app, a colon and the chat, with the thread after another colon on apps with threads
	Target string
}

// Send address for an app chat. Empty when the app address format can't express the chat
func target(platform Platform, chat Chat) string {
	rest := chat.ID
	if chat.Thread != "" {
		rest += ":" + chat.Thread
	}
	if platform.Address != nil {
		// For an app with its own address format, the address is the text that the app reads back as that chat
		if read := platform.Address(rest); read.ID != chat.ID || read.Thread != chat.Thread {
			if read = platform.Address(chat.ID); read.ID != chat.ID || chat.Thread != "" && read.Thread != chat.Thread {
				return ""
			}
			rest = chat.ID
		}
	}
	return platform.Name + ":" + rest
}

// The profile apps connected in this icebath, each with its connection
func (g *Gateway) connected(cfg *config.Config) []*Link {
	var out []*Link
	for _, platform := range g.Platforms(cfg) {
		if !Wanted(cfg, platform) {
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

// Destinations on one app: its home chat, the chats the host talks in, and the chats the connection lists, each once
func (g *Gateway) reachable(ctx context.Context, cfg *config.Config, link *Link) []Place {
	platform := link.Platform
	var out []Place
	add := func(chat Chat, home bool) {
		if chat.ID == "" {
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
	if home := strings.TrimSpace(cfg.GetString(gatewayconfig.Home(platform.Name))); home != "" {
		if chat, err := g.address(cfg, platform, home); err == nil {
			add(chat, true)
		}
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
		if r.Profile == cfg.Profile() && r.Platform == platform.Name {
			talked = append(talked, r.Chat)
		}
		r.mu.Unlock()
	}
	slices.SortFunc(talked, func(a, b Chat) int {
		return cmp.Or(cmp.Compare(strings.ToLower(cmp.Or(a.Title, a.ID)), strings.ToLower(cmp.Or(b.Title, b.ID))), cmp.Compare(a.ID, b.ID),
			cmp.Compare(a.Thread, b.Thread))
	})
	for _, chat := range talked {
		add(chat, false)
	}
	for _, chat := range link.chats(ctx) {
		add(chat, false)
	}
	return out
}

// The chats the connection lists, as far as the app reports them. The list is requested again once it is a minute old, so a burst of
// messages queries the app once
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
		// The previous listing remains valid for a tool, and the app is queried again the next time
		l.Log().Debug().Err(err).Msg("An app's chats could not be listed for a tool")
		return known
	}
	l.mu.Lock()
	l.listed, l.listedAt = chats, time.Now()
	l.mu.Unlock()
	return chats
}

// Message destinations on the connected profile apps, app by app: each app home chat first, then the chats the host talks in and the
// chats the app lists. All apps are queried for their chats in parallel
func (g *Gateway) Places(ctx context.Context, profile string) []Place {
	cfg := g.settings(profile)
	links := g.connected(cfg)
	found := make([][]Place, len(links))
	var asks sync.WaitGroup
	for i, link := range links {
		asks.Go(func() { found[i] = g.reachable(ctx, cfg, link) })
	}
	asks.Wait()
	var out []Place
	for _, places := range found {
		out = append(out, places...)
	}
	return out
}

// Message destinations on one profile app in the Places format. Nil while the app is not connected in this icebath. Only that app is
// queried for its chats
func (g *Gateway) PlacesOf(ctx context.Context, profile string, platform Platform) []Place {
	cfg := g.settings(profile)
	if !Wanted(cfg, platform) {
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

// The app and the chat a target names: an app alone for its home chat, or an app, a colon and a chat, which is named by its id, or by
// what it is called where the app knows one chat by that name
func (g *Gateway) aimed(ctx context.Context, cfg *config.Config, aim string) (*Link, Chat, bool, error) {
	name, rest, _ := strings.Cut(strings.TrimSpace(aim), ":")
	name, rest = strings.TrimSpace(name), strings.TrimSpace(rest)
	platform, ok := g.Platform(cfg, name)
	if !ok || name == "" {
		var known []string
		for _, link := range g.connected(cfg) {
			known = append(known, link.Platform.Name)
		}
		if len(known) == 0 {
			return nil, Chat{}, false, fmt.Errorf("There is no chat app named %q, and none is connected.", name)
		}
		return nil, Chat{}, false, fmt.Errorf("There is no chat app named %q. The ones connected are %s.", name, strs.And(known))
	}
	link, ok := g.linked(cfg.Profile(), platform.Name)
	if !ok {
		if !Wanted(cfg, platform) {
			return nil, Chat{}, false, fmt.Errorf("%s is not set up or is turned off. Set it up in /settings chat apps.", platform.Title)
		}
		return nil, Chat{}, false, fmt.Errorf("%s is not connected in this icebath, so nothing can be sent there.", platform.Title)
	}
	if rest == "" {
		chat, err := g.address(cfg, platform, "")
		return link, chat, true, err
	}
	// A known app chat keeps its known details, including its title and kind
	places := g.reachable(ctx, cfg, link)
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
		return Chat{}, false, fmt.Errorf("%s has %d chats called %q: %s. Use the chat's id instead.", platform.Title, len(called), wanted,
			strs.And(targets))
	}
	chat, found, err := find(rest)
	if err != nil {
		return nil, Chat{}, false, err
	}
	// A thread may follow the name of a chat as it follows an id. A name begins with its mark, so it is cut at the colon on an app that
	// reads its addresses its own way too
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
		return nil, Chat{}, false, fmt.Errorf("%s has no known chat called %q. List the available targets, then use one of them.", platform.Title,
			rest)
	}
	chat, err = g.address(cfg, platform, rest)
	return link, chat, false, err
}

// The outcome for a message a tool sent
type Posted struct {
	// The destination, and whether it is the app home chat, which a target with only the app name reaches
	Place Place
	Sent  Sent
	// The answer from the session run goes to the same destination once the run ends, so nothing was posted
	Promised bool
	// The chat sessions learned what was posted there
	Told bool
}

// Whether the answer from the current run in the session goes to the chat once the run ends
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

// Shares a post from another session with the chat sessions, which gives context to any reply: a group chat keeps the post with its
// other recent messages, and any other chat session gets a note in its transcript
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
			link.Log().Debug().Str("session", in).Err(err).Msg("A session was not notified about a post to its chat from elsewhere")
			continue
		}
		told = true
	}
	return told
}

// Posts text a session wrote to the destination a target gives on the profile apps, the way the agent messaging tool does: an app name
// for its home chat, or an app, a colon and a chat by ID or title, with a thread after another colon. File paths in the text are
// paths the agent commands see. Nothing is posted when the answer from the session run goes to that destination anyway
func (g *Gateway) Post(ctx context.Context, profile, session, aim, markdown string) (Posted, error) {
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
	fetched := g.fetched(ctx, cfg, session, markdown)
	if out.Sent, err = g.post(ctx, link, chat, fetched, "", false); err != nil {
		return out, err
	}
	// A post that started a thread, for example in a forum, reports that thread, where the conversation about it continues
	if out.Sent.Thread != "" && chat.Thread == "" {
		chat.Thread = out.Sent.Thread
		out.Place.Chat, out.Place.Target = chat, target(platform, chat)
	}
	// The chat sessions get the text, and for files only a note that some were sent
	said, files := g.media(link.Config, fetched)
	if said = strings.TrimSpace(said); said == "" && len(files) > 0 {
		said = "[Sent " + strs.Count(len(files), "file") + "]"
	}
	out.Told = g.mirrored(ctx, link, chat, session, out.Sent.IDs, said)
	return out, nil
}

// The destination app can't mark messages. A tool reports this to the caller with the app name
var ErrNoMarks = errors.New("The chat app has no marks a bot can set on a message.")

// Marks a message at the destination a target gives with an emoji, or removes that mark. Without a message ID, it marks the latest
// message a user wrote in that chat that a profile session received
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
			return place, "", fmt.Errorf("Give the message id to mark. No user message from that %s chat is known here.", platform.Title)
		}
	}
	if off {
		err = reactor.Unreact(ctx, chat, message, emoji)
	} else {
		err = reactor.React(ctx, chat, message, emoji)
	}
	return place, message, err
}
