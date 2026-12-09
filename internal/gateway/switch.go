package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/memlock"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// earlierShown is the number of a chat's most recent sessions that /resume lists.
const earlierShown = 20

// Word after /resume that lists every session of the profile, for a user who may approve others
const everySession = "all"

// Whether the sessions of the chat are those of every thread of it, as a chat of one person on an app with SharedThreads has them
func whole(link *Link, r *route) bool {
	return link.Platform.SharedThreads && cmp.Or(r.chat().Kind, Direct) == Direct
}

// Sessions the chat talked to before, the one last written in first: those of the same app, chat and thread, the thread left aside where
// the chat's sessions are those of every thread of it, and of the same person where the chat is one user's or keeps people apart. Asked
// for every one, the sessions of the whole profile, whatever they were started on
func (g *Gateway) earlier(ctx context.Context, link *Link, store sessions.Store, r *route, every bool) ([]*sessionsv1.Session, error) {
	filter := &sessionsv1.Filter{Profile: r.Profile, Limit: earlierShown}
	r.mu.Lock()
	peer := g.peer(r)
	r.mu.Unlock()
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

// Sessions /resume goes back to as a user completes its line, the one last written in first, at most earlierShown: those the chat a chat
// app's session talks in went to before, otherwise the sessions of the profile, none that a summary ended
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

// approver reports whether the writer may go back to any of the profile's sessions from this chat: an app approver, in a direct chat.
func (g *Gateway) approver(link *Link, r *route, from Person) bool {
	return cmp.Or(r.chat().Kind, Direct) == Direct && g.access.Approver(link.Config, link.Platform.Name, from.ID)
}

// titled returns a session's name in a list: its title, or its id when it has no title.
func titled(session *sessionsv1.Session) string {
	return cmp.Or(strings.TrimSpace(session.GetTitle()), "Session "+session.GetId())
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

// The sessions the chat can go back to, or the chat going back to the one the argument names, as the user who wrote asked
func (g *Gateway) back(ctx context.Context, link *Link, r *route, agent Agent, from Person, argument string) error {
	store, err := g.store(link.Config)
	if err != nil {
		return err
	}
	every := false
	if first, rest, _ := strings.Cut(argument, " "); strings.EqualFold(first, everySession) {
		if !g.approver(link, r, from) {
			g.brief(ctx, link, r, "Only an approver can list every session, and only in a direct chat with the bot. Type /resume to see this chat's sessions.")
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
	// A session talks in one topic at a time, so a topic never takes up one that another topic is bound to
	if refusal, err := g.topicTaken(ctx, store, r, target.GetId()); err != nil || refusal != "" {
		if err == nil {
			g.brief(ctx, link, r, refusal)
		}
		return err
	}
	if target.GetEnded() != nil {
		if err := store.Reopen(ctx, target.GetId()); err != nil {
			return err
		}
	}
	// A session an agent started for a task becomes the chat's own before the chat takes it
	if err := chatOwned(ctx, store, target); err != nil {
		return err
	}
	if err := g.bind(ctx, link, r, store, target.GetId()); err != nil {
		return err
	}
	// The session belongs to this chat from now on, so the chat finds it again by itself, and a local conversation it continues moves here
	if err := g.stampPeer(ctx, link, r, store, target.GetId()); err != nil {
		return err
	}
	// A topic that took up an earlier session is bound to it as restored
	if err := g.topicBound(ctx, link.Config, r, sessions.TopicRestored); err != nil && !errors.Is(err, sessions.ErrNotFound) {
		link.Log().Warn().Str("session", target.GetId()).Err(err).Msg("A topic could not be bound to the session it took up")
	}
	if err := agent.Leave(ctx, current, target.GetId(), sessions.EndSwitch); err != nil && !errors.Is(err, sessions.ErrNotFound) {
		link.Log().Warn().Str("session", current).Err(err).Msg("A chat's previous session did not end cleanly")
	}
	used(ctx, link, store, target.GetId())
	g.followed(link, r, true)
	g.tell(ctx, link, r, "This chat continues in "+titled(target)+"."+g.recap(ctx, store, target.GetId()))
	return nil
}

// The session an answer to /resume names: the one at a number of the list shown, otherwise the one a title or an id names among the
// sessions the one who wrote may go back to. Or what to tell them when it names none of those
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
		return nil, "This chat has no session called " + argument + ". Type /resume to list them."
	}
	// A session of another chat or of the terminal is only an approver's to take over. One of another thread of a chat whose sessions are
	// those of every thread of it is the chat's own
	r.mu.Lock()
	peer := g.peer(r)
	r.mu.Unlock()
	own := sessions.Surface(found) == strings.ToLower(r.Platform) && found.GetPeer().GetChatId() == peer.GetChatId() &&
		(whole(link, r) || found.GetPeer().GetThreadId() == peer.GetThreadId()) && (peer.GetUserId() == "" || found.GetPeer().GetUserId() == peer.GetUserId())
	if !own && !g.approver(link, r, from) {
		return nil, "This chat has no session called " + argument + ". Type /resume to list them."
	}
	return found, ""
}

// Whether another chat this icebath knows talks to the session
func (g *Gateway) held(session string, but *route) bool {
	g.mu.Lock()
	routes := make([]*route, 0, len(g.routes))
	for _, other := range g.routes {
		routes = append(routes, other)
	}
	g.mu.Unlock()
	for _, other := range routes {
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
		b.WriteString("This chat's sessions, most recent first:\n")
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

// recap returns the agent's full last reply in the session, as lines after the message a chat sees when it goes back there. It is empty
// when the agent has not replied.
func (g *Gateway) recap(ctx context.Context, store sessions.Store, session string) string {
	if said := lastSaid(ctx, store, session); said != "" {
		return " The last thing said there:\n\n" + said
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

// Resumable is a session a chat can go back to with /resume, for an app that lists sessions its own way, such as Telegram's /topic.
type Resumable struct {
	ID, Title string
	// Messages is its message count, and Last is the agent's full last reply on one line. Last is empty when the agent has not replied.
	Messages int
	Last     string
	// Preview is the first thing the user wrote there on one line, filled by Unbound and empty when the user wrote nothing
	Preview string
	// The chat talks to it now, or another chat does, so it goes on here only once that one started over
	Current, Held bool
}

// Resumable returns the sessions the user can go back to with /resume in the connection app's chat, most recently written first, in the
// /resume order: on an app with SharedThreads, the sessions from every thread in the user's chat. It is for an app that lists them its own
// way, such as with its own command's status. A connection without a host gets an empty list.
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
			Personal: personal(l.Config, chat) && person.ID != "", mu: memlock.New("route")}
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
			Last: strs.Line(lastSaid(ctx, store, session.GetId())), Current: session.GetId() == current,
			Held: session.GetId() != current && g.held(session.GetId(), r)})
	}
	return out, nil
}

// Unbound returns the person's sessions on the connection's app that a topic can take up, at most limit, the most recently active first:
// none that a topic is bound to, none that a chat of the app talks to now, and none that a summary ended, each with its first prompt as
// its preview. The session store decides it in one read, so the list is whole whether or not the other chats are connected. A
// connection without a host, a person without an id or a limit of 0 gets an empty list, and a negative limit lists every such session.
func (l *Link) Unbound(ctx context.Context, person Person, limit int) ([]Resumable, error) {
	g := l.host
	if g == nil || person.ID == "" || limit == 0 {
		return nil, nil
	}
	store, err := g.store(l.Config)
	if err != nil {
		return nil, err
	}
	listed, err := store.Unbound(ctx, l.Profile(), l.Platform.Name, person.ID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]Resumable, 0, len(listed))
	for _, session := range listed {
		out = append(out, Resumable{ID: session.GetId(), Title: titled(session), Messages: int(session.GetMessages()), Preview: session.GetPreview()})
	}
	return out, nil
}

// Topics returns the topic tables the profile's session store keeps for the connection's app, false when it keeps none for it, when the
// connection has no host, or when the profile's session store can't be found.
func (l *Link) Topics() (sessions.TopicStore, bool) {
	if l.host == nil {
		return nil, false
	}
	store, err := l.host.store(l.Config)
	if err != nil {
		return nil, false
	}
	return store.Routing().Topics(l.Platform.Name)
}

// BindTopics binds each topic of the direct chat that a chat of the connection talks in, or only the one topic chat names, to the session
// it talks to now, where the person turned topics on in the chat, as the save of each chat does. It is for an app that turned topics on
// in a chat whose topics talk to sessions already. A connection without a host binds nothing.
func (l *Link) BindTopics(ctx context.Context, chat Chat) error {
	g := l.host
	if g == nil {
		return nil
	}
	g.mu.Lock()
	routes := make([]*route, 0, len(g.routes))
	for _, r := range g.routes {
		routes = append(routes, r)
	}
	g.mu.Unlock()
	var found []*route
	for _, r := range routes {
		r.mu.Lock()
		same := r.Profile == l.Profile() && r.Platform == l.Platform.Name && r.Chat.ID == chat.ID && r.Chat.Thread != "" &&
			(chat.Thread == "" || r.Chat.Thread == chat.Thread)
		r.mu.Unlock()
		if same {
			found = append(found, r)
		}
	}
	var failed []error
	for _, r := range found {
		if err := g.topicBound(ctx, l.Config, r, ""); err != nil && !errors.Is(err, sessions.ErrNotFound) {
			failed = append(failed, err)
		}
	}
	return errors.Join(failed...)
}

// keptScope returns the session store scope that keeps the records of the kind for the app
func keptScope(platform, kind string) string {
	return platform + "/kept/" + kind
}

// Records returns the records of the kind that the connection keeps of its chats in the profile's session store, by the key each was kept
// under, which a profile renamed or removed takes with it. A connection without a host keeps none.
func (l *Link) Records(ctx context.Context, kind string) (map[string]string, error) {
	g := l.host
	if g == nil {
		return nil, nil
	}
	store, err := g.store(l.Config)
	if err != nil {
		return nil, err
	}
	found, err := store.Routes(ctx, keptScope(l.Platform.Name, kind))
	if err != nil {
		return nil, err
	}
	own := sessions.ChatKey(l.Profile(), l.Platform.Name) + ":"
	out := map[string]string{}
	for key, entry := range found {
		if rest, ok := strings.CutPrefix(key, own); ok && rest != "" {
			out[rest] = entry
		}
	}
	return out, nil
}

// Record keeps the entry, a JSON text, under the key among the connection's records of the kind, and an empty entry deletes the record. The
// write goes through when the caller's context ends. A connection without a host keeps nothing.
func (l *Link) Record(ctx context.Context, kind, key, entry string) error {
	g := l.host
	if g == nil || key == "" {
		return nil
	}
	store, err := g.store(l.Config)
	if err != nil {
		return err
	}
	scope, full := keptScope(l.Platform.Name, kind), sessions.ChatKey(l.Profile(), l.Platform.Name, key)
	if entry == "" {
		return store.DeleteRoute(context.WithoutCancel(ctx), scope, full)
	}
	return store.SetRoute(context.WithoutCancel(ctx), scope, full, entry)
}

// topicTaken returns what a topic of a direct chat is told when the session it would take up is bound to another topic, and empty when
// it may take it: an app without topic tables, a chat outside a topic and a session no topic or this topic is bound to are free.
func (g *Gateway) topicTaken(ctx context.Context, store sessions.Store, r *route, session string) (string, error) {
	r.mu.Lock()
	chat, profile, platform := r.Chat, r.Profile, r.Platform
	r.mu.Unlock()
	if chat.Thread == "" || cmp.Or(chat.Kind, Direct) != Direct {
		return "", nil
	}
	topics, ok := store.Routing().Topics(platform)
	if !ok {
		return "", nil
	}
	held, err := topics.SessionTopic(ctx, session)
	if err != nil || held == nil {
		return "", err
	}
	if held.Profile == sessions.TopicProfile(profile) && held.Chat == chat.ID && held.Thread == chat.Thread {
		return "", nil
	}
	return (&sessions.TopicLinked{Session: session}).Error(), nil
}

// topicBound binds the topic of a direct chat the route is in to the session it talks to now, where the app keeps topic tables and the
// person turned topics on in the chat: a session bound to another topic of the profile moves here, as the route is what the chat talks
// to. Mode empty keeps a binding that names the session already as it is and binds any other session as TopicAuto, and TopicRestored
// marks the binding so. The bind compares against the binding it read, so a bind that another one overtook writes nothing.
func (g *Gateway) topicBound(ctx context.Context, cfg *config.Config, r *route, mode string) error {
	r.mu.Lock()
	chat, user, key, session, profile, platform := r.Chat, r.User.ID, r.Key, r.Session, r.Profile, r.Platform
	r.mu.Unlock()
	if chat.Thread == "" || session == "" || cmp.Or(chat.Kind, Direct) != Direct {
		return nil
	}
	store, err := g.store(cfg)
	if err != nil {
		return err
	}
	topics, ok := store.Routing().Topics(platform)
	if !ok {
		return nil
	}
	held, err := topics.Topic(ctx, profile, chat.ID, chat.Thread)
	if err != nil {
		return err
	}
	if held != nil && held.Session == session && (mode == "" || held.Mode == mode) {
		return nil
	}
	if on, err := topics.TopicsOn(ctx, profile, chat.ID, user); err != nil || !on {
		return err
	}
	bind := sessions.TopicBind{Profile: profile, Chat: chat.ID, Thread: chat.Thread, User: user, Key: key, Session: session,
		Mode: cmp.Or(mode, sessions.TopicAuto), Move: true}
	if held != nil {
		bind.Expected = held.Session
	}
	_, err = topics.BindTopic(ctx, bind)
	return err
}

// topicKept binds the topic the route is in to its session as topicBound does, for the save of a route, which goes on whatever the bind
// answers: a failure is logged, and a session deleted meanwhile has nothing to bind.
func (g *Gateway) topicKept(ctx context.Context, cfg *config.Config, r *route) {
	if err := g.topicBound(ctx, cfg, r, ""); err != nil && !errors.Is(err, sessions.ErrNotFound) {
		r.mu.Lock()
		chat, thread := r.Chat.ID, r.Chat.Thread
		r.mu.Unlock()
		log.Warn().Str("chat", chat).Str("thread", thread).Err(err).Msg("A topic could not be bound to the session its chat talks to")
	}
}
