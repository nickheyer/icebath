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
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/id"
	_ "modernc.org/sqlite"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	matrixconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/matrix/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Default text size limit, JSON content limit before dropping HTML, and bounded event-tracking cache size.
const (
	messageLimit = matrixconfig.MessageLimit
	contentLimit = 45000
	ownKept      = 2048
)

// API request timeout and Matrix typing indicator duration.
const (
	callLimit = 60 * time.Second
	typingFor = 12 * time.Second
)

const hint = "You are on Matrix. Markdown renders as formatted text (bold, italic, strikethrough, ||spoilers||, headings, lists, " +
	"blockquotes, links, inline code, code blocks, and LaTeX math where supported). Tables render as plain text blocks. Mention room " +
	"members with @name or @user:server. To send a file, put MEDIA:/absolute/path on its own line; images, audio, and video render inline."

// Additional prompt hint appended when @room mentions are enabled.
const roomHint = " Writing @room notifies everyone in the room."

func Register(registry *gateway.Registry, hosts *Hosts) {
	if hosts == nil {
		hosts = &Hosts{}
	}
	registry.Register(gateway.Platform{
		Name:        matrixconfig.Name,
		Title:       "Matrix",
		About:       "An account on a Matrix homeserver",
		VoiceFormat: "ogg",
		Limit:       messageLimit,
		Measure:     func(text string) int { return len(text) },
		// Profiles can lower the per-message split limit below Matrix's 64 KB ceiling.
		LimitOf: func(cfg *config.Config) int { return cfg.GetInt(matrixconfig.Longest) },
		Hint:    hint,
		HintOf: func(cfg *config.Config) string {
			if cfg.GetBool(matrixconfig.RoomMentions) {
				return hint + roomHint
			}
			return hint
		},
		// Parse optional ":$eventID" suffix as a thread root ID.
		Address: func(address string) gateway.Chat {
			if at := strings.LastIndex(address, ":$"); at > 0 {
				return gateway.Chat{ID: strings.TrimSpace(address[:at]), Thread: strings.TrimSpace(address[at+1:])}
			}
			return gateway.Chat{ID: strings.TrimSpace(address)}
		},
		Access: matrixconfig.Shape,
		// Access token login resolves UserID automatically; password login requires UserID.
		Ready: func(cfg *config.Config) bool {
			token := strings.TrimSpace(cfg.GetString(matrixconfig.AccessToken)) != ""
			password := cfg.GetString(matrixconfig.Password) != "" && strings.TrimSpace(cfg.GetString(matrixconfig.UserID)) != ""
			return strings.TrimSpace(cfg.GetString(matrixconfig.Homeserver)) != "" && (token || password)
		},
		Connect: func(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
			return connect(ctx, link, *hosts)
		},
	})
}

// account manages a Matrix homeserver client and sync loop.
type account struct {
	link   *gateway.Link
	client *mautrix.Client
	syncer *syncer
	keys   *keys
	db     *sql.DB
	// Initial sync token and startup cutoff: older events of the first batch are answered only when catch-up selects them.
	first string
	since time.Time
	// Startup replay of messages sent while offline, and the store recording when each sync token was saved.
	catch  catchUp
	stamps *stamped
	// Core registries behind the reaction pickers.
	hosts Hosts
	// Time of the last processed sync response in Unix milliseconds.
	synced atomic.Int64
	// Bot display name captured at connect time.
	name string
	// HTML-to-Markdown converter for incoming formatted messages.
	reader *format.HTMLParser
	// Lifecycle context and WaitGroup for background sync and decrypt workers.
	running context.Context
	stop    context.CancelFunc
	done    chan struct{}
	work    sync.WaitGroup

	mu sync.Mutex
	// Cached room metadata, invalidated on name, alias, or membership changes.
	rooms map[id.RoomID]facts
	// Rooms marked as direct chats in m.direct account data.
	direct map[id.RoomID]bool
	// Room join timestamps for filtering pre-join history, plus in-flight joins.
	joined  map[id.RoomID]time.Time
	joining map[id.RoomID]bool
	// Recent incoming file message payloads keyed by file ID for Fetch.
	files map[string]*event.MessageEventContent
	// Bounded caches of sent event IDs, mentions, and edit event IDs.
	own    memory[id.EventID, bool]
	called memory[id.EventID, event.Mentions]
	edits  memory[id.EventID, []id.EventID]
	// Open reaction pickers keyed by their message event ID.
	pickers map[string]*picker
	// Bot reaction event IDs keyed by "<targetEventID> <emoji>" for unreact redactions.
	marks memory[string, id.EventID]
	// Thread participation cache keyed by thread root event ID.
	threads memory[id.EventID, bool]
	// Bounded caches of message senders/threads and received reactions for redaction handling.
	origins   memory[id.EventID, origin]
	reactions memory[id.EventID, gateway.Message]
	// Known slash command names and aliases normalized to lowercase.
	commands map[string]bool
	// Homeserver max upload size (-1 if unlimited, 0 if unknown).
	most int64
	// Active typing indicator cancel channels keyed by room ID.
	typing map[id.RoomID]<-chan struct{}
}

// keyFile opens the SQLite database for sync state and encryption keys in folder.
func keyFile(folder string) (*sql.DB, error) {
	uri, err := sqlitex.URI(filepath.Join(folder, "matrix.db"), "_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)&"+
		"_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	return sql.Open("sqlite", uri)
}

// connect authenticates with the homeserver, initializes E2EE, and starts the sync loop.
func connect(ctx context.Context, link *gateway.Link, hosts Hosts) (gateway.Connection, error) {
	cfg := link.Config
	user := id.UserID(strings.TrimSpace(cfg.GetString(matrixconfig.UserID)))
	token := strings.TrimSpace(cfg.GetString(matrixconfig.AccessToken))
	client, err := mautrix.NewClient(strings.TrimSpace(cfg.GetString(matrixconfig.Homeserver)), user, token)
	if err != nil {
		return nil, fmt.Errorf("Invalid Matrix homeserver URL: %w", err)
	}
	web := link.Client(0)
	web.Transport = paced{next: web.Transport}
	client.Client = web
	client.Log = zerolog.Nop()
	// Retry transient 429/5xx responses using the server's Retry-After delay.
	client.DefaultHTTPRetries = 3
	a := &account{link: link, client: client, hosts: hosts, pickers: map[string]*picker{}, rooms: map[id.RoomID]facts{}, direct: map[id.RoomID]bool{}, joined: map[id.RoomID]time.Time{},
		joining: map[id.RoomID]bool{}, files: map[string]*event.MessageEventContent{}, typing: map[id.RoomID]<-chan struct{}{},
		done: make(chan struct{})}
	a.syncer = &syncer{DefaultSyncer: mautrix.NewDefaultSyncer(), link: link, account: a}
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
		// Surface rate-limit retry delays to the gateway scheduler.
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
				return fail(errors.New("Homeserver rejected the access token. Set a valid access token or password in " +
					"/settings matrix."))
			}
			return fail(fmt.Errorf("Unable to reach Matrix homeserver: %w", err))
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
			return fail(errors.New("Homeserver rejected the account password. Update Password in /settings matrix."))
		case later(err) > 0:
			return fail(fmt.Errorf("Homeserver rate-limited login: %w.", err))
		}
		return fail(fmt.Errorf("Failed to initialize Matrix encryption: %w.", err))
	}
	// The first sync resumes from the saved token; its events from before startup are answered only when catch-up selects them.
	a.first, _ = client.Store.LoadNextBatch(ctx, client.UserID)
	a.since = time.Now().Add(-time.Minute)
	// Verify this device and unlock key backups when a recovery key is configured.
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

// device resolves the device ID for token-based logins when /whoami omits it.
func (a *account) device(ctx context.Context) {
	named := id.DeviceID(strings.TrimSpace(a.link.Config.GetString(matrixconfig.DeviceID)))
	switch {
	case a.client.DeviceID != "" && named != "" && named != a.client.DeviceID:
		a.link.Log().Warn().Stringer("named", named).Stringer("token", a.client.DeviceID).
			Msg("Configured Device ID does not match the access token's device; using the token's device")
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

// syncer wraps mautrix.DefaultSyncer with exponential backoff, permanent token/deactivation error handling, and the catch-up cursor rules.
type syncer struct {
	*mautrix.DefaultSyncer
	link    *gateway.Link
	account *account
	// Consecutive failed sync attempts.
	failed int
}

// errFreshSync restarts the sync loop without the saved cursor after the catch-up sync gave up on it.
var errFreshSync = errors.New("Matrix is starting a fresh sync without the saved cursor.")

func (s *syncer) ProcessResponse(ctx context.Context, response *mautrix.RespSync, since string) error {
	s.failed = 0
	s.account.synced.Store(time.Now().UnixMilli())
	return s.DefaultSyncer.ProcessResponse(ctx, response, since)
}

func (s *syncer) OnFailedSync(_ *mautrix.RespSync, err error) (time.Duration, error) {
	if errors.Is(err, mautrix.MUnknownToken) || errors.Is(err, mautrix.MMissingToken) || errors.Is(err, mautrix.MUserDeactivated) {
		return 0, err
	}
	if s.account.catchFailed(s.account.running, err) {
		return 0, errFreshSync
	}
	s.failed++
	wait := max(wire.Backoff(s.failed, time.Minute), later(err))
	s.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("Matrix sync failed")
	return wait, nil
}

// sync runs the Matrix /sync loop until canceled or an unrecoverable auth error occurs.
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
			a.link.Lost(errors.New("Homeserver invalidated the session. Update Access token or Password in /settings matrix."))
			return
		case errors.Is(err, mautrix.MUserDeactivated):
			a.link.Lost(errors.New("Matrix account has been deactivated. Configure another account in /settings matrix."))
			return
		case errors.Is(err, errFreshSync):
			// The cursor was cleared, so the next sync loads no token and starts fresh at once.
			continue
		}
		if time.Since(began) > time.Minute {
			failed = 0
		}
		failed++
		// Respect homeserver rate-limit delays before restarting sync.
		wait := max(wire.Backoff(failed, time.Minute), later(err))
		a.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("Matrix sync stopped unexpectedly")
		if !wire.Sleep(ctx, wait) {
			return
		}
	}
}

// later extracts the server-requested retry delay from an M_LIMIT_EXCEEDED error.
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

// background runs work tracked by a.work under the connection lifecycle context.
func (a *account) background(work func(ctx context.Context)) {
	a.work.Add(1)
	go func() {
		defer a.work.Done()
		work(a.running)
	}()
}

// Identity returns the bot's Matrix user ID, display name, and localpart alias.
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

// paced translates Matrix JSON retry_after_ms bodies on 429 responses into Retry-After headers for mautrix retries.
type paced struct {
	next http.RoundTripper
}

func (p paced) RoundTrip(request *http.Request) (*http.Response, error) {
	next := p.next
	if next == nil {
		// An icebath transport, never the default one of the program icebath runs in.
		next = httpx.Transport(os.Getenv)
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

// Message sender and optional thread root ID.
type origin struct {
	sender id.UserID
	thread string
}

// memory is a bounded FIFO cache holding at most ownKept entries (caller must hold a.mu).
type memory[K comparable, V any] struct {
	values map[K]V
	order  []K
}

// get returns the cached value for key, if present.
func (m *memory[K, V]) get(key K) (V, bool) {
	value, ok := m.values[key]
	return value, ok
}

// put inserts or updates key, evicting the oldest entry if the cache exceeds ownKept.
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

// drop removes key from the cache.
func (m *memory[K, V]) drop(key K) {
	if _, ok := m.values[key]; !ok {
		return
	}
	delete(m.values, key)
	if at := slices.Index(m.order, key); at >= 0 {
		m.order = slices.Delete(m.order, at, at+1)
	}
}
