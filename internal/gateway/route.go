package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A chat as the host keeps it: where it is and who it is with, the session it talks to, and how far into that session's transcript the
// chat was sent. Kept with the profile's sessions, so a chat goes on where it was once icebath runs again
type route struct {
	Key      string `json:"session_key"`
	Profile  string `json:"profile"`
	Platform string `json:"platform"`
	Chat     Chat   `json:"chat"`
	// Who last wrote there
	User Person `json:"user"`
	// The chat is of several people and this is the session of the one person who wrote, who is then the only one it hears
	Personal bool   `json:"personal,omitempty"`
	Session  string `json:"session_id"`
	// Id of the last message of the session's transcript the chat was sent
	Sent int64 `json:"sent"`
	// Message of the person that the reply under way answers
	Asked string `json:"asked,omitempty"`
	// The reply under way may be left out, the agent answering with the word for staying silent: the message did not name the bot, or
	// the rules of the chat let any message go without a reply
	Quiet bool `json:"quiet,omitempty"`
	// The reply under way answers what a person said aloud, in a voice message or in a room, which a chat that answers speech with
	// speech reads aloud
	Spoke bool `json:"spoke,omitempty"`
	// How many of the messages its chat was told of the session knows, beside what it was sent itself (context.go)
	Heard int64 `json:"heard,omitempty"`
	// The host started the thread the chat is in, and the name the host last gave that thread, which follows the title of the session
	// (threads.go)
	Threaded bool   `json:"threaded,omitempty"`
	Titled   string `json:"titled,omitempty"`
	// The room the session was last told the bot talks in for the chat, by its name and who was there, so it is told again only once
	// that changed (voice.go)
	Roomed string `json:"roomed,omitempty"`
	// Ids of the messages of the app the session was last sent, oldest first, so one its writer changes later is known as read already
	// (edited.go)
	Taken []string `json:"taken,omitempty"`
	// Ids of the messages the replies of the session were posted as, oldest first, so a reaction a person puts on one is known as one on
	// a reply (events.go)
	Replied []string  `json:"replied,omitempty"`
	Updated time.Time `json:"updated_at"`
	// How far the post of a message of the session got before a send failed, so the post goes on from there rather than posting what
	// reached the chat twice (send.go)
	Partly *progress `json:"partly,omitempty"`
	// Files of this computer the chat has, the newest last: those the reply under way sent it, and those people there gave it, so an
	// answer that names one bare does not send it again or back while it is as it was (files.go)
	Files []sentFile `json:"files,omitempty"`
	// When a person last opened the chat without writing, which counts as using its session then, and what the chat is told of its
	// session starting over as it was opened, which waits for the next message there (Link.Opened)
	Opened  time.Time `json:"opened_at,omitzero"`
	Started string    `json:"started,omitempty"`
	// When the reply the chat's session was writing was found cut off as icebath started again, which the session picks up while it is
	// fresh; zero while nothing was cut off. A chat whose reply was cut off again while it was picked up is suspended, and starts over in a
	// new session at its next message rather than going round the same failure
	ResumePending time.Time `json:"resume_pending_at,omitzero"`
	Suspended     bool      `json:"suspended,omitempty"`

	// Guards what the chat holds
	mu sync.Mutex
	// One thing is posted in the chat at a time, in the order the session wrote it
	posting sync.Mutex
	// Last activity of the session when the chat was last brought up to it, so a store that says anything may have changed is read only
	// for the sessions that did
	stamp time.Time
	// Questions of the agent the chat was asked and has not answered yet, and how many of them it did answer
	asking   *Questions
	answered int
	// The message that shows the question asked now, and the keycaps the bot set under it to answer with (prompts.go)
	question string
	keyed    []string
	// Approval prompts the chat was shown that still wait, by id
	prompted map[string]bool
	// The same prompts as the chat shows them, so each is closed where it stands once it was answered (approvals.go)
	prompts map[string]*shownPrompt
	// The session and the rules of the chat the agent was last told to follow there, so it is told again only once either changed
	tuned string
	// The reply under way was read aloud while it was written, so it is not read into a voice message as well
	read bool
	// Message of the person marked as being worked on, empty for none
	marked string
	// A command that came the way of the app that answers the one who wrote alone, whose answer goes back that way, empty for none
	private string
	// A send failed, so the chat is brought up to its session again once the wait is over
	behind time.Time
	waited time.Duration
	// A reply of the session runs, from the session saying it began one until it said it ended, which batches what is sent meanwhile by
	// the settings of a busy chat (link.go)
	busy bool
}

// The chat the message was written in, with the session it talks to: the one kept, else the newest session the chat had, else one made
// for it
func (g *Gateway) route(ctx context.Context, link *Link, message Message) (*route, error) {
	key := g.key(link, message.Chat, message.From)
	g.mu.Lock()
	r := g.routes[key]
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
		Personal: personal(link.Config, message.Chat) && message.From.ID != ""}
	peer := g.peer(r)
	if r.Session, err = store.PeerSession(ctx, r.Platform, peer); err != nil {
		return nil, err
	}
	if r.Session != "" {
		// A chat found again by its session alone was sent everything that session holds
		if r.Session, err = store.Tip(ctx, r.Session); err != nil {
			return nil, err
		}
		if r.Sent, err = newest(ctx, store, r.Session); err != nil {
			return nil, err
		}
	} else if err := g.open(ctx, link.Config, store, r); err != nil {
		return nil, err
	}
	g.mu.Lock()
	if raced := g.routes[key]; raced != nil {
		r = raced
	} else {
		g.routes[key] = r
	}
	g.mu.Unlock()
	return r, g.save(ctx, link.Config, r)
}

// What the app tells of a chat laid over what was known of it, so a title learned once is kept when a later message leaves it out
func merged(known, told Chat) Chat {
	told.Title = cmp.Or(told.Title, known.Title)
	told.Scope = cmp.Or(told.Scope, known.Scope)
	told.Kind = cmp.Or(told.Kind, known.Kind)
	if told.Thread == known.Thread {
		told.Topic = cmp.Or(told.Topic, known.Topic)
	}
	return told
}

// The chat and its person as a session records them
func (g *Gateway) peer(r *route) *sessionsv1.Peer {
	origin, _ := json.Marshal(map[string]any{"platform": r.Platform, "profile": r.Profile, "chat_id": r.Chat.ID, "chat_name": r.Chat.Title,
		"chat_type": cmp.Or(r.Chat.Kind, Direct), "thread_id": r.Chat.Thread, "chat_topic": r.Chat.Topic, "scope_id": r.Chat.Scope,
		"user_id": r.User.ID, "user_name": r.User.Name})
	peer := &sessionsv1.Peer{SessionKey: r.Key, ChatId: r.Chat.ID, ChatType: cmp.Or(r.Chat.Kind, Direct), ThreadId: r.Chat.Thread,
		DisplayName: cmp.Or(r.Chat.Title, r.User.Name), Origin: string(origin)}
	// A direct chat is one person's, so its sessions are that person's too, as are those of a chat that keeps a session for each person
	if peer.ChatType == Direct || r.Personal {
		peer.UserId = r.User.ID
	}
	return peer
}

// Makes a session for the chat, in the folder sessions of its profile start in when nothing names one, titled after the app and whoever the
// chat is with
func (g *Gateway) open(ctx context.Context, cfg *config.Config, store sessions.Store, r *route) error {
	dir, err := g.sessions.Folder(cfg)
	if err != nil {
		return err
	}
	title := ""
	if platform, ok := g.Platform(cfg, r.Platform); ok {
		with := strs.Head(strs.Line(cmp.Or(r.Chat.Title, r.User.Name, r.Chat.ID)), 60)
		// A topic with a name is told apart from the other topics of its chat by it
		if topic := strs.Head(strs.Line(r.Chat.Topic), 40); topic != "" {
			with += " · " + topic
		}
		if title, err = store.NextTitle(ctx, r.Profile, platform.Title+": "+with); err != nil {
			return err
		}
	}
	session, err := store.Create(ctx, &sessionsv1.Session{Profile: r.Profile, Source: r.Platform, Directory: dir, Title: title,
		TitleSource: sessions.TitleDerived, Peer: g.peer(r)})
	if err != nil {
		return err
	}
	r.Session, r.Sent, r.Asked, r.stamp, r.asking, r.answered, r.prompted, r.Started = session.GetId(), 0, "", time.Time{}, nil, 0, nil, ""
	// The files a reply sent count for that reply alone, and those people gave stay the chat's
	r.Files = given(r.Files)
	return nil
}

// Id of the newest message of the session's transcript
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

// Keeps the chat with the profile's sessions
func (g *Gateway) save(ctx context.Context, cfg *config.Config, r *route) error {
	store, err := g.store(cfg)
	if err != nil {
		return err
	}
	r.mu.Lock()
	data, err := json.Marshal(r)
	r.mu.Unlock()
	if err != nil {
		return err
	}
	return store.SetRoute(context.WithoutCancel(ctx), r.Platform, r.Key, string(data))
}

// Reads the chats the profile has on the app from its sessions, those not read before
func (g *Gateway) load(ctx context.Context, link *Link) ([]*route, error) {
	store, err := g.store(link.Config)
	if err != nil {
		return nil, err
	}
	entries, err := store.Routes(ctx, link.Platform.Name)
	if err != nil {
		return nil, err
	}
	own := sessions.ChatNamespace(link.Profile())
	var out []*route
	g.mu.Lock()
	defer g.mu.Unlock()
	for key, entry := range entries {
		if !strings.HasPrefix(key, own) {
			continue
		}
		if known := g.routes[key]; known != nil {
			out = append(out, known)
			continue
		}
		r := &route{}
		if json.Unmarshal([]byte(entry), r) != nil || r.Session == "" || r.Chat.ID == "" {
			continue
		}
		r.Key, r.Profile, r.Platform = key, link.Profile(), link.Platform.Name
		g.routes[key] = r
		out = append(out, r)
	}
	return out, nil
}

// Chats the profile has on the app that the host knows now
func (g *Gateway) known(link *Link) []*route {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []*route
	for _, r := range g.routes {
		if r.Profile == link.Profile() && r.Platform == link.Platform.Name {
			out = append(out, r)
		}
	}
	return out
}

// Starts the chat over in a session of its own: the one it talked to ends as the reason says, its reply stopped and its hooks told
func (g *Gateway) renew(ctx context.Context, link *Link, r *route, reason string) error {
	store, err := g.store(link.Config)
	if err != nil {
		return err
	}
	r.mu.Lock()
	old := r.Session
	err = g.open(ctx, link.Config, store, r)
	r.mu.Unlock()
	if err != nil {
		return err
	}
	g.unfollowSession(old)
	if agent, ok := g.agent(); ok {
		err = agent.Leave(ctx, old, r.Session, reason)
	} else {
		err = store.End(ctx, old, reason)
	}
	if err != nil && !errors.Is(err, sessions.ErrNotFound) {
		link.Log().Warn().Str("session", old).Err(err).Msg("The session a chat left did not end cleanly")
	}
	return g.save(ctx, link.Config, r)
}
