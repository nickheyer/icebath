package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/id"
	_ "modernc.org/sqlite"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	matrixconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/matrix/config"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most bytes the text of a message holds, as it goes twice into an event, plain and as HTML, and an event of Matrix holds 65536 bytes
// at most, more again once it is encrypted. Most bytes of the content of an event sent, past which its HTML is left out. And how many
// of the events, marks and threads of the account are remembered
const (
	messageLimit = matrixconfig.MessageLimit
	contentLimit = 45000
	ownKept      = 2048
)

// Longest a call of the homeserver may take, and how long Matrix shows that the account is writing
const (
	callLimit = 60 * time.Second
	typingFor = 12 * time.Second
)

const hint = "You are on Matrix. Markdown is shown as formatted text: bold, italic, struck text, text hidden between || and ||, " +
	"headings, lists, quotes, links, code and blocks of code, and math between dollar signs where the app renders math. Tables are shown as " +
	"a block of plain text. Writing @ and a room member's name, or their Matrix id such as @name:server, mentions " +
	"them. To send a file, put MEDIA:/absolute/path on its own line, and it is uploaded into the room, where images, sound and " +
	"video play in place."

// What the agent is told besides where the profile lets a reply call on everyone in a room
const roomHint = " Writing @room calls on everyone in the room."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:        matrixconfig.Name,
		Title:       "Matrix",
		About:       "An account on a Matrix homeserver",
		VoiceFormat: "ogg",
		Limit:       messageLimit,
		Measure:     func(text string) int { return len(text) },
		// The profile may hold messages to less, never to more than an event of Matrix takes
		LimitOf: func(cfg *config.Config) int { return cfg.GetInt(matrixconfig.Longest) },
		Hint:    hint,
		HintOf: func(cfg *config.Config) string {
			if cfg.GetBool(matrixconfig.RoomMentions) {
				return hint + roomHint
			}
			return hint
		},
		// A room is named with a colon before its server, so the thread of an address is what follows the colon before a dollar sign,
		// which the id of the message a thread hangs under starts with
		Address: func(address string) gateway.Chat {
			if at := strings.LastIndex(address, ":$"); at > 0 {
				return gateway.Chat{ID: strings.TrimSpace(address[:at]), Thread: strings.TrimSpace(address[at+1:])}
			}
			return gateway.Chat{ID: strings.TrimSpace(address)}
		},
		Access: matrixconfig.Shape,
		// An access token says whose it is. A password needs the account named
		Ready: func(cfg *config.Config) bool {
			token := strings.TrimSpace(cfg.GetString(matrixconfig.AccessToken)) != ""
			password := cfg.GetString(matrixconfig.Password) != "" && strings.TrimSpace(cfg.GetString(matrixconfig.UserID)) != ""
			return strings.TrimSpace(cfg.GetString(matrixconfig.Homeserver)) != "" && (token || password)
		},
		Connect: connect,
	})
}

// A profile's account on a Matrix homeserver
type account struct {
	link   *gateway.Link
	client *mautrix.Client
	syncer *syncer
	keys   *keys
	db     *sql.DB
	// Where the sync stood as the connection opened, and whether what its first sync brings from before since is the rooms' history,
	// which is nobody's message to the agent
	first  string
	missed bool
	since  time.Time
	// Name the account shows, as it was when the connection opened
	name string
	// Reads the HTML of a message as Markdown
	reader *format.HTMLParser
	// Ends with the connection, and what closing it waits for: the sync, and the work started beside it
	running context.Context
	stop    context.CancelFunc
	done    chan struct{}
	work    sync.WaitGroup

	mu sync.Mutex
	// What is known of each room, dropped as the sync tells of a change of its name or its people
	rooms map[id.RoomID]facts
	// Rooms the account's m.direct names as direct chats
	direct map[id.RoomID]bool
	// Rooms with when the account joined them, before which a room's events are its history, and the rooms being joined now
	joined  map[id.RoomID]time.Time
	joining map[id.RoomID]bool
	// Messages the files people sent lately came in, by the id the host fetches each with, which say where the bytes are and how they
	// are decrypted
	files map[string]*event.MessageEventContent
	// Events the account sent, whom each of its messages called on, and the events by which it changed each
	own    memory[id.EventID, bool]
	called memory[id.EventID, event.Mentions]
	edits  memory[id.EventID, []id.EventID]
	// Marks the account set on messages, by message and emoji, each the event that takes it back when redacted
	marks memory[string, id.EventID]
	// Threads by the message they hang under, with whether the account takes part in each
	threads memory[id.EventID, bool]
	// Who wrote the messages handed to the host or posted by the account, by id, and where. And the marks people set, as they were handed
	// to the host, by the event that set each
	origins   memory[id.EventID, origin]
	reactions memory[id.EventID, gateway.Message]
	// Commands a user may run in the chats, by each name they answer to
	commands map[string]bool
	// Largest file the homeserver takes, read once, none when it does not say
	most int64
	// Rooms where the account shows it is writing, each with what ends the showing
	typing map[id.RoomID]<-chan struct{}
}

// The database of the account's keys and of where its sync stands, matrix.db in the folder. The path is escaped, so a folder of any name
// opens the file in it
func keyFile(folder string) (*sql.DB, error) {
	uri, err := sqlitex.URI(filepath.Join(folder, "matrix.db"), "_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)&"+
		"_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	return sql.Open("sqlite", uri)
}

// Signs the account in with a device of its own, sets up the keys of encrypted rooms and starts syncing
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	user := id.UserID(strings.TrimSpace(cfg.GetString(matrixconfig.UserID)))
	token := strings.TrimSpace(cfg.GetString(matrixconfig.AccessToken))
	client, err := mautrix.NewClient(strings.TrimSpace(cfg.GetString(matrixconfig.Homeserver)), user, token)
	if err != nil {
		return nil, fmt.Errorf("The homeserver address can't be used: %w", err)
	}
	web := link.Client(0)
	web.Transport = paced{next: web.Transport}
	client.Client = web
	client.Log = zerolog.Nop()
	// A call the homeserver turns away for being busy, or fails on its own side, is tried again after the wait it asks for
	client.DefaultHTTPRetries = 3
	a := &account{link: link, client: client, rooms: map[id.RoomID]facts{}, direct: map[id.RoomID]bool{}, joined: map[id.RoomID]time.Time{},
		joining: map[id.RoomID]bool{}, files: map[string]*event.MessageEventContent{}, typing: map[id.RoomID]<-chan struct{}{},
		done: make(chan struct{})}
	a.syncer = &syncer{DefaultSyncer: mautrix.NewDefaultSyncer(), link: link}
	client.Syncer = a.syncer
	a.running, a.stop = context.WithCancel(link.Context())
	if err := os.MkdirAll(link.Folder(), 0o700); err != nil {
		a.stop()
		return nil, err
	}
	if a.db, err = keyFile(link.Folder()); err != nil {
		a.stop()
		return nil, err
	}
	fail := func(err error) (gateway.Connection, error) {
		a.stop()
		a.db.Close()
		// A homeserver that turned the account away for calling too often is called again once the wait it asked for is over
		if wait := later(err); wait > 0 {
			return nil, &gateway.Later{Err: err, Until: time.Now().Add(wait)}
		}
		return nil, err
	}
	store, err := dbutil.NewWithDB(a.db, "sqlite")
	if err != nil {
		return fail(err)
	}
	if token != "" {
		who, err := client.Whoami(ctx)
		if err != nil {
			if errors.Is(err, mautrix.MUnknownToken) {
				return fail(errors.New("The homeserver does not take the access token. Put a new one, or the password, into " +
					"/settings matrix."))
			}
			return fail(fmt.Errorf("The homeserver could not be reached: %w", err))
		}
		client.UserID, client.DeviceID = who.UserID, who.DeviceID
		a.device(ctx)
	}
	var login *mautrix.ReqLogin
	if token == "" {
		login = &mautrix.ReqLogin{Type: mautrix.AuthTypePassword, Identifier: mautrix.UserIdentifier{
			Type: mautrix.IdentifierTypeUser, User: string(user)}, Password: cfg.GetString(matrixconfig.Password),
			InitialDeviceDisplayName: "icebath"}
	}
	if err := a.setup(ctx, store, login); err != nil {
		switch {
		case errors.Is(err, mautrix.MForbidden):
			return fail(errors.New("The homeserver does not take the account's password. Put the right one into Password in " +
				"/settings matrix."))
		case later(err) > 0:
			return fail(fmt.Errorf("The homeserver turned the account away for calling it too often: %w.", err))
		}
		return fail(fmt.Errorf("The keys of encrypted rooms could not be set up: %w.", err))
	}
	// Where the last sync left off is kept with the keys: with none, or where the profile skips what it missed, what the first sync brings
	// from before the minute it connected in is the rooms' history, which is nobody's message to the agent. With one, what was written
	// since is still read. Later syncs bring what is new, whatever the clock of this computer says
	a.first, _ = client.Store.LoadNextBatch(ctx, client.UserID)
	a.missed, a.since = a.first == "" || cfg.GetBool(matrixconfig.SkipMissed), time.Now().Add(-time.Minute)
	// A device its account verified is trusted by the account's other devices, which then share the keys of encrypted rooms with it
	a.keys.trust(ctx)
	if shown, err := client.GetOwnDisplayName(ctx); err == nil && shown != nil {
		a.name = shown.DisplayName
	}
	a.reader = a.reading()
	var chats event.DirectChatsEventContent
	if err := client.GetAccountData(ctx, event.AccountDataDirectChats.Type, &chats); err == nil {
		a.directs(&chats)
	}
	a.syncer.OnSync(a.entered)
	a.syncer.OnEventType(event.EventMessage, func(ctx context.Context, evt *event.Event) { a.arrived(ctx, evt) })
	a.syncer.OnEventType(event.EventSticker, func(ctx context.Context, evt *event.Event) { a.arrived(ctx, evt) })
	a.syncer.OnEventType(event.EventReaction, func(ctx context.Context, evt *event.Event) { a.reacted(ctx, evt) })
	a.syncer.OnEventType(event.EventRedaction, func(ctx context.Context, evt *event.Event) { a.redacted(ctx, evt) })
	a.syncer.OnEventType(event.StateMember, func(ctx context.Context, evt *event.Event) { a.member(evt) })
	a.syncer.OnEventType(event.StateRoomName, func(ctx context.Context, evt *event.Event) { a.forget(evt.RoomID) })
	a.syncer.OnEventType(event.StateCanonicalAlias, func(ctx context.Context, evt *event.Event) { a.forget(evt.RoomID) })
	a.syncer.OnEventType(event.AccountDataDirectChats, func(ctx context.Context, evt *event.Event) {
		a.directs(evt.Content.AsDirectChats())
	})
	go a.sync(a.running)
	return a, nil
}

// Finds the device of an access token whose homeserver did not name it: the one the profile names, otherwise the account's only device. One
// the profile names that is not the token's is said in the log, as a token can only ever speak for its own device
func (a *account) device(ctx context.Context) {
	named := id.DeviceID(strings.TrimSpace(a.link.Config.GetString(matrixconfig.DeviceID)))
	switch {
	case a.client.DeviceID != "" && named != "" && named != a.client.DeviceID:
		a.link.Log().Warn().Stringer("named", named).Stringer("token", a.client.DeviceID).
			Msg("The device in /settings matrix does not match the access token's device, so the token's device is used")
	case a.client.DeviceID == "":
		a.client.DeviceID = named
	}
	if a.client.DeviceID != "" {
		return
	}
	asked := &mautrix.ReqQueryKeys{DeviceKeys: mautrix.DeviceKeysRequest{a.client.UserID: mautrix.DeviceIDList{}}}
	found, err := a.client.QueryKeys(ctx, asked)
	if err != nil || len(found.DeviceKeys[a.client.UserID]) != 1 {
		return
	}
	for only := range found.DeviceKeys[a.client.UserID] {
		a.client.DeviceID = only
	}
}

// The sync of the account as mautrix runs it, but a sync that falls is said in the log and waited out longer each time it falls again,
// and at least as long as the homeserver asks. One no wait mends, a token the homeserver took away or never got or an account it shut,
// ends the sync
type syncer struct {
	*mautrix.DefaultSyncer
	link *gateway.Link
	// Syncs that fell in a row
	failed int
}

func (s *syncer) ProcessResponse(ctx context.Context, response *mautrix.RespSync, since string) error {
	s.failed = 0
	return s.DefaultSyncer.ProcessResponse(ctx, response, since)
}

func (s *syncer) OnFailedSync(_ *mautrix.RespSync, err error) (time.Duration, error) {
	if errors.Is(err, mautrix.MUnknownToken) || errors.Is(err, mautrix.MMissingToken) || errors.Is(err, mautrix.MUserDeactivated) {
		return 0, err
	}
	s.failed++
	wait := max(wire.Backoff(s.failed, time.Minute), later(err))
	s.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("The sync with the homeserver fell")
	return wait, nil
}

// Syncs with the homeserver until the connection ends, starting again after a wait each time the sync stops. A token the homeserver
// took away or never got, and an account it shut, end the connection, as no wait mends them
func (a *account) sync(ctx context.Context) {
	defer close(a.done)
	failed := 0
	for ctx.Err() == nil {
		began := time.Now()
		err := a.client.SyncWithContext(ctx)
		if ctx.Err() != nil {
			return
		}
		switch {
		case errors.Is(err, mautrix.MUnknownToken), errors.Is(err, mautrix.MMissingToken):
			a.link.Lost(errors.New("The homeserver signed the account's device out. Put a new access token, or the password, into " +
				"/settings matrix."))
			return
		case errors.Is(err, mautrix.MUserDeactivated):
			a.link.Lost(errors.New("The homeserver deactivated the account. Set another account in /settings matrix."))
			return
		}
		if time.Since(began) > time.Minute {
			failed = 0
		}
		failed++
		// A homeserver that turned the sync away for coming too often is left alone for as long as it asked
		wait := max(wire.Backoff(failed, time.Minute), later(err))
		a.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("The sync with the homeserver stopped")
		if !wire.Sleep(ctx, wait) {
			return
		}
	}
}

// How long the homeserver asked to be left alone, as it turned a call away for coming too often. None for another failure or where it
// did not say
func later(err error) time.Duration {
	var refused mautrix.HTTPError
	if !errors.As(err, &refused) || !errors.Is(err, mautrix.MLimitExceeded) {
		return 0
	}
	if refused.RespError != nil {
		if wait, ok := refused.RespError.ExtraData["retry_after_ms"].(float64); ok && wait > 0 {
			return time.Duration(wait) * time.Millisecond
		}
	}
	if refused.Response != nil {
		if seconds, err := strconv.Atoi(refused.Response.Header.Get("Retry-After")); err == nil && seconds > 0 {
			return time.Duration(seconds) * time.Second
		}
	}
	return 0
}

// Runs work beside the sync, bound to the connection, which closing waits for
func (a *account) background(work func(ctx context.Context)) {
	a.work.Add(1)
	go func() {
		defer a.work.Done()
		work(a.running)
	}()
}

// The account, by its id, the name it shows and the name of its id, each of which a message calls it by after an at sign
func (a *account) Identity() gateway.Person {
	return gateway.Person{ID: string(a.client.UserID), Name: strs.Filled(a.name, a.client.UserID.Localpart()),
		Aliases: []string{a.client.UserID.Localpart()}, Bot: true}
}

func (a *account) Close() error {
	a.stop()
	a.client.StopSync()
	ended := make(chan struct{})
	go func() {
		<-a.done
		a.work.Wait()
		close(ended)
	}()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
	}
	return a.db.Close()
}

// What carries the calls of the homeserver. A refusal for calling too often that says how long to wait in its body alone, as Matrix's
// retry_after_ms, is given that wait as Retry-After too, which is the wait the client sits out before it tries again
type paced struct {
	next http.RoundTripper
}

func (p paced) RoundTrip(request *http.Request) (*http.Response, error) {
	next := p.next
	if next == nil {
		next = http.DefaultTransport
	}
	response, err := next.RoundTrip(request)
	if err != nil || response.StatusCode != http.StatusTooManyRequests || response.Header.Get("Retry-After") != "" {
		return response, err
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	response.Body.Close()
	if err != nil {
		return nil, err
	}
	response.Body, response.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	var refusal struct {
		Wait int64 `json:"retry_after_ms"`
	}
	if json.Unmarshal(body, &refusal) == nil && refusal.Wait > 0 {
		response.Header.Set("Retry-After", strconv.FormatInt((refusal.Wait+999)/1000, 10))
	}
	return response, nil
}

// Who wrote a message, and the thread it was written in, empty outside one
type origin struct {
	sender id.UserID
	thread string
}

// Values remembered by key, the oldest let go once more than ownKept are. Read and changed with the account's lock held
type memory[K comparable, V any] struct {
	values map[K]V
	order  []K
}

// The value kept for the key, false for none
func (m *memory[K, V]) get(key K) (V, bool) {
	value, ok := m.values[key]
	return value, ok
}

// Keeps the value for the key
func (m *memory[K, V]) put(key K, value V) {
	if m.values == nil {
		m.values = map[K]V{}
	}
	if _, ok := m.values[key]; !ok {
		m.order = append(m.order, key)
		for len(m.order) > ownKept {
			delete(m.values, m.order[0])
			m.order = m.order[1:]
		}
	}
	m.values[key] = value
}

// Lets go of the value kept for the key
func (m *memory[K, V]) drop(key K) {
	if _, ok := m.values[key]; !ok {
		return
	}
	delete(m.values, key)
	if at := slices.Index(m.order, key); at >= 0 {
		m.order = slices.Delete(m.order, at, at+1)
	}
}
