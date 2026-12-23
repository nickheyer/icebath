package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/memlock"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// route tracks a chat's binding to a session, its delivery cursor, and runtime state.
// Routes persist with profile sessions so chats resume across restarts.
type route struct {
	Key      string `json:"session_key"`
	Profile  string `json:"profile"`
	Platform string `json:"platform"`
	Chat     Chat   `json:"chat"`
	// Most recent sender in the chat.
	User Person `json:"user"`
	// Personal reports whether a multi-user chat isolates sessions per user.
	Personal bool   `json:"personal,omitempty"`
	Session  string `json:"session_id"`
	// Sent is the ID of the last session transcript message delivered to the chat.
	Sent int64 `json:"sent"`
	// Asked is the user message ID answered by the active reply.
	Asked string `json:"asked,omitempty"`
	// Quiet reports whether the host may suppress a silent reply (unmentioned messages or chat rules permitting silence).
	Quiet bool `json:"quiet,omitempty"`
	// Spoke reports whether the active reply responds to spoken audio (voice message or voice room).
	Spoke bool `json:"spoke,omitempty"`
	// Heard counts overheard chat messages already injected into the session as context (context.go).
	Heard int64 `json:"heard,omitempty"`
	// Host-created thread state and its synced thread title (threads.go).
	Threaded bool   `json:"threaded,omitempty"`
	Titled   string `json:"titled,omitempty"`
	// Roomed records the last voice room state sent to the session so notices emit only on change (voice.go).
	Roomed string `json:"roomed,omitempty"`
	// Taken lists recent platform message IDs already delivered to the session, oldest first (edited.go).
	Taken []string `json:"taken,omitempty"`
	// Replied maps outbound reply message IDs to transcript row IDs for reaction tracking (events.go).
	Replied []replyPost `json:"replied,omitempty"`
	Updated time.Time   `json:"updated_at"`
	// Partial delivery progress for retry (send.go) and streamed message IDs awaiting replacement deletion (stream.go)
	Partly   *progress       `json:"partly,omitempty"`
	Replaced *replacedStream `json:"replaced,omitempty"`
	// Files lists recent local files exchanged in the chat to avoid re-sending unchanged bare mentions (files.go).
	Files []sentFile `json:"files,omitempty"`
	// Opened is when a user last opened the chat without writing, and Started stores a pending reset notice for the next message.
	Opened  time.Time `json:"opened_at,omitzero"`
	Started string    `json:"started,omitempty"`
	// ResumePending is when an interrupted turn was detected on startup, and Suspended marks a second interruption
	// during recovery, triggering a fresh session on the next message.
	ResumePending time.Time `json:"resume_pending_at,omitzero"`
	Suspended     bool      `json:"suspended,omitempty"`
	// Active is when a person last wrote in the chat or a reply to a person last ended: the clock the idle and daily resets count
	// from, which nothing icebath writes into the session by itself moves (active.go).
	Active time.Time `json:"active_at,omitzero"`
	// Pending human message count and active human-turn flag persisted across restarts (active.go)
	Awaiting int  `json:"awaiting,omitempty"`
	Theirs   bool `json:"theirs,omitempty"`
	// Next is what the messages that arrived behind the running reply ask of the reply that will answer them (replyrule.go).
	Next *replyRule `json:"next,omitempty"`
	// Waiters lists, oldest first, the messages whose reply has not begun, with what each asks of its reply, and Marked the messages
	// that carry the working reaction until the running reply, which answers them, ends (replyrule.go, receive.go). Both are saved,
	// so a reply that begins after a restart is still held to its own message and no reaction is left behind.
	Waiters []waiter `json:"waiters,omitempty"`
	Marked  []string `json:"marked,omitempty"`

	// mu guards route fields.
	mu *memlock.Lock
	// Serializes outbound posts in transcript order.
	posting sync.Mutex
	// stamp tracks the session's last activity timestamp to skip redundant catch-up reads.
	stamp time.Time
	// Active agent question state and count of answered questions.
	asking   *Questions
	answered int
	// Active question message ID and keycap reactions (prompts.go).
	question string
	keyed    []string
	// Pending approval prompt IDs, and the same IDs in the order the agent asks them, oldest first (approvals.go typedAnswer).
	prompted map[string]bool
	waiting  []string
	// Active approval prompt state for updating messages on resolution (approvals.go).
	prompts map[string]*shownPrompt
	// tuned caches the last session and chat rules applied to avoid redundant Tune calls.
	tuned string
	// read reports whether the active reply was already spoken via live streaming.
	read bool
	// reacting serializes the reactions put on and taken off the route's messages, so the one that says a reply is being worked on
	// never lands after the one that says it ended (receive.go).
	reacting sync.Mutex
	// private stores the message ID for a private command response.
	private string
	// Retry backoff state after a failed delivery.
	behind time.Time
	waited time.Duration
	// busy tracks whether a turn is active so outbound messages follow busy-chat batching rules (link.go).
	busy bool
	// moved identifies the destination profile if this route was forgotten after a session move (moved.go).
	moved string
	// starter sent the message the active reply answers, and questioner is the person the pending question batch answers to
	// (rules.go asked, prompts.go). replyOf is the sender the running reply answers even after someone else wrote behind it, who is
	// told what becomes of that reply where notices go to one person (replyrule.go replier).
	starter, questioner, replyOf Person
	// card is the posted card of the pending question, retired if the question ends unanswered (prompts.go).
	card questionCard
	// unshown is set while the pending question could not be posted because the chat app was not connected, so it is posted once the
	// session is followed again (fallback.go).
	unshown bool
	// fresh is set on a route made for a chat that had no session before, until its first reply ended, and restarted holds the
	// automatic reset the agent is told about with the next message (firsts.go).
	fresh     bool
	restarted reset
	// True when the active turn reserved a pending human count at startup, and true when the matched waiter was non-human
	took         bool
	nonHumanTurn bool
}

// replyPost maps a platform message ID to the session transcript row it delivered.
type replyPost struct {
	ID      string `json:"id"`
	Message int64  `json:"message"`
}

// replacedStream tracks streamed message IDs waiting to be deleted once the replacement message for Message is posted.
type replacedStream struct {
	Message int64    `json:"message"`
	IDs     []string `json:"ids,omitempty"`
	refused bool
}

// route returns the route for message's chat, resuming the latest open session by key or peer
// unless fenced by a reset, or creating a new session.
func (g *Gateway) route(ctx context.Context, link *Link, message Message) (*route, error) {
	key := cmp.Or(message.routeKey, g.key(link, message.Chat, message.From))
	g.mu.Lock()
	r, moves := g.routes[key], g.moves
	g.mu.Unlock()
	if r != nil {
		r.mu.Lock()
		r.Chat, r.User, r.Updated = merged(r.Chat, message.Chat), message.From, time.Now()
		r.mu.Unlock()
		return r, nil
	}
	store, err := g.store(link.Config)
	if err != nil {
		return nil, err
	}
	r = &route{Key: key, Profile: link.Profile(), Platform: link.Platform.Name, Chat: message.Chat, User: message.From, Updated: time.Now(),
		Personal: personal(link.Config, message.Chat) && message.From.ID != "", mu: memlock.New("route")}
	recovered, err := store.Routing().LatestPeer(ctx, r.Profile, r.Platform, g.peer(r))
	if err != nil {
		return nil, err
	}
	// made is the session opened here for a chat that had none.
	made := ""
	if recovered != nil {
		// Recovered routes already delivered existing messages, so follow compression continuations if present.
		found := recovered.Session.GetId()
		if r.Session, err = store.Tip(ctx, found); err != nil {
			return nil, err
		}
		if r.Session != found || recovered.Messages {
			if r.Sent, err = newest(ctx, store, r.Session); err != nil {
				return nil, err
			}
		}
	} else {
		if made, err = g.open(ctx, link.Config, store, r); err != nil {
			return nil, err
		}
		r.restart(made, "")
		// A chat met for the first time is told once how to set a home chat (firsts.go).
		r.fresh = true
	}
	g.mu.Lock()
	raced := g.routes[key]
	// Retry if a session moved to another profile while recovering the route.
	again := raced == nil && recovered != nil && g.moves != moves
	switch {
	case raced != nil:
		r = raced
	case !again:
		g.routes[key] = r
	}
	g.mu.Unlock()
	if again {
		return g.route(ctx, link, message)
	}
	// Two messages that met the chat together made one session each; the chat keeps the first, and the other goes.
	if raced != nil && made != "" {
		unmade(ctx, link, store, made)
	}
	return r, g.save(ctx, link.Config, r)
}

// merged overlays non-empty fields from told onto known so cached chat titles persist.
func merged(known, told Chat) Chat {
	told.Title = cmp.Or(told.Title, known.Title)
	told.Scope = cmp.Or(told.Scope, known.Scope)
	told.Kind = cmp.Or(told.Kind, known.Kind)
	if told.Thread == known.Thread {
		told.Topic = cmp.Or(told.Topic, known.Topic)
	}
	return told
}

// peer builds the session peer record for the route.
func (g *Gateway) peer(r *route) *sessionsv1.Peer {
	origin, _ := json.Marshal(map[string]any{"platform": r.Platform, "profile": r.Profile, "chat_id": r.Chat.ID, "chat_name": r.Chat.Title,
		"chat_type": cmp.Or(r.Chat.Kind, Direct), "thread_id": r.Chat.Thread, "chat_topic": r.Chat.Topic, "scope_id": r.Chat.Scope,
		"user_id": r.User.ID, "user_name": r.User.Name})
	peer := &sessionsv1.Peer{SessionKey: r.Key, ChatId: r.Chat.ID, ChatType: cmp.Or(r.Chat.Kind, Direct), ThreadId: r.Chat.Thread,
		DisplayName: cmp.Or(r.Chat.Title, r.User.Name), Origin: string(origin)}
	// Direct and per-user group chats bind sessions to the specific sender.
	if peer.ChatType == Direct || r.Personal {
		peer.UserId = r.User.ID
	}
	return peer
}

// transport returns the profile owning the underlying connection account.
func (l *Link) transport() string {
	if l.parent != nil {
		return l.parent.Profile()
	}
	return l.Profile()
}

// open creates a new session for the route and returns its ID.
func (g *Gateway) open(ctx context.Context, cfg *config.Config, store sessions.Store, r *route) (string, error) {
	r.mu.Lock()
	profile, app, chat, user, peer := r.Profile, r.Platform, r.Chat, r.User, g.peer(r)
	r.mu.Unlock()
	dir, err := g.sessions.Folder(cfg)
	if err != nil {
		return "", err
	}
	title := ""
	if platform, ok := g.Platform(cfg, app); ok {
		with := strs.Line(cmp.Or(chat.Title, user.Name, chat.ID))
		// Include topic name in the title to distinguish topic sessions.
		if topic := strs.Line(chat.Topic); topic != "" {
			with += " · " + topic
		}
		if title, err = store.NextTitle(ctx, profile, platform.Title+": "+with); err != nil {
			return "", err
		}
	}
	at := time.Now()
	session, err := store.Create(ctx, &sessionsv1.Session{Id: sessions.NewID(at, sessions.GatewayHex), Created: timestamppb.New(at),
		Profile: profile, Source: app, Directory: dir, Title: title, TitleSource: sessions.TitleDerived, Peer: peer})
	if err != nil {
		return "", err
	}
	return session.GetId(), nil
}

// restart switches the route to session if its current session matches from (or if from is empty),
// returning the old session ID and whether the route moved.
func (r *route) restart(session, from string) (old string, moved, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	old, moved = r.Session, r.moved != ""
	if from != "" && old != from {
		return old, moved, false
	}
	r.Session, r.Sent, r.Asked, r.stamp, r.asking, r.answered, r.prompted, r.Started = session, 0, "", time.Time{}, nil, 0, nil, ""
	// Keep user-supplied files across resets while clearing files sent by the previous reply.
	r.Files = given(r.Files)
	return old, moved, true
}

// unmade deletes a newly created session that lost a race against another update.
func unmade(ctx context.Context, link *Link, store sessions.Store, session string) {
	if _, err := store.Delete(context.WithoutCancel(ctx), session); err != nil {
		link.Log().Warn().Str("session", session).Err(err).Msg("Failed to delete unused session")
	}
}

// newest returns the highest message ID in the session display transcript.
func newest(ctx context.Context, store sessions.Store, session string) (int64, error) {
	messages, err := store.Messages(ctx, session, sessions.Display)
	if err != nil {
		return 0, err
	}
	var last int64
	for _, message := range messages {
		last = max(last, message.GetId())
	}
	return last, nil
}

// save persists the route in the session store.
func (g *Gateway) save(ctx context.Context, cfg *config.Config, r *route) error {
	store, err := g.store(cfg)
	if err != nil {
		return err
	}
	r.mu.Lock()
	if r.moved != "" {
		// Skip saving forgotten routes if the session moved to another profile.
		r.mu.Unlock()
		return nil
	}
	data, err := json.Marshal(r)
	r.mu.Unlock()
	if err != nil {
		return err
	}
	if err := store.SetRoute(context.WithoutCancel(ctx), r.Platform, r.Key, string(data)); err != nil {
		return err
	}
	// Keep direct-chat topic bindings synchronized with the active session.
	g.topicKept(context.WithoutCancel(ctx), cfg, r)
	return nil
}

// load restores saved routes for link's profile and platform.
func (g *Gateway) load(ctx context.Context, link *Link) ([]*route, error) {
	store, err := g.store(link.Config)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	moves := g.moves
	g.mu.Unlock()
	entries, err := store.Routes(ctx, link.Platform.Name)
	if err != nil {
		return nil, err
	}
	own := sessions.ChatNamespace(link.Profile())
	var out []*route
	g.mu.Lock()
	if g.moves != moves {
		// Retry if a session moved while reading routes.
		g.mu.Unlock()
		return g.load(ctx, link)
	}
	defer g.mu.Unlock()
	for key, entry := range entries {
		if !strings.HasPrefix(key, own) {
			continue
		}
		if known := g.routes[key]; known != nil {
			out = append(out, known)
			continue
		}
		r := &route{mu: memlock.New("route")}
		if json.Unmarshal([]byte(entry), r) != nil || r.Session == "" || r.Chat.ID == "" {
			continue
		}
		r.Key, r.Profile, r.Platform = key, link.Profile(), link.Platform.Name
		g.routes[key] = r
		out = append(out, r)
	}
	return out, nil
}

// known returns all in-memory routes for link's profile and platform.
func (g *Gateway) known(link *Link) []*route {
	profile, platform := link.Profile(), link.Platform.Name
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []*route
	for _, r := range g.routes {
		if r.Profile == profile && r.Platform == platform {
			out = append(out, r)
		}
	}
	return out
}

// renew replaces the route's session (matching from if provided) with a new one and ends the old session.
func (g *Gateway) renew(ctx context.Context, link *Link, r *route, from, reason string) (bool, error) {
	store, err := g.store(link.Config)
	if err != nil {
		return false, err
	}
	session, err := g.open(ctx, link.Config, store, r)
	if err != nil {
		return false, err
	}
	old, moved, ok := r.restart(session, from)
	switch {
	case !ok:
		unmade(ctx, link, store, session)
		return false, nil
	case moved:
		return true, nil
	}
	g.unfollowSession(old)
	// The messages that waited for a reply in the session the chat left get none there, so they lose their working reaction.
	g.unstrayed(ctx, link, r)
	if agent, ok := g.agent(); ok {
		err = agent.Leave(ctx, old, session, reason)
	} else {
		err = store.End(ctx, old, reason)
	}
	if err != nil && !errors.Is(err, sessions.ErrNotFound) {
		link.Log().Warn().Str("session", old).Err(err).Msg("Failed to end previous session")
	}
	// The first message of a session an automatic reset started tells the agent so (firsts.go).
	r.noted(reason, old)
	r.mu.Lock()
	next := r.Session
	r.mu.Unlock()
	used(ctx, link, store, next)
	return true, g.save(ctx, link.Config, r)
}

// used touches the new session after ending the old one so the reset timestamp fences earlier sessions during peer recovery.
func used(ctx context.Context, link *Link, store sessions.Store, session string) {
	if err := store.Touch(context.WithoutCancel(ctx), session, time.Time{}, "", sessions.ProvenanceUnknown); err != nil {
		link.Log().Debug().Str("session", session).Err(err).Msg("Failed to update session activity timestamp")
	}
}
