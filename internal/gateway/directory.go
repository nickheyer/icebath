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

// How long an app is given to list its chats for a tool, how long what it listed is taken as it is, and what a session is told above
// something posted in its chat from elsewhere
const (
	listLimit  = 5 * time.Second
	listedFor  = time.Minute
	mirrorHead = "[You posted this in this chat from another session of yours. It is for you to know, in case it is answered here.]"
)

// What the host asks of the runs of sessions: where the answer of the run going on in a session is delivered once it ends, and a note
// in a session's transcript
type runs interface {
	Promised(session string) string
	Note(ctx context.Context, session, text string) error
}

// A place a message can be sent to on an app of the profile, as a tool that sends messages lists and names them
type Place struct {
	// Name of the app and what a person calls it
	App, AppTitle string
	Chat          Chat
	// The chat is the one results go to when a delivery names the app alone
	Home bool
	// What names the place where one is asked for: the app, a colon and the chat, with the thread after another colon where the app has
	// them
	Target string
}

// What names a chat of the app for a send, empty for a chat the app's own way of writing addresses can't name
func target(platform Platform, chat Chat) string {
	rest := chat.ID
	if chat.Thread != "" {
		rest += ":" + chat.Thread
	}
	if platform.Address != nil {
		// An app that reads addresses its own way names a chat by whatever it reads back as that chat
		if read := platform.Address(rest); read.ID != chat.ID || read.Thread != chat.Thread {
			if read = platform.Address(chat.ID); read.ID != chat.ID || chat.Thread != "" && read.Thread != chat.Thread {
				return ""
			}
			rest = chat.ID
		}
	}
	return platform.Name + ":" + rest
}

// The apps of the profile that are connected in this icebath, each with its connection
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

// The places of one app: its home chat, the chats the host talks in, and the chats the connection lists, each once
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

// The chats the connection lists, as far as the app tells, asked for anew once the ones known are a minute old, so a run of messages
// asks the app once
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
		// What was listed before still stands for a tool, and the app is asked again the next time
		l.Log().Debug().Err(err).Msg("The chats of an app could not be listed for a tool")
		return known
	}
	l.mu.Lock()
	l.listed, l.listedAt = chats, time.Now()
	l.mu.Unlock()
	return chats
}

// The places messages can be sent to on the apps of the profile that are connected, app by app: each app's home chat first, then the
// chats it is talked to in and the ones it lists, every app asked for its chats side by side with the others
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

// The places messages can be sent to on the app of the profile, as Places lists them, none while the app is not connected in this
// icebath: only that app is asked for its chats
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
		if !g.wanted(cfg, platform) {
			return nil, Chat{}, false, fmt.Errorf("%s is not set up or is turned off. Set it up in /settings chat apps.", platform.Title)
		}
		return nil, Chat{}, false, fmt.Errorf("%s is not connected in this icebath, so nothing can be sent there.", platform.Title)
	}
	if rest == "" {
		chat, err := g.address(cfg, platform, "")
		return link, chat, true, err
	}
	// A chat the app is known to have is taken as it is known, with what it is called and what kind it is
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
		return Chat{}, false, fmt.Errorf("%s has %d chats called %q: %s. Name the one meant by its id.", platform.Title, len(called), wanted,
			strs.And(targets))
	}
	chat, found, err := find(rest)
	if err != nil {
		return nil, Chat{}, false, err
	}
	// A thread may follow the name of a chat as it follows an id; a name begins with its mark, so it is cut at the colon on an app that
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
		return nil, Chat{}, false, fmt.Errorf("%s knows no chat called %q. List the places that can be sent to and name one of them.", platform.Title,
			rest)
	}
	chat, err = g.address(cfg, platform, rest)
	return link, chat, false, err
}

// What became of a message a tool sent
type Posted struct {
	// The place it went to, and whether that is the app's home chat, named by the app alone
	Place Place
	Sent  Sent
	// The answer of the session's run goes to the same place once the run ends, so nothing was posted
	Promised bool
	// The sessions of the chat were let know what was posted there
	Told bool
}

// Whether the answer of the run going on in the session will be delivered to the chat once the run ends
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

// Lets the sessions of a chat know what was posted there from another session, so what a person answers it with is understood: a chat
// of several people keeps it with what else was said there, and the session of any other chat has it noted in its transcript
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
			link.Log().Debug().Str("session", in).Err(err).Msg("A session was not told what was posted in its chat from elsewhere")
			continue
		}
		told = true
	}
	return told
}

// Posts text a session wrote to the place a target names on the profile's apps, as a tool the agent sends messages with does: an app
// alone for its home chat, or an app, a colon and a chat by its id or by what it is called, with a thread after another colon. The
// files the text names are files as the agent's commands see them. Nothing is posted where the answer of the session's run goes anyway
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
	// A post that started a thread, such as one in a forum, is told by that thread, where what is said next about it goes
	if out.Sent.Thread != "" && chat.Thread == "" {
		chat.Thread = out.Sent.Thread
		out.Place.Chat, out.Place.Target = chat, target(platform, chat)
	}
	// The sessions of the chat are told the words, and of the files only that some were sent
	said, files := g.media(link.Config, fetched)
	if said = strings.TrimSpace(said); said == "" && len(files) > 0 {
		said = "[Sent " + strs.Count(len(files), "file") + "]"
	}
	out.Told = g.mirrored(ctx, link, chat, session, out.Sent.IDs, said)
	return out, nil
}

// The app of the place can't mark messages, which a tool tells whoever asked by the app's name
var ErrNoMarks = errors.New("The chat app has no marks a bot can set on a message.")

// Marks a message of the place a target names with an emoji, or takes that mark off. With no message named it is the last one a
// person wrote in the chat that a session of the profile was sent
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
			return place, "", fmt.Errorf("Name the message to mark by its id: none that a person wrote in that chat of %s is known here.", platform.Title)
		}
	}
	if off {
		err = reactor.Unreact(ctx, chat, message, emoji)
	} else {
		err = reactor.React(ctx, chat, message, emoji)
	}
	return place, message, err
}
