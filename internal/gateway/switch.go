package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Sessions of a chat listed at once, and the most of a session's last reply shown as a chat goes back to it
const (
	earlierShown = 20
	recapLimit   = 600
)

// Word after /resume that lists every session of the profile, for a person who may approve others
const everySession = "all"

// Whether the sessions of the chat are those of every thread of it, as a chat of one person on an app with SharedThreads has them
func whole(link *Link, r *route) bool {
	return link.Platform.SharedThreads && cmp.Or(r.chat().Kind, Direct) == Direct
}

// Sessions the chat talked to before, the one last written in first: those of the same app, chat and thread, the thread left aside where
// the chat's sessions are those of every thread of it, and of the same person where the chat is one person's or keeps people apart. Asked
// for every one, the sessions of the whole profile, whatever they were started on
func (g *Gateway) earlier(ctx context.Context, link *Link, store sessions.Store, r *route, every bool) ([]*sessionsv1.Session, error) {
	filter := &sessionsv1.Filter{Profile: r.Profile, Limit: earlierShown}
	peer := g.peer(r)
	if !every {
		filter.Source, filter.ChatId, filter.UserId, filter.Limit = r.Platform, peer.GetChatId(), peer.GetUserId(), 0
	}
	listed, _, err := sessions.ListBare(ctx, store, filter)
	if err != nil {
		return nil, err
	}
	threads := !every && !whole(link, r)
	var out []*sessionsv1.Session
	for _, session := range listed {
		if session.GetEndReason() == sessions.EndCompression || threads && session.GetPeer().GetThreadId() != peer.GetThreadId() {
			continue
		}
		if out = append(out, session); len(out) == earlierShown {
			break
		}
	}
	return out, nil
}

// Sessions /resume goes back to as a person completes its line, the one last written in first, at most earlierShown: those the chat a chat
// app's session talks in went to before, else the sessions of the profile, none that a summary ended
func (g *Gateway) Resumable(ctx context.Context, cfg *config.Config, session string) ([]Resumable, error) {
	store, err := g.store(cfg)
	if err != nil {
		return nil, err
	}
	var listed []*sessionsv1.Session
	if link, r, ok := g.chatting(cfg.Profile(), session); ok {
		listed, err = g.earlier(ctx, link, store, r, false)
	} else {
		listed, _, err = sessions.ListBare(ctx, store, &sessionsv1.Filter{Profile: cfg.Profile(), Limit: earlierShown * 2})
	}
	if err != nil {
		return nil, err
	}
	var out []Resumable
	for _, one := range listed {
		if one.GetEndReason() != sessions.EndCompression && len(out) < earlierShown {
			out = append(out, Resumable{ID: one.GetId(), Title: titled(one), Messages: int(one.GetMessages())})
		}
	}
	return out, nil
}

// Whether the one who wrote may go back to any session of the profile from this chat: an approver of the app, in a chat of their own
func (g *Gateway) approver(link *Link, r *route, from Person) bool {
	return cmp.Or(r.chat().Kind, Direct) == Direct && g.access.Approver(link.Config, link.Platform.Name, from.ID)
}

// What a session is called in a list: its title, or the start of its id when it has none
func titled(session *sessionsv1.Session) string {
	return cmp.Or(strings.TrimSpace(session.GetTitle()), "Session "+strs.Head(session.GetId(), 8))
}

// Answers /resume and /sessions typed in the chat a session of the profile talks to, in that chat: with nothing after it, the sessions the
// chat can go back to, and with a number of that list, a title or an id, the chat going back to that session
func (g *Gateway) Resume(ctx context.Context, cfg *config.Config, session, argument string) error {
	link, r, ok := g.chatting(cfg.Profile(), session)
	if !ok {
		return ErrNoChat
	}
	agent, ok := g.agent()
	if !ok {
		return ErrNoAgent
	}
	r.mu.Lock()
	from := r.User
	r.mu.Unlock()
	return g.back(ctx, link, r, agent, from, strings.TrimSpace(argument))
}

// The sessions the chat can go back to, or the chat going back to the one the argument names, as the person who wrote asked
func (g *Gateway) back(ctx context.Context, link *Link, r *route, agent Agent, from Person, argument string) error {
	store, err := g.store(link.Config)
	if err != nil {
		return err
	}
	every := false
	if first, rest, _ := strings.Cut(argument, " "); strings.EqualFold(first, everySession) {
		if !g.approver(link, r, from) {
			g.brief(ctx, link, r, "Only an approver sees every session, in a chat of their own with the bot. Type /resume to see the sessions of this chat.")
			return nil
		}
		every, argument = true, strings.TrimSpace(rest)
	}
	listed, err := g.earlier(ctx, link, store, r, every)
	if err != nil {
		return err
	}
	r.mu.Lock()
	current := r.Session
	r.mu.Unlock()
	if argument == "" {
		g.brief(ctx, link, r, listing(listed, current, every, func(session string) bool { return g.held(session, r) }))
		return nil
	}
	target, refusal := g.pick(ctx, link, store, r, from, listed, argument)
	if refusal != "" {
		g.brief(ctx, link, r, refusal)
		return nil
	}
	if target.GetId() == current {
		g.brief(ctx, link, r, "This chat talks to "+titled(target)+" already.")
		return nil
	}
	if g.held(target.GetId(), r) {
		g.brief(ctx, link, r, titled(target)+" is in use in another chat. Start that chat over with /new there, then go back to the session here.")
		return nil
	}
	if target.GetEnded() != nil {
		if err := store.Reopen(ctx, target.GetId()); err != nil {
			return err
		}
	}
	if err := g.bind(ctx, link, r, store, target.GetId()); err != nil {
		return err
	}
	// The session belongs to this chat from now on, so the chat finds it again by itself
	platform := r.Platform
	if err := store.Update(ctx, target.GetId(), sessions.Change{Surface: &platform, Peer: g.peer(r)}); err != nil {
		return err
	}
	if err := agent.Leave(ctx, current, target.GetId(), sessions.EndSwitch); err != nil && !errors.Is(err, sessions.ErrNotFound) {
		link.Log().Warn().Str("session", current).Err(err).Msg("The session a chat left did not end cleanly")
	}
	g.followed(link, r, true)
	g.tell(ctx, link, r, "This chat goes on in "+titled(target)+"."+g.recap(ctx, store, target.GetId()))
	return nil
}

// The session an answer to /resume names: the one at a number of the list shown, else the one a title or an id names among the sessions
// the one who wrote may go back to; or what to tell them when it names none of those
func (g *Gateway) pick(ctx context.Context, link *Link, store sessions.Store, r *route, from Person, listed []*sessionsv1.Session,
	argument string) (*sessionsv1.Session, string) {
	if n, err := strconv.Atoi(argument); err == nil && len(argument) <= 3 {
		if n < 1 || n > len(listed) {
			return nil, fmt.Sprintf("There is no session %d in the list. Type /resume to see the list.", n)
		}
		return listed[n-1], ""
	}
	for _, session := range listed {
		if session.GetId() == argument || strings.EqualFold(strings.TrimSpace(session.GetTitle()), argument) {
			return session, ""
		}
	}
	found, err := store.Resolve(ctx, r.Profile, argument)
	if err != nil || found == nil {
		return nil, "No session of this chat is called " + argument + ". Type /resume to see those there are."
	}
	// A session of another chat or of the terminal is only an approver's to take over; one of another thread of a chat whose sessions are
	// those of every thread of it is the chat's own
	peer := g.peer(r)
	own := sessions.Surface(found) == strings.ToLower(r.Platform) && found.GetPeer().GetChatId() == peer.GetChatId() &&
		(whole(link, r) || found.GetPeer().GetThreadId() == peer.GetThreadId()) && (peer.GetUserId() == "" || found.GetPeer().GetUserId() == peer.GetUserId())
	if !own && !g.approver(link, r, from) {
		return nil, "No session of this chat is called " + argument + ". Type /resume to see those there are."
	}
	return found, ""
}

// Whether another chat this icebath knows talks to the session
func (g *Gateway) held(session string, but *route) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, other := range g.routes {
		if other == but {
			continue
		}
		other.mu.Lock()
		same := other.Session == session
		other.mu.Unlock()
		if same {
			return true
		}
	}
	return false
}

// The sessions a chat can go back to, as lines with a number each, one another chat talks to said so
func listing(listed []*sessionsv1.Session, current string, every bool, held func(session string) bool) string {
	if len(listed) == 0 {
		return "This chat has no earlier session to go back to."
	}
	var b strings.Builder
	if every {
		b.WriteString("Your sessions, the one last written in first:\n")
	} else {
		b.WriteString("Sessions of this chat, the one last written in first:\n")
	}
	for i, session := range listed {
		fmt.Fprintf(&b, "%d. %s, %s", i+1, titled(session), strs.Count(int(session.GetMessages()), "message"))
		switch {
		case session.GetId() == current:
			b.WriteString(", the one this chat talks to now")
		case held(session.GetId()):
			b.WriteString(", in use in another chat")
		}
		b.WriteString("\n")
	}
	b.WriteString("Type /resume and a number to go back to one.")
	return b.String()
}

// The last thing the agent said in the session, as lines after what a chat is told as it goes back there, empty when it said nothing
func (g *Gateway) recap(ctx context.Context, store sessions.Store, session string) string {
	if said := lastSaid(ctx, store, session); said != "" {
		return " The last thing said there:\n\n" + strs.Clip(said, recapLimit)
	}
	return ""
}

// The last thing the agent said in the session, empty when it said nothing
func lastSaid(ctx context.Context, store sessions.Store, session string) string {
	messages, err := store.Messages(ctx, session, sessions.Display)
	if err != nil {
		return ""
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if text := strings.TrimSpace(messages[i].GetText()); messages[i].GetRole() == sessionsv1.Role_ROLE_ASSISTANT && text != "" {
			return text
		}
	}
	return ""
}

// Most of the last thing said in a session that a list of sessions an app shows itself holds
const resumableLast = 100

// A session a chat can go back to with /resume, as an app shows it in a list of its own, such as Telegram's /topic
type Resumable struct {
	ID, Title string
	// Messages it holds, and the start of the last thing said in it on one line, empty when nothing was
	Messages int
	Last     string
	// The chat talks to it now, or another chat does, so it goes on here only once that one started over
	Current, Held bool
}

// The sessions the person can go back to with /resume in the chat of the connection's app, the one last written in first, as /resume lists
// them there: on an app with SharedThreads, those of every thread of the person's chat. For an app that lists them its own way, such as
// with the status of a command of its own; none for a connection no host keeps
func (l *Link) Resumable(ctx context.Context, chat Chat, person Person) ([]Resumable, error) {
	g := l.host
	if g == nil {
		return nil, nil
	}
	store, err := g.store(l.Config)
	if err != nil {
		return nil, err
	}
	key := g.key(l, chat, person)
	g.mu.Lock()
	r := g.routes[key]
	g.mu.Unlock()
	if r == nil {
		r = &route{Key: key, Profile: l.Profile(), Platform: l.Platform.Name, Chat: chat, User: person,
			Personal: personal(l.Config, chat) && person.ID != ""}
	}
	listed, err := g.earlier(ctx, l, store, r, false)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	current := r.Session
	r.mu.Unlock()
	out := make([]Resumable, 0, len(listed))
	for _, session := range listed {
		out = append(out, Resumable{ID: session.GetId(), Title: titled(session), Messages: int(session.GetMessages()),
			Last: strs.Clip(strs.Line(lastSaid(ctx, store, session.GetId())), resumableLast), Current: session.GetId() == current,
			Held: session.GetId() != current && g.held(session.GetId(), r)})
	}
	return out, nil
}
