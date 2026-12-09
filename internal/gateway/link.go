package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Connection states for a profile app
const (
	Connecting = "connecting"
	Connected  = "connected"
	// The last try failed, and another comes once its wait is over
	Failed = "failed"
)

// How often the host checks which connections its profiles want, and retries failed connections
const keepEvery = 5 * time.Second

// Maximum time the host waits for unfinished work while closing, and the minimum and maximum retry delay for a failed connection
const (
	closeWait  = 10 * time.Second
	firstRetry = 5 * time.Second
	lastRetry  = 5 * time.Minute
)

// Number of recent message IDs a connection remembers, so a copy the app sends again is not answered twice
const seenKept = 2048

// A profile connection to one chat app, shared by its adapter and the host: the settings it connects with, the destination for arriving
// messages, and its current state
type Link struct {
	// Profile settings, and the app section within them
	Config   *config.Config
	Settings config.View
	Platform Platform

	host *Gateway
	// For a connection without a host: the receiver for arriving messages, the callback for a dropped connection, and the callback for
	// notices to the user
	arrive func(Message)
	fell   func(error)
	told   func(string)
	// Ends with the connection: what the adapter listens and waits on is bound to it
	ctx    context.Context
	cancel context.CancelFunc
	// Fingerprint of the settings the connection was made with, so a change in the app settings rebuilds it
	made string

	mu      sync.Mutex
	conn    Connection
	state   string
	problem string
	since   time.Time
	tries   int
	next    time.Time
	// The connection start time at which sessions moved to the app and claimed by an icebath that ended were last returned to waiting
	// (handoff.go)
	reclaimed time.Time
	// Sessions moved to the app, claimed before the earlier icebath released them, by the time that was first seen (handoff.go)
	awaited map[string]time.Time
	// The action the connection waits for from the user, for example a code to type on their phone. Empty when nothing is pending
	note string
	// needs is the program the app waits for before it connects, or empty (Needs)
	needs string
	// remedy is the switch the app's row offers to turn on so it connects, or nil (Offers)
	remedy *Remedy
	// HTTP servers for the adapter, closed with the connection
	servers []*http.Server
	// IDs of recently seen messages, oldest first
	seen []string
	// IDs of messages recently answered or sent to a session, oldest first (edited.go)
	taken []string
	// The chats the connection last listed for a tool that sends messages, and when (directory.go)
	listed   []Chat
	listedAt time.Time
	// Queued messages per chat, so each chat handles its messages in arrival order
	lanes map[string][]Message
	// The app refused a draft, for example from an account without drafts, so replies grow through message edits (stream.go)
	undrafted bool
	// Releases the lock on the signed-in account, nil while no lock is held, and the account last refused because another profile
	// connects it. The connection does not retry while that profile keeps the account (accounts.go)
	account func()
	refused Person
	// The commands last sent to an app with a command menu, as one text, and the time of the last check (events.go)
	menu   string
	menuAt time.Time
	// The parent connection, from another profile, through which this profile answers chats, nil when the connection is its own, and the
	// lent connections, by profile, through which other profiles answer chats (profiles.go)
	parent *Link
	lent   map[string]*Link
	// woken wakes the link's catch-up loop when a chat falls behind (follow.go)
	woken chan struct{}
	// The retry timer of the answers the connection's chats are owed wakes on retrying, nil while no timer runs, and crashed has the row
	// of the answer each chat was owed as icebath started again, by the key of the chat, which the boot sweep sends (obligations.go)
	retrying chan struct{}
	crashed  map[string]int64
}

// wakes returns the channel the link's catch-up loop wakes on, made on first use.
func (l *Link) wakes() chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.woken == nil {
		l.woken = make(chan struct{}, 1)
	}
	return l.woken
}

// late has the chat brought up to its session again once its wait is over, and wakes the catch-up loop to time it. A chat past its last
// wait sets none and wakes nothing.
func (l *Link) late(r *route) {
	if !r.late() {
		return
	}
	select {
	case l.wakes() <- struct{}{}:
	default:
	}
}

// The profile name for the connection
func (l *Link) Profile() string {
	return l.Config.Profile()
}

// Context that ends with the connection
func (l *Link) Context() context.Context {
	return l.ctx
}

// Profile folder for the connection's own files, for example device keys or the sync position
func (l *Link) Folder() string {
	return Folder(l.Config, l.Platform.Name)
}

// Profile folder for app files, for app plugin features that work without a connection, for example a tool that reads connection output
func Folder(cfg *config.Config, name string) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "gateway", name)
}

// HTTP client for app requests, using the proxy and certificate authorities of the environment Env gives. No timeout when zero
func (l *Link) Client(timeout time.Duration) *http.Client {
	return httpx.Client(l.Env(), timeout)
}

// The environment that sets the proxy and the certificate authorities for app requests and sockets, as Env gives it
func (l *Link) Env() httpx.Env {
	return Env(l.Config)
}

// Env is the profile environment while the profile trusts it for chat apps, else that environment without its proxy and certificate
// authority variables, so every chat app connection goes direct and checks its server against the system's authorities
func Env(cfg *config.Config) httpx.Env {
	if cfg.GetBool(gatewayconfig.TrustEnv) {
		return cfg.Getenv
	}
	return httpx.Untrusted(cfg.Getenv)
}

// Logger with records that name the app and the profile. Before the process log receives a record, said rewrites its text: the message,
// and every field value that is text, an error or contains text
func (l *Link) Log() *zerolog.Logger {
	logger := log.Output(logx.Rewritten(logx.Out, l.said)).With().Str("app", l.Platform.Name).Str("profile", l.Profile()).Logger()
	return &logger
}

// Passes an arriving message to the host and returns right away. Messages in one chat are handled one after another in arrival order,
// and messages in different chats are handled in parallel
func (l *Link) Receive(message Message) {
	if message.Time.IsZero() {
		message.Time = time.Now()
	}
	lane := message.Chat.ID + "\x00" + message.Chat.Thread
	l.mu.Lock()
	// An app may deliver a message again, so each message is taken once, keyed by its ID within its chat because IDs may repeat across
	// chats
	if message.ID != "" && message.Press == nil && message.Reaction == nil && !message.Edited && !message.Withdrawn {
		id := message.Chat.ID + "\x00" + message.ID
		if slices.Contains(l.seen, id) {
			l.mu.Unlock()
			return
		}
		if l.seen = append(l.seen, id); len(l.seen) > seenKept {
			l.seen = l.seen[len(l.seen)-seenKept:]
		}
	}
	if l.host == nil {
		l.mu.Unlock()
		l.arrive(message)
		return
	}
	waiting, running := l.lanes[lane]
	l.lanes[lane] = append(waiting, message)
	l.mu.Unlock()
	if running {
		return
	}
	l.host.background(func() {
		for {
			l.mu.Lock()
			queue := l.lanes[lane]
			if len(queue) == 0 || l.ctx.Err() != nil {
				delete(l.lanes, lane)
				l.mu.Unlock()
				return
			}
			next := queue[0]
			l.lanes[lane] = queue[1:]
			l.mu.Unlock()
			l.host.receive(l, l.batch(lane, next))
		}
	})
}

// Reports to the host that a user opened a chat without writing there yet, for example an app thread they started with the bot or the
// app page for their direct chat with it. When the profile admits them, the chat session is prepared the same way their first message
// would prepare it, so the app details about the chat reach the session before they write. The agent hears nothing about it and nothing
// is posted. It returns right away and waits its turn in the chat message queue
func (l *Link) Opened(chat Chat, person Person) {
	if l.host == nil {
		return
	}
	l.Receive(Message{Chat: chat, From: person, opening: true})
}

// batchable reports whether a message is plain text that a user wrote, so the next texts from the same user can join it
func batchable(message Message) bool {
	text := strings.TrimSpace(message.Text)
	return text != "" && !strings.HasPrefix(text, "/") && len(message.Files) == 0 && message.Press == nil && message.Reaction == nil &&
		!message.Edited && !message.Withdrawn && !message.Stop && !message.Spoken && !message.Private
}

// The message joined with the texts the same user sent right after it in the same chat, when the profile batches messages, so a thought
// sent in pieces gets one answer. Each piece must arrive within the profile delay after the previous piece, or within the longer split
// delay after a piece that fills the app message limit, because the app may have split a longer message. While a reply runs, the busy
// chat delay applies instead, and the batch stays open no longer than the busy limit after the first piece
func (l *Link) batch(lane string, message Message) Message {
	if !batchable(message) {
		return message
	}
	delay := l.Config.GetDuration(gatewayconfig.BatchDelay)
	split := max(l.Config.GetDuration(gatewayconfig.BatchSplitDelay), delay)
	// While a reply runs, a quiet gap in the busy chat closes a burst, which stays open no longer than the busy limit after the first
	// message
	var deadline time.Time
	if l.busy(message) {
		delay = l.Config.GetDuration(gatewayconfig.BusyGap)
		split = max(split, delay)
		if most := l.Config.GetDuration(gatewayconfig.BusyCap); most > 0 {
			deadline = time.Now().Add(most)
		}
	}
	if delay <= 0 {
		return message
	}
	limit := l.Platform.limit(l.Config)
	last := message.Text
	for {
		wait := delay
		if limit > 0 && l.Platform.measure(last) >= limit*9/10 {
			wait = split
		}
		if !deadline.IsZero() {
			if wait = min(wait, time.Until(deadline)); wait <= 0 {
				return message
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-l.ctx.Done():
			timer.Stop()
			return message
		}
		l.mu.Lock()
		queue := l.lanes[lane]
		if len(queue) == 0 || !batchable(queue[0]) || queue[0].From.ID != message.From.ID {
			l.mu.Unlock()
			return message
		}
		more := queue[0]
		l.lanes[lane] = queue[1:]
		l.mu.Unlock()
		message.Text += "\n" + more.Text
		message.Mentioned = message.Mentioned || more.Mentioned
		message.Others = message.Others && more.Others
		message.Time, last = more.Time, more.Text
	}
}

// Whether a reply is running in the chat session where the message was written
func (l *Link) busy(message Message) bool {
	if l.host == nil {
		return false
	}
	key := l.host.key(l, message.Chat, message.From)
	l.host.mu.Lock()
	r := l.host.routes[key]
	l.host.mu.Unlock()
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.busy
}

// Tells the profile user what the connection needs from them, for example a code to type on their phone. The text shows in the app and
// stays with the connection state until the next notice. Empty text means the connection needs nothing more. App setting values in
// the text appear the way the settings write them
func (l *Link) Tell(text string) {
	text = l.said(text)
	if l.host == nil {
		l.told(text)
		return
	}
	l.mu.Lock()
	l.note = text
	l.mu.Unlock()
	if text != "" {
		l.host.sessions.TellIn(l.Profile(), text)
	}
}

// Needs marks the app as waiting for the program, which the chat apps page installs on a key press.
// The app's state says it, and the next connection made clears it.
func (l *Link) Needs(program string) {
	l.mu.Lock()
	l.needs = program
	l.mu.Unlock()
}

// An app setting switch that may let the app connect, which the app row offers to turn on
type Remedy struct {
	// Key is the switch's setting.
	Key string
	// State is the row's state while the remedy is offered.
	State string
	// Ask is the question asked before the switch is turned on.
	Ask string
}

// Offers puts the remedy on the app's row until the next connection made.
func (l *Link) Offers(remedy Remedy) {
	l.mu.Lock()
	l.remedy = &remedy
	l.mu.Unlock()
}

// Lost reports that the connection dropped and cannot recover on its own, for example after the app revoked a token. The host closes the
// connection and connects again after a wait, and never before the time that a Later error sets. A connection without a host passes the
// error to its fell callback instead.
func (l *Link) Lost(err error) {
	if l.host == nil {
		l.fell(err)
		return
	}
	l.mu.Lock()
	if l.state != Connected {
		l.mu.Unlock()
		return
	}
	conn := l.conn
	l.conn = nil
	l.fail(err)
	problem, next := l.problem, l.next
	l.mu.Unlock()
	l.host.counted(linkKey{l.Profile(), l.Platform.Name}, false)
	// Chat app event hooks learn that the connection dropped, why, and when the next retry happens
	l.host.event(l.ctx, l, "disconnected", map[string]any{"profile": l.Profile(), "error": problem, "retry_at": next.UTC().Format(time.RFC3339)})
	if conn != nil {
		conn.Close()
	}
	l.letGo()
}

// fail marks the connection failed and schedules the next try after a wait that doubles with each try up to the maximum retry delay, or
// at the time that a Later error sets when that time is further off. The caller holds the lock.
func (l *Link) fail(err error) {
	l.tries++
	wait := firstRetry
	for range l.tries - 1 {
		if wait *= 2; wait >= lastRetry {
			wait = lastRetry
			break
		}
	}
	if later, ok := errors.AsType[*Later](err); ok {
		wait = max(wait, time.Until(later.Until))
	}
	// The reason shows every app setting value the way the settings write it, with secrets masked
	why := l.said(err.Error())
	l.state, l.problem, l.since, l.next = Failed, strs.Full(why), time.Now(), time.Now().Add(wait)
	l.Log().Warn().Str("error", why).Str("again", strs.Span(wait)).Msg("A chat app is not connected")
}

// A connection failure that no retry can fix before the given time, for example an account the app suspended for a while. Passed to Lost
// or returned by Connect, it delays the next retry until that time. Its error explains why, and until when if the app reported it
type Later struct {
	Err   error
	Until time.Time
}

func (l *Later) Error() string { return l.Err.Error() }

func (l *Later) Unwrap() error { return l.Err }

// The setting text under the key the way the settings write it, with every ${NAME} kept and surrounding spaces trimmed. Connection
// messages quote setting values this way, so they never reveal the value behind a variable reference
func (l *Link) Written(key string) string {
	return strings.TrimSpace(cast.ToString(l.Config.Written(key)))
}

// Serves the handler at the address until the connection closes, for an app that posts its messages to icebath. Returns the bound
// address, which includes the chosen port when the requested port was zero. Without an address nothing listens, and posts arrive only
// through the HTTP API. Written is the address the way the settings write it, which an error message quotes
func (l *Link) Serve(address, written string, handler http.Handler) (string, error) {
	if address = strings.TrimSpace(address); address == "" {
		return "", nil
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return "", fmt.Errorf("%s can't listen at %s. Stop the program that uses the address, or change the address in the %s settings. "+
			"The error was: %w", l.Platform.Title, strings.TrimSpace(written), l.Platform.Title, httpx.Unaddressed(err))
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return l.ctx }}
	l.mu.Lock()
	l.servers = append(l.servers, server)
	l.mu.Unlock()
	go func() {
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			l.Lost(err)
		}
	}()
	return listener.Addr().String(), nil
}

// Detached returns a connection without a host. It ends with the context, passes arriving messages to arrive, calls fell when the adapter
// reports a lost connection, and passes notices for the user to told.
func Detached(ctx context.Context, cfg *config.Config, platform Platform, arrive func(Message), fell func(error), told func(string)) *Link {
	link := &Link{Config: cfg, Settings: cfg.View(gatewayconfig.Platform(platform.Name)), Platform: platform, arrive: arrive, fell: fell,
		told: told, state: Connected, since: time.Now()}
	link.ctx, link.cancel = context.WithCancel(ctx)
	context.AfterFunc(link.ctx, func() {
		link.mu.Lock()
		servers := link.servers
		link.servers = nil
		link.mu.Unlock()
		for _, server := range servers {
			server.Close()
		}
	})
	return link
}

// connection returns the live connection, through the parent connection when another profile answers chats for this profile. It returns
// ErrOffline when no connection is live.
func (l *Link) connection() (Connection, error) {
	if l.parent != nil {
		return l.parent.connection()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn == nil || l.state != Connected {
		return nil, ErrOffline
	}
	return l.conn, nil
}

// The time the connection entered its current state. A lent connection reports the time from the parent connection it answers through
func (l *Link) standing() time.Time {
	if l.parent != nil {
		return l.parent.standing()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.since
}

// Ends the connection and its servers, and releases the signed-in account once the connection closed
func (l *Link) close() error {
	defer l.letGo()
	l.cancel()
	l.mu.Lock()
	conn, servers := l.conn, l.servers
	l.conn, l.servers = nil, nil
	l.mu.Unlock()
	wait := l.host.config.GetDuration(gatewayconfig.DisconnectTimeout)
	for _, server := range servers {
		stop, cancel := context.WithTimeout(context.Background(), max(wait, time.Second))
		server.Shutdown(stop)
		cancel()
	}
	if conn == nil {
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- conn.Close() }()
	if wait <= 0 {
		return nil
	}
	select {
	case err := <-done:
		return err
	case <-time.After(wait):
		return fmt.Errorf("%s did not sign off within %s.", l.Platform.Title, strs.Span(wait))
	}
}

// The state of a profile app connection, for the people who maintain it
type Status struct {
	Profile  string
	Platform Platform
	// The profile has it turned on and set up
	Wanted bool
	// This icebath keeps the profile app connections. Another icebath on the computer may keep them instead
	Here bool
	// Connecting, Connected or Failed. Empty when this icebath does not keep the connection
	State string
	// Why the last try failed
	Problem string
	// The action the connection waits for from the user. Empty when nothing is pending
	Note string
	// Needs is the program the app waits for before it connects, or empty
	Needs string
	// Remedy is the switch the app's row offers to turn on so it connects, or nil
	Remedy *Remedy
	// The time it entered this state, and the next retry time for a failed connection
	Since, Next time.Time
	// The signed-in account, as far as the app reported it
	Identity Person
	// Consecutive failed tries, and the number of connects and drops since this process started
	Tries, Connects, Losses int
}

// tally counts how often a profile app connection connected and dropped in this process. It outlives each single connection.
type tally struct {
	connects, losses int
}

// Counts a profile app connection that connected, or an established connection that dropped
func (g *Gateway) counted(key linkKey, connected bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.tallies == nil {
		g.tallies = map[linkKey]tally{}
	}
	t := g.tallies[key]
	if connected {
		t.connects++
	} else {
		t.losses++
	}
	g.tallies[key] = t
}

// fingerprint returns a digest of every setting in the app's section, so changing one rebuilds the connection. The home chat is left out
// because it only sets the delivery destination and a connection may set it itself. So are the settings the host reads on each reply:
// how chats show the work on a reply, task cards and notice delivery, which /verbose and /footer in a chat can change. The words an app
// shows while the agent thinks count, because the connection reads them.
func fingerprint(cfg *config.Config, platform Platform) string {
	name := platform.Name
	hosted := []string{gatewayconfig.Home(name), gatewayconfig.TaskCards(name), gatewayconfig.NoticeDelivery(name)}
	for _, leaf := range []string{gatewayconfig.LeafProgress, gatewayconfig.LeafGrouping, gatewayconfig.LeafCleanup,
		gatewayconfig.LeafStreaming, gatewayconfig.LeafInterim, gatewayconfig.LeafLongRunning,
		gatewayconfig.LeafBusyDetail, gatewayconfig.LeafSteerAck, gatewayconfig.LeafReasoning, gatewayconfig.LeafReasoningStyle,
		gatewayconfig.LeafThinking, gatewayconfig.LeafFriendly, gatewayconfig.LeafLiveStatus, gatewayconfig.LeafQuietWarnings,
		gatewayconfig.LeafFooter, gatewayconfig.LeafFooterFields, gatewayconfig.LeafSummary, gatewayconfig.LeafTyping, gatewayconfig.LeafStill} {
		hosted = append(hosted, gatewayconfig.Display(name, leaf))
	}
	hash := sha256.New()
	// The proxy switch counts too, so turning it makes every connection again on the environment Env gives
	fmt.Fprintf(hash, "%s=%v\x00", gatewayconfig.TrustEnv, cfg.Get(gatewayconfig.TrustEnv))
	if section, ok := cfg.Section(gatewayconfig.Platform(name)); ok {
		for _, setting := range section.Settings {
			if slices.Contains(hosted, setting.Key) {
				continue
			}
			fmt.Fprintf(hash, "%s=%v\x00", setting.Key, cfg.Get(setting.Key))
		}
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// The chat app connections as a service in this icebath. Run results go out through them, so they stop after the runs stop
func (g *Gateway) Service() runner.Service {
	return runner.Service{Name: "chatapps", Title: "Chat apps", About: "Maintains chat app connections for the profiles that this icebath runs",
		Limit: g.config.GetDuration(gatewayconfig.DisconnectTimeout) + closeWait, Last: true, Claims: true}
}

// Maintains the connections for the profiles this icebath runs while the service runs, checking them now and at a short interval after
// that, and checking the media caches now and every hour after that. When the service stops, every connection closes and the host
// waits for the work started for their chats, so no chat app stays connected while the service is down
func (g *Gateway) Start(ctx context.Context, _ *runner.Runner) error {
	g.mu.Lock()
	g.up = true
	g.mu.Unlock()
	defer g.down()
	g.keep()
	g.started(ctx)
	g.tidy()
	tidied := time.Now()
	return runner.Every(ctx, func() time.Duration { return keepEvery }, func(context.Context) error {
		g.keep()
		if time.Since(tidied) >= tidyEvery {
			g.tidy()
			tidied = time.Now()
		}
		return nil
	})
}

// Ends every connection at once when the chat app service stops, and waits a while for the work started for their chats
func (g *Gateway) down() {
	g.mu.Lock()
	g.up = false
	links := make([]*Link, 0, len(g.links))
	for _, link := range g.links {
		links = append(links, link)
	}
	g.links = map[linkKey]*Link{}
	g.mu.Unlock()
	var closing sync.WaitGroup
	for _, link := range links {
		closing.Go(func() { g.drop(link) })
	}
	closing.Wait()
	done := make(chan struct{})
	go func() {
		g.group.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(closeWait):
		log.Warn().Msg("Chat app work did not finish in time when the service stopped")
	}
}

// Whether the chat app service runs in this icebath
func (g *Gateway) running() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.up
}

// Why the chat apps are not ready: every wanted app in a profile this icebath runs that is not connected, with the reason. Empty once all
// wanted apps are connected
func (g *Gateway) Unready() string {
	g.mu.Lock()
	links := make([]*Link, 0, len(g.links))
	for _, link := range g.links {
		links = append(links, link)
	}
	g.mu.Unlock()
	var waiting []string
	for _, link := range links {
		link.mu.Lock()
		state, problem := link.state, link.problem
		link.mu.Unlock()
		switch state {
		case Connected:
		case Failed:
			waiting = append(waiting, link.Platform.Title+" of "+link.Config.Profile()+" did not connect: "+
				strs.Full(strs.Line(strs.Filled(problem, "the last try failed"))))
		default:
			waiting = append(waiting, link.Platform.Title+" of "+link.Config.Profile()+" is connecting.")
		}
	}
	slices.Sort(waiting)
	return strings.Join(waiting, " ")
}

// Aligns the connections with the settings for every profile this icebath runs: it connects each app that is turned on and set up,
// retries a failed connection once its wait is over, rebuilds a connection with changed settings, and closes a connection that is no
// longer wanted. It does nothing while the chat app service is down
func (g *Gateway) keep() {
	if g.ctx.Err() != nil || !g.running() {
		return
	}
	wanted := map[linkKey]bool{}
	for _, profile := range g.runner.Scheduled() {
		cfg := g.settings(profile)
		for _, platform := range g.Platforms(cfg) {
			if !Wanted(cfg, platform) {
				continue
			}
			key := linkKey{profile, platform.Name}
			wanted[key] = true
			g.ensure(key, cfg, platform)
		}
		// People approved in another icebath get a greeting through the connections in this icebath
		g.access.Greet(g.ctx, cfg)
	}
	// A connection that reported its signed-in account only after connecting takes that account now
	g.signed()
	// App command menus follow the commands as they change
	g.republish()
	// Sessions moved to an app from elsewhere continue in its home chat
	g.mu.Lock()
	links := make([]*Link, 0, len(g.links))
	for _, link := range g.links {
		links = append(links, link)
	}
	g.mu.Unlock()
	for _, link := range links {
		g.handed(g.ctx, link)
	}
	g.mu.Lock()
	var gone []*Link
	for key, link := range g.links {
		if !wanted[key] {
			gone = append(gone, link)
			delete(g.links, key)
		}
	}
	g.mu.Unlock()
	for _, link := range gone {
		g.drop(link)
	}
}

// ensure makes the connection when the profile app has no connection, and makes it again when its settings changed or the wait after a
// failure is over
func (g *Gateway) ensure(key linkKey, cfg *config.Config, platform Platform) {
	made := fingerprint(cfg, platform)
	g.mu.Lock()
	link := g.links[key]
	g.mu.Unlock()
	if link != nil {
		link.mu.Lock()
		same, state, due := link.made == made, link.state, !link.next.After(time.Now())
		tries, refused := link.tries, link.refused
		link.mu.Unlock()
		switch {
		case !same:
			// Settings made again may sign in as another account
			tries, refused = 0, Person{}
		case state != Failed || !due:
			return
		}
		g.mu.Lock()
		delete(g.links, key)
		g.mu.Unlock()
		g.drop(link)
		link = g.link(cfg, platform, made)
		link.tries, link.refused = tries, refused
	} else {
		link = g.link(cfg, platform, made)
	}
	g.mu.Lock()
	// The service went down meanwhile, which ended every connection: none is made after it
	if !g.up {
		g.mu.Unlock()
		link.cancel()
		return
	}
	g.links[key] = link
	g.mu.Unlock()
	g.background(func() { g.connect(link) })
}

// link returns a new link from the settings profile to the app, before it connects
func (g *Gateway) link(cfg *config.Config, platform Platform, made string) *Link {
	link := &Link{Config: cfg, Settings: cfg.View(gatewayconfig.Platform(platform.Name)), Platform: platform, host: g, made: made,
		state: Connecting, since: time.Now(), lanes: map[string][]Message{}}
	link.ctx, link.cancel = context.WithCancel(g.ctx)
	return link
}

// connect connects within the timeout from the settings, then sends each chat the session output that arrived while nothing was connected.
// While connected, the signed-in account belongs to this profile only. When another profile already connects that account, connect closes
// the new connection and leaves the other connection untouched (accounts.go)
func (g *Gateway) connect(link *Link) {
	if refusal := g.waiting(link); refusal != nil {
		link.mu.Lock()
		if link.ctx.Err() == nil {
			link.fail(refusal)
		}
		link.mu.Unlock()
		return
	}
	limit := g.config.GetDuration(gatewayconfig.ConnectTimeout)
	type made struct {
		conn Connection
		err  error
	}
	done := make(chan made, 1)
	go func() {
		conn, err := link.Platform.Connect(link.ctx, link)
		done <- made{conn, err}
	}()
	var result made
	select {
	case result = <-done:
	case <-time.After(limit):
		result.err = fmt.Errorf("%s did not connect within %s.", link.Platform.Title, strs.Span(limit))
		// A connection that comes once the wait is over is closed again
		go func() {
			if late := <-done; late.conn != nil {
				late.conn.Close()
			}
		}()
	case <-link.ctx.Done():
		go func() {
			if late := <-done; late.conn != nil {
				late.conn.Close()
			}
		}()
		return
	}
	// A connection signed in as an account that another profile or another icebath on this computer already connects is closed again
	if result.err == nil {
		if refusal := g.claim(link, result.conn); refusal != nil {
			result.conn.Close()
			result.conn, result.err = nil, refusal
		}
	}
	link.mu.Lock()
	if link.ctx.Err() != nil {
		link.mu.Unlock()
		if result.conn != nil {
			result.conn.Close()
		}
		link.letGo()
		return
	}
	if result.err != nil {
		link.fail(result.err)
		link.mu.Unlock()
		return
	}
	link.conn, link.state, link.problem, link.since, link.tries, link.next = result.conn, Connected, "", time.Now(), 0, time.Time{}
	// A connection made got past the program it needed and the switch it lacked
	link.needs, link.remedy = "", nil
	link.mu.Unlock()
	g.counted(linkKey{link.Profile(), link.Platform.Name}, true)
	link.Log().Info().Msg("A chat app is connected")
	// Chat app event hooks learn that the connection came up, and with which account when the app reports it
	connected := map[string]any{"profile": link.Profile(), "account_id": "", "account_name": ""}
	if identified, ok := result.conn.(Identified); ok {
		connected["account_id"], connected["account_name"] = identified.Identity().ID, identified.Identity().Name
	}
	g.event(link.ctx, link, "connected", connected)
	// An app with a command menu lists the commands a user may run
	link.mu.Lock()
	link.menu, link.menuAt = "", time.Now()
	link.mu.Unlock()
	g.background(func() { g.publish(link.ctx, link) })
	// Stored group chat messages are dropped when the profile no longer shows such messages to its sessions
	g.background(func() { g.unsay(link.ctx, link) })
	g.resume(link)
	// The chats that other profiles answer through this connection resume too
	for _, lent := range g.lends(link) {
		g.resume(lent)
	}
	// Then the answers owed on the connection go out: those that stopped processes left, and those of this process that a send left
	// owed, once their wait is over (obligations.go)
	g.reclaim(link)
}

// Closes a connection that is no longer wanted, and stops following its chat sessions
func (g *Gateway) drop(link *Link) {
	if err := link.close(); err != nil {
		link.Log().Warn().Err(err).Msg("A chat app did not close cleanly")
	}
	g.unfollow(link)
}

// The live profile connection to the app
func (g *Gateway) linked(profile, platform string) (*Link, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if link, ok := g.links[linkKey{profile, platform}]; ok {
		return link, true
	}
	// A profile without its own account on the app writes through the connection that answers chats for it
	for key, link := range g.links {
		if key.platform != platform {
			continue
		}
		link.mu.Lock()
		lent := link.lent[profile]
		link.mu.Unlock()
		if lent != nil {
			return lent, true
		}
	}
	return nil, false
}

// Ends the profile connections before its folder moves or is deleted. The next profile claim rebuilds them
func (g *Gateway) Stop(profile string) error {
	g.mu.Lock()
	var gone []*Link
	for key, link := range g.links {
		if key.profile == profile {
			gone = append(gone, link)
			delete(g.links, key)
		}
	}
	// The host forgets the profile chat routes and reads them again from its sessions once the profile reconnects, under any name
	for key, r := range g.routes {
		if r.Profile == profile {
			delete(g.routes, key)
		}
	}
	// The same applies to stored group chat messages
	own := sessions.ChatNamespace(profile)
	for key := range g.places {
		if strings.HasPrefix(key, own) {
			delete(g.places, key)
		}
	}
	for key := range g.listened {
		if key.profile == profile {
			delete(g.listened, key)
		}
	}
	for key := range g.voiced {
		if key.profile == profile {
			delete(g.voiced, key)
		}
	}
	g.mu.Unlock()
	for _, link := range gone {
		g.drop(link)
	}
	return nil
}

// The connection state for each profile app, in app registration order
func (g *Gateway) Statuses(profile string) []Status {
	cfg := g.settings(profile)
	here := g.runner != nil && g.runner.Scheduling(cfg.Profile())
	var out []Status
	for _, platform := range g.Platforms(cfg) {
		status := Status{Profile: cfg.Profile(), Platform: platform, Wanted: Wanted(cfg, platform), Here: here}
		g.mu.Lock()
		t := g.tallies[linkKey{cfg.Profile(), platform.Name}]
		g.mu.Unlock()
		status.Connects, status.Losses = t.connects, t.losses
		if link, ok := g.linked(cfg.Profile(), platform.Name); ok {
			link.mu.Lock()
			status.State, status.Problem, status.Since, status.Next, status.Note = link.state, link.problem, link.since, link.next, link.note
			status.Needs, status.Remedy = link.needs, link.remedy
			status.Tries = link.tries
			conn := link.conn
			link.mu.Unlock()
			if identified, ok := conn.(Identified); ok && status.State == Connected {
				status.Identity = identified.Identity()
			}
		}
		out = append(out, status)
	}
	return out
}

// Aligns the connections with the current profile settings without waiting for the next check, for example after a user turned an app
// on or off
func (g *Gateway) Keep() {
	if g.runner != nil {
		g.background(g.keep)
	}
}

// Makes the profile's connection to the app again now, such as after a user fixed what was wrong with it
func (g *Gateway) Reconnect(profile, platform string) error {
	cfg := g.settings(profile)
	found, ok := g.Platform(cfg, platform)
	if !ok {
		return fmt.Errorf("There is no chat app named %s.", platform)
	}
	if !Wanted(cfg, found) {
		return fmt.Errorf("%s is not set up or is turned off. Set it up in /settings chat apps.", found.Title)
	}
	if !g.running() {
		return errors.New("The chat apps are down in this icebath, so nothing connects. Bring them up in /services.")
	}
	if !g.runner.Scheduling(cfg.Profile()) {
		return fmt.Errorf("Another icebath on this computer is running the chat apps for %s.", cfg.Profile())
	}
	key := linkKey{cfg.Profile(), found.Name}
	g.mu.Lock()
	link := g.links[key]
	delete(g.links, key)
	g.mu.Unlock()
	if link != nil {
		g.drop(link)
	}
	g.ensure(key, cfg, found)
	return nil
}
