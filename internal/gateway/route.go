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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/memlock"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// route is a chat that the host keeps: where the chat is and who it is with, the session it talks to, and how far the chat got through
// that session's transcript. The store keeps each route with the profile's sessions, so a chat continues where it stopped when icebath
// runs again
type route struct {
	Key      string `json:"session_key"`
	Profile  string `json:"profile"`
	Platform string `json:"platform"`
	Chat     Chat   `json:"chat"`
	// Who last wrote there
	User Person `json:"user"`
	// Personal reports whether the chat has several people and this route's session belongs to the single user who wrote. That session
	// hears only that user
	Personal bool   `json:"personal,omitempty"`
	Session  string `json:"session_id"`
	// Sent is the id for the last session transcript message that the host sent the chat
	Sent int64 `json:"sent"`
	// Asked is the user message that the active reply answers
	Asked string `json:"asked,omitempty"`
	// Quiet reports whether the host may leave the active reply out of the chat when the agent answers with the word for staying silent.
	// It is true when the message did not mention the bot or when the chat rules allow any message to pass without a reply
	Quiet bool `json:"quiet,omitempty"`
	// Spoke reports whether the active reply answers what a user said aloud, in a voice message or in a room. A chat that answers speech
	// with speech reads that reply aloud
	Spoke bool `json:"spoke,omitempty"`
	// Heard counts the chat messages that the session already has as context, apart from the messages sent to the session itself
	// (context.go)
	Heard int64 `json:"heard,omitempty"`
	// The host started the thread the chat is in, and the name the host last gave that thread, which follows the title of the session
	// (threads.go)
	Threaded bool   `json:"threaded,omitempty"`
	Titled   string `json:"titled,omitempty"`
	// Roomed is the room where the bot talks for the chat, by its name and who was there, from the last room notice that the session
	// received. The session gets a new room notice only when the room changes (voice.go)
	Roomed string `json:"roomed,omitempty"`
	// Taken lists the app message ids that the session received last, oldest first, so a message that its writer edits later counts as
	// already read (edited.go)
	Taken []string `json:"taken,omitempty"`
	// Replied lists the app messages that carry the session's replies, oldest first: the id the app gave each one and the transcript row it
	// posted, so a reaction that a user puts on one of them is stored on that row (events.go)
	Replied []replyPost `json:"replied,omitempty"`
	Updated time.Time   `json:"updated_at"`
	// Partly records how far a session message got in its post before a send failed, so the next post continues from that point and does
	// not post twice what already reached the chat (send.go)
	Partly *progress `json:"partly,omitempty"`
	// Files lists the local files that the chat has, newest last: the files that the active reply sent there and the files that users in
	// the chat gave it. An answer that mentions one of these files by its bare name does not send that file again or back while the file
	// is unchanged (files.go)
	Files []sentFile `json:"files,omitempty"`
	// Opened is the time a user last opened the chat without writing, which counts as using the chat session at that time. Started is
	// the notice for the chat when its session starts over on that open, and the notice waits for the next message there (Link.Opened)
	Opened  time.Time `json:"opened_at,omitzero"`
	Started string    `json:"started,omitempty"`
	// ResumePending is the time icebath found the chat session's reply cut off when icebath started again. The session picks up that
	// reply while the time is recent. It is zero when no reply was cut off. Suspended reports whether the reply was cut off again during
	// that pick-up. A suspended chat starts over in a new session at its next message, so it does not repeat the same failure
	ResumePending time.Time `json:"resume_pending_at,omitzero"`
	Suspended     bool      `json:"suspended,omitempty"`

	// mu guards the route fields
	mu *memlock.Lock
	// One thing is posted in the chat at a time, in the order the session wrote it
	posting sync.Mutex
	// stamp is the session's last activity time when the chat last caught up with the session. After the store reports a possible
	// change, the chat catches up only when that time differs
	stamp time.Time
	// asking has the agent questions that the chat still has to answer, and answered counts the questions that the chat answered
	asking   *Questions
	answered int
	// The message that shows the question asked now, and the keycaps the bot set under it to answer with (prompts.go)
	question string
	keyed    []string
	// Approval prompts the chat was shown that still wait, by id
	prompted map[string]bool
	// prompts has the same prompts in the form the chat shows them, so the host closes each prompt in its place once it was answered
	// (approvals.go)
	prompts map[string]*shownPrompt
	// tuned records the session and the chat rules from the last rules notice to the agent, so the agent gets the rules again only once
	// the session or the rules changed
	tuned string
	// read reports whether the host read the active reply aloud while the agent wrote it, so the host does not also read it into a voice
	// message
	read bool
	// marked is the user message that the bot marked as in progress. It is empty when no message has that mark
	marked string
	// private is the message id for a command that arrived through the app channel that answers only the writer, so the command's answer
	// goes back through that channel. It is empty when no such command waits
	private string
	// A send failed, so the chat is brought up to its session again once the wait is over
	behind time.Time
	waited time.Duration
	// busy reports whether a session reply runs, from the session's notice that the reply began until its notice that the reply ended.
	// While busy is true, the host batches what it sends by the busy chat settings (link.go)
	busy bool
	// moved is the profile the chat's session moved to, for which the host forgot the chat, so the route is never kept or followed again.
	// Empty while the session is the chat's (moved.go)
	moved string
}

// replyPost is one app message that carries a reply of the session: the id the app gave it and the transcript row whose text it posted
type replyPost struct {
	ID      string `json:"id"`
	Message int64  `json:"message"`
}

// route returns the route for the message's chat. Its session is the kept session first, then the session the chat's peer takes up again
// in the profile, then a new session for the chat. The peer takes up the latest open session of the chat's key, one with messages before
// one without, and when no session has the key, the latest one with messages of the same user, chat, chat kind and thread. A session that
// an agent started for a task is never taken up, and neither is one the chat moved past: a session of the same chat that ended at a reset
// after that session was last active fences it
func (g *Gateway) route(ctx context.Context, link *Link, message Message) (*route, error) {
	key := g.key(link, message.Chat, message.From)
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
	if recovered != nil {
		// A chat that the host finds again only by its session already received every message in that session. A session a summary ended
		// goes on in its continuation, and a session without messages holds nothing to count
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
		session, err := g.open(ctx, link.Config, store, r)
		if err != nil {
			return nil, err
		}
		r.restart(session, "")
	}
	g.mu.Lock()
	raced := g.routes[key]
	// A session moved to another profile while the chat found its session again, and the session found may be the one that moved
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
	return r, g.save(ctx, link.Config, r)
}

// merged lays the chat details from the app over the known chat details, so a title that the host learned once stays when a later message
// leaves the title out
func merged(known, told Chat) Chat {
	told.Title = cmp.Or(told.Title, known.Title)
	told.Scope = cmp.Or(told.Scope, known.Scope)
	told.Kind = cmp.Or(told.Kind, known.Kind)
	if told.Thread == known.Thread {
		told.Topic = cmp.Or(told.Topic, known.Topic)
	}
	return told
}

// peer returns the session peer record for the chat and its user
func (g *Gateway) peer(r *route) *sessionsv1.Peer {
	origin, _ := json.Marshal(map[string]any{"platform": r.Platform, "profile": r.Profile, "chat_id": r.Chat.ID, "chat_name": r.Chat.Title,
		"chat_type": cmp.Or(r.Chat.Kind, Direct), "thread_id": r.Chat.Thread, "chat_topic": r.Chat.Topic, "scope_id": r.Chat.Scope,
		"user_id": r.User.ID, "user_name": r.User.Name})
	peer := &sessionsv1.Peer{SessionKey: r.Key, ChatId: r.Chat.ID, ChatType: cmp.Or(r.Chat.Kind, Direct), ThreadId: r.Chat.Thread,
		DisplayName: cmp.Or(r.Chat.Title, r.User.Name), Origin: string(origin)}
	// A direct chat belongs to one user, so its sessions belong to that user too. A chat that keeps a session for each user gives each
	// session to its user the same way
	if peer.ChatType == Direct || r.Personal {
		peer.UserId = r.User.ID
	}
	return peer
}

// transport returns the profile that holds the app account the link writes through: the profile of the parent connection when the link
// answers chats through another profile's account, and the link's own profile otherwise
func (l *Link) transport() string {
	if l.parent != nil {
		return l.parent.Profile()
	}
	return l.Profile()
}

// open creates a session for the chat in the profile's default session folder, titled after the app and the chat's other party, and
// returns its id for restart. A chat app session id has GatewayHex random digits, and the id and the session start come from one clock
// reading. The chat is read under its lock and the session is made with no lock held.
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
		// A named topic adds its name to the title, which sets the session apart from the other topics in its chat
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

// restart has the chat talk to the session open made for it in place of the session from, or of whichever session the chat talks to when
// from is empty, and returns the session the chat talked to. Moved reports that the host forgot the chat as that session moved to another
// profile, which leaves that session to the profile it moved to. Ok is false, and the chat stays as it is, when the chat went on in a
// session other than from while the new one was made
func (r *route) restart(session, from string) (old string, moved, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	old, moved = r.Session, r.moved != ""
	if from != "" && old != from {
		return old, moved, false
	}
	r.Session, r.Sent, r.Asked, r.stamp, r.asking, r.answered, r.prompted, r.Started = session, 0, "", time.Time{}, nil, 0, nil, ""
	// The files that a reply sent count only for that reply, and the files that users gave stay with the chat
	r.Files = given(r.Files)
	return old, moved, true
}

// unmade deletes the session open made for the chat, which the chat never talked to because it went on in another session meanwhile
func unmade(ctx context.Context, link *Link, store sessions.Store, session string) {
	if _, err := store.Delete(context.WithoutCancel(ctx), session); err != nil {
		link.Log().Warn().Str("session", session).Err(err).Msg("A session made for a chat that went on in another one could not be deleted")
	}
}

// newest returns the id for the newest message in the session transcript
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

// save keeps the chat with the profile's sessions
func (g *Gateway) save(ctx context.Context, cfg *config.Config, r *route) error {
	store, err := g.store(cfg)
	if err != nil {
		return err
	}
	r.mu.Lock()
	if r.moved != "" {
		// The chat was forgotten as its session moved to another profile, and the store carried its route there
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
	// A topic of a direct chat stays bound to the session its chat talks to, for an app whose topic tables the store keeps
	g.topicKept(context.WithoutCancel(ctx), cfg, r)
	return nil
}

// load returns the profile's chats on the app from its sessions. It parses only the chats that are new to the host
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
		// A session moved to another profile while the chats were read, so a chat read may still route into it from the profile it left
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

// known returns the profile's chats on the app that the host knows now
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

// renew starts the chat over in a new session in place of the session from, or of whichever session the chat talks to when from is empty.
// The chat's previous session ends for the given reason, and the host stops that session's reply and informs its hooks. It reports false
// when the chat went on in a session other than from while the new one was made, which leaves the chat in that session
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
	if agent, ok := g.agent(); ok {
		err = agent.Leave(ctx, old, session, reason)
	} else {
		err = store.End(ctx, old, reason)
	}
	if err != nil && !errors.Is(err, sessions.ErrNotFound) {
		link.Log().Warn().Str("session", old).Err(err).Msg("A chat's previous session did not end cleanly")
	}
	r.mu.Lock()
	next := r.Session
	r.mu.Unlock()
	used(ctx, link, store, next)
	return true, g.save(ctx, link.Config, r)
}

// used stamps the session the chat talks to as used now, once the session it talked to before ended. The agent takes the new session up
// before it ends the old one, so the old session's end would otherwise be later than anything the new one did, and a reset end fences
// every session of the chat last active before it when the chat's session is found again by its peer
func used(ctx context.Context, link *Link, store sessions.Store, session string) {
	if err := store.Touch(context.WithoutCancel(ctx), session, time.Time{}, "", sessions.ProvenanceUnknown); err != nil {
		link.Log().Debug().Str("session", session).Err(err).Msg("A chat's session could not be stamped as used")
	}
}
