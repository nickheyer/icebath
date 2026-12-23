package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/memlock"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// earlierShown is the maximum number of recent sessions listed by /resume.
const earlierShown = 20

// whole reports whether a direct chat shares sessions across all threads on platforms with SharedThreads.
func whole(link *Link, r *route) bool {
	return link.Platform.SharedThreads && cmp.Or(r.chat().Kind, Direct) == Direct
}

// earlier returns up to earlierShown recent sessions for r (or the entire profile when every is true),
// excluding compression intermediates.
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

// Resumable returns up to earlierShown recent non-compression sessions for /resume completion.
func (g *Gateway) Resumable(ctx context.Context, cfg *config.Config, session string) ([]Resumable, error) {
	store, err := g.store(cfg)
	if err != nil {
		return nil, err
	}
	var listed []*sessionsv1.Session
	if link, r, ok := g.chatting(cfg.Profile(), session); ok {
		listed, err = g.earlier(ctx, link, store, r, false)
	} else {
		// A caller no chat is linked to is offered the sessions its /resume lists (ResumeApart), without those run inside other work.
		listed, _, err = sessions.ListBare(ctx, store, &sessionsv1.Filter{Profile: cfg.Profile(), Limit: earlierShown * 2,
			ExcludeSources: surface.Inner()})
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

// approver reports whether from is a platform approver in a direct chat.
func (g *Gateway) approver(link *Link, r *route, from Person) bool {
	return cmp.Or(r.chat().Kind, Direct) == Direct && g.access.Approver(link.Config, link.Platform.Name, from.ID)
}

// titled returns session's display title, or a fallback ID label.
func titled(session *sessionsv1.Session) string {
	return cmp.Or(strings.TrimSpace(session.GetTitle()), "Session "+session.GetId())
}

// apartShown caps the sessions ResumeApart lists.
const apartShown = 15

// ResumeApart handles /resume and /sessions for a caller on session that no chat is linked to, such as an icebath client. It reads
// the argument as a chat's /resume does (sessions.ParsePick): with none, or with only the listing words all, full and list, it lists
// the newest sessions of cfg's profile, numbered, and search <words> lists the ones that match. With a number from that listing, an ID
// or a title it finds that session and returns its ID, which the caller's client opens.
func (g *Gateway) ResumeApart(ctx context.Context, cfg *config.Config, session, argument string) (said, found string, err error) {
	store, err := g.store(cfg)
	if err != nil {
		return "", "", err
	}
	ask := sessions.ParsePick(argument)
	// A caller no chat is linked to has no chat's sessions to keep to, so its listing always spans the whole profile.
	ask.All = true
	filter := &sessionsv1.Filter{Profile: cfg.Profile(), Limit: apartShown * 4, Search: strings.TrimSpace(ask.Search),
		ExcludeSources: surface.Inner()}
	listed, _, err := sessions.ListBare(ctx, store, filter)
	if err != nil {
		return "", "", err
	}
	listed = slices.DeleteFunc(listed, func(one *sessionsv1.Session) bool { return one.GetEndReason() == sessions.EndCompression })
	rows := sessions.Pickable(listed, session, ask, true, apartShown)
	if ask.Target == "" {
		return apartListing(cfg.Profile(), rows, ask), "", nil
	}
	opened := func(picked *sessionsv1.Session) (string, string, error) {
		return titled(picked) + " (" + picked.GetId() + "), " + strs.Count(int(picked.GetMessages()), "message") + ".", picked.GetId(), nil
	}
	// A number picks a row of the listing a bare /resume shows, counted without the caller's own session as that listing numbers them.
	if n, err := strconv.Atoi(ask.Target); err == nil && len(ask.Target) <= 3 {
		var numbered []*sessionsv1.Session
		for _, row := range rows {
			if !row.Current {
				numbered = append(numbered, row.Session)
			}
		}
		if n < 1 || n > len(numbered) {
			return "", "", fmt.Errorf("Session %d is not in the list. /resume lists the newest sessions of profile %s.", n, cfg.Profile())
		}
		return opened(numbered[n-1])
	}
	// A listed session is named by its ID or its title in any letter case, as in a chat; any other goes to the store.
	for _, row := range rows {
		if row.Session.GetId() == ask.Target || strings.EqualFold(strings.TrimSpace(row.Session.GetTitle()), ask.Target) {
			return opened(row.Session)
		}
	}
	picked, err := store.Resolve(ctx, cfg.Profile(), ask.Target)
	if errors.Is(err, sessions.ErrNotFound) {
		return "", "", fmt.Errorf("No session of profile %s has the ID or title %s. /resume lists the newest ones.", cfg.Profile(),
			strs.Typed(ask.Target))
	}
	if err != nil {
		return "", "", err
	}
	return opened(picked)
}

// apartListing words the sessions ResumeApart lists for profile: the caller's own session marked, the others numbered for /resume.
func apartListing(profile string, rows []sessions.Picked, ask sessions.PickAsk) string {
	if len(rows) == 0 {
		if ask.Searching {
			return "No session of profile " + profile + " matches " + strs.Typed(strings.TrimSpace(ask.Search)) + "."
		}
		if !ask.Full {
			return "Profile " + profile + " has no titled session yet. /resume full lists untitled ones too."
		}
		return "Profile " + profile + " has no session yet."
	}
	head := "The newest sessions of profile " + profile + "."
	if ask.Searching {
		head = "Sessions of profile " + profile + " that match " + strs.Typed(strings.TrimSpace(ask.Search)) + "."
	}
	lines := []string{head}
	numbered := 0
	for _, row := range rows {
		line := titled(row.Session) + " (" + row.Session.GetId() + "), " + strs.Count(int(row.Session.GetMessages()), "message")
		if row.Current {
			lines = append(lines, "- "+line+", this session")
			continue
		}
		numbered++
		lines = append(lines, strconv.Itoa(numbered)+". "+line)
	}
	command := "/resume"
	if ask.Full {
		command += " full"
	}
	if ask.Searching {
		lines = append(lines, "/resume <id or title> opens one.")
	} else {
		lines = append(lines, command+" <number>, or /resume <id or title>, opens one.")
	}
	if !ask.Full && !ask.Searching {
		lines = append(lines, "/resume full lists untitled sessions too, and /resume search <words> finds one.")
	}
	return strings.Join(lines, "\n")
}

// Resume handles /resume and /sessions for the chat linked to session.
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

// back lists resumable sessions or switches the chat route to the selected session.
func (g *Gateway) back(ctx context.Context, link *Link, r *route, agent Agent, from Person, argument string) error {
	store, err := g.store(link.Config)
	if err != nil {
		return err
	}
	ask := sessions.ParsePick(argument)
	notice := ""
	if ask.All && !g.approver(link, r, from) {
		ask.All = false
		notice = "Only an approver can list all sessions, and only in a direct chat, so this lists the sessions of this chat."
	}
	r.mu.Lock()
	current := r.Session
	peer := g.peer(r)
	r.mu.Unlock()
	var listed []*sessionsv1.Session
	if ask.Searching {
		// A search stays inside this chat's sessions unless all widened it, like the plain listing.
		filter := sessions.PickFilter(link.Config, r.Profile, r.Platform, ask, earlierShown)
		if !ask.All {
			filter.ChatId, filter.UserId = peer.GetChatId(), peer.GetUserId()
		}
		found, _, err := sessions.ListBare(ctx, store, filter)
		if err != nil {
			return err
		}
		threads := !ask.All && !whole(link, r)
		for _, session := range found {
			if session.GetEndReason() != sessions.EndCompression && (!threads || session.GetPeer().GetThreadId() == peer.GetThreadId()) {
				listed = append(listed, session)
			}
		}
	} else if listed, err = g.earlier(ctx, link, store, r, ask.All); err != nil {
		return err
	}
	rows := sessions.Pickable(listed, current, ask, true, earlierShown)
	if ask.Target == "" {
		command := "/resume"
		if ask.All {
			command += " all"
		}
		if ask.Full {
			command += " full"
		}
		// Numbers cannot run a search again, so a search listing offers titles and IDs instead.
		if ask.Searching {
			command = ""
		}
		title := "Sessions for this chat"
		if ask.All {
			title = "Your sessions"
		}
		g.brief(ctx, link, r, sessions.FormatPicks(rows, sessions.PickFormat{Title: title, Sources: ask.All, Notice: notice, Command: command}))
		return nil
	}
	// Numbers count the listed sessions other than the current one, as the listing numbers them.
	var numbered []*sessionsv1.Session
	for _, row := range rows {
		if !row.Current {
			numbered = append(numbered, row.Session)
		}
	}
	target, refusal := g.pick(ctx, link, store, r, from, numbered, ask.Target)
	if refusal != "" {
		g.brief(ctx, link, r, refusal)
		return nil
	}
	// A session a kanban task owns is resumed from its board, never into a chat.
	if owned, err := sessions.KanbanOwned(ctx, store, target.GetId()); err == nil && owned {
		g.brief(ctx, link, r, sessions.KanbanRefusal(target.GetId()).Error())
		return nil
	}
	if target.GetId() == current {
		g.brief(ctx, link, r, "This chat is already using "+titled(target)+".")
		return nil
	}
	if g.held(target.GetId(), r) {
		g.brief(ctx, link, r, titled(target)+" is in use in another chat. Start a new session there with /new, then resume it here.")
		return nil
	}
	// Ensure a topic does not attach to a session already bound to another topic.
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
	// Mark subagent task sessions as chat-adopted before switching.
	if err := chatOwned(ctx, store, target); err != nil {
		return err
	}
	// A protection that was off in the resumed session does not come along into a chat this person may not turn it off in, and it is
	// back on before the chat reaches the session (principal.go).
	tightened, err := g.tighten(ctx, link, r, target.GetId(), from)
	if err != nil {
		return err
	}
	if err := g.bind(ctx, link, r, store, target.GetId()); err != nil {
		return err
	}
	// Update session peer metadata so peer recovery and handoffs stay consistent.
	if err := g.stampPeer(ctx, link, r, store, target.GetId()); err != nil {
		return err
	}
	if tightened != "" {
		g.tell(ctx, link, r, tightened)
	}
	// Bind direct-chat topics as restored when resuming an earlier session.
	if err := g.topicBound(ctx, link.Config, r, sessions.TopicRestored); err != nil && !errors.Is(err, sessions.ErrNotFound) {
		link.Log().Warn().Str("session", target.GetId()).Err(err).Msg("Failed to bind topic to resumed session")
	}
	if err := agent.Leave(ctx, current, target.GetId(), sessions.EndSwitch); err != nil && !errors.Is(err, sessions.ErrNotFound) {
		link.Log().Warn().Str("session", current).Err(err).Msg("Failed to end previous session cleanly")
	}
	used(ctx, link, store, target.GetId())
	g.followed(link, r, true)
	g.tell(ctx, link, r, "Resumed "+titled(target)+"."+g.recap(ctx, store, target.GetId()))
	return nil
}

// pick resolves a 1-based list index, session title, or session ID from /resume argument.
func (g *Gateway) pick(ctx context.Context, link *Link, store sessions.Store, r *route, from Person, listed []*sessionsv1.Session,
	argument string) (*sessionsv1.Session, string) {
	if n, err := strconv.Atoi(argument); err == nil && len(argument) <= 3 {
		if n < 1 || n > len(listed) {
			return nil, fmt.Sprintf("Session %d is not in the list. Use /resume to view available sessions.", n)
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
		return nil, "No session named " + argument + " found for this chat. Use /resume to list sessions."
	}
	// Only approvers may take over sessions from other chats or local surfaces.
	r.mu.Lock()
	peer := g.peer(r)
	r.mu.Unlock()
	own := sessions.Surface(found) == strings.ToLower(r.Platform) && found.GetPeer().GetChatId() == peer.GetChatId() &&
		(whole(link, r) || found.GetPeer().GetThreadId() == peer.GetThreadId()) && (peer.GetUserId() == "" || found.GetPeer().GetUserId() == peer.GetUserId())
	if !own && !g.approver(link, r, from) {
		return nil, "No session named " + argument + " found for this chat. Use /resume to list sessions."
	}
	return found, ""
}

// held reports whether another active route currently uses session.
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

// recap returns the agent's most recent reply in session, or empty if none exists.
func (g *Gateway) recap(ctx context.Context, store sessions.Store, session string) string {
	if said := lastSaid(ctx, store, session); said != "" {
		return " Last reply:\n\n" + said
	}
	return ""
}

// lastSaid returns the last non-empty assistant message in session.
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

// Resumable describes a session that /resume can switch to.
type Resumable struct {
	ID, Title string
	// Messages is the message count, and Last is the final assistant reply on one line (empty if none).
	Messages int
	Last     string
	// Preview is the first user prompt on one line (populated by Unbound).
	Preview string
	// Current and Held indicate whether this chat or another chat currently uses the session.
	Current, Held bool
}

// Resumable returns recent sessions resumable via /resume in chat, ordered most recent first.
// On platforms with SharedThreads, this includes sessions across all threads of the user's direct chat.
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

// Unbound returns up to limit unbound sessions for person on link's platform (or all when limit < 0).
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

// Topics returns the session store's topic store for link's platform, or false if unsupported.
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

// BindTopics binds active topic routes in chat to their current sessions once topics are enabled.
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

// keptScope returns the session store route scope for link records of kind.
func keptScope(platform, kind string) string {
	return platform + "/kept/" + kind
}

// Records returns JSON records of kind stored for link's profile and platform.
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

// Record saves a JSON entry under key for kind, or deletes it when entry is empty.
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

// topicTaken returns an error message if session is already bound to a different direct-chat topic.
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

// topicBound binds a direct-chat topic route to its current session using compare-and-swap when topics are enabled.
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

// topicKept updates the direct-chat topic binding after saving a route, logging any error.
func (g *Gateway) topicKept(ctx context.Context, cfg *config.Config, r *route) {
	if err := g.topicBound(ctx, cfg, r, ""); err != nil && !errors.Is(err, sessions.ErrNotFound) {
		r.mu.Lock()
		chat, thread := r.Chat.ID, r.Chat.Thread
		r.mu.Unlock()
		log.Warn().Str("chat", chat).Str("thread", thread).Err(err).Msg("Failed to bind topic to route session")
	}
}
