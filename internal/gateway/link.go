package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/logx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Connection states for a profile app.
const (
	Connecting = "connecting"
	Connected  = "connected"
	// Failed indicates the last connection attempt failed and will retry after backoff.
	Failed = "failed"
)

// keepEvery is how often the gateway reconciles active and wanted connections.
const keepEvery = 5 * time.Second

// closeWait caps shutdown waiting; firstRetry and lastRetry bound connection retry backoff.
const (
	closeWait  = 10 * time.Second
	firstRetry = 5 * time.Second
	lastRetry  = 5 * time.Minute
)

// seenKept is the number of recent message IDs retained per link for deduplication.
const seenKept = 2048

// Link represents a profile's connection to a single chat platform.
type Link struct {
	// Profile config and platform-specific settings view.
	Config   *config.Config
	Settings config.View
	Platform Platform

	host *Gateway
	// Callbacks used by detached links (when host is nil) for messages, drops, and user notices.
	arrive func(Message)
	fell   func(error)
	told   func(string)
	// Connection lifetime context canceled on close or disconnect.
	ctx    context.Context
	cancel context.CancelFunc
	// Settings digest used to detect config changes requiring reconnection.
	made string

	mu   sync.Mutex
	conn Connection
	// failed wakes connect if an adapter reports loss before the connection is published.
	failed chan struct{}
	// admitted closes once the link is connected (Admitted).
	admitted chan struct{}
	state    string
	problem  string
	since    time.Time
	tries    int
	next     time.Time
	// Connection timestamp when stranded handoffs were last reclaimed (handoff.go).
	reclaimed time.Time
	// First observation time per handoff session waiting for contention to clear (handoff.go).
	awaited map[string]time.Time
	// Pending user prompt message (for example a phone verification code), or empty.
	note string
	// External program required before connecting, or empty (Needs).
	needs string
	// Config toggle offered to fix a connection issue, or nil (Offers).
	remedy *Remedy
	// Adapter HTTP servers closed when the link shuts down.
	servers []*http.Server
	// Deduplication buffer of recently seen incoming message IDs, oldest first.
	seen []string
	// Buffer of recently forwarded or answered message IDs, oldest first (edited.go).
	taken []string
	// Cached platform chat list and fetch timestamp for directory tools (directory.go).
	listed   []Chat
	listedAt time.Time
	// Per-chat message queues ensuring sequential processing within each chat.
	lanes map[string][]Message
	// Messages an earlier link of this connection left waiting, handled once this link is connected (recovery.go).
	held []Message
	// What the link knows about the failures since the connection last held (recovery.go).
	outage outage
	// Set when the platform rejects drafts, falling back to message edits (stream.go).
	undrafted bool
	// Account lock release callback, the ID of the account it locks, and the last conflicting identity (accounts.go).
	account func()
	owned   string
	refused Person
	// Serialized command menu digest and last check timestamp (events.go).
	menu   string
	menuAt time.Time
	// Parent link for borrowed connections and child links lent to other profiles (profiles.go).
	parent *Link
	lent   map[string]*Link
	// Profiles the transport routed messages to that this link cannot serve, logged once each (profiles.go stray).
	strays map[string]bool
	// woken signals the catch-up loop when a route schedules a retry (follow.go).
	woken chan struct{}
	// Retry wake channel and crash-recovery row map keyed by route key (obligations.go).
	retrying chan struct{}
	crashed  map[string]int64
	// Messages scheduled deliveries posted through this link, read from disk on first use (quoted.go).
	scheduled posts
	// Display replacements for the platform's setting values, kept until the configuration changes (said.go).
	swapped atomic.Pointer[swapsKept]
}

// wakes returns the channel the catch-up loop waits on, initializing it on first use.
func (l *Link) wakes() chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.woken == nil {
		l.woken = make(chan struct{}, 1)
	}
	return l.woken
}

// late schedules a backoff retry for r and wakes the catch-up loop unless max attempts were reached.
func (l *Link) late(r *route) {
	if !r.late() {
		return
	}
	select {
	case l.wakes() <- struct{}{}:
	default:
	}
}

// Profile returns the profile name for this link.
func (l *Link) Profile() string {
	return l.Config.Profile()
}

// Context returns the link lifetime context.
func (l *Link) Context() context.Context {
	return l.ctx
}

// Folder returns the profile directory for this platform's state files.
func (l *Link) Folder() string {
	return Folder(l.Config, l.Platform.Name)
}

// Folder returns the gateway platform data directory for cfg and platform name.
func Folder(cfg *config.Config, name string) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "gateway", name)
}

// Client returns an HTTP client configured with the link's proxy and CA environment.
func (l *Link) Client(timeout time.Duration) *http.Client {
	return httpx.Client(l.Env(), timeout)
}

// Env returns the proxy and CA environment lookup function for this link.
func (l *Link) Env() httpx.Env {
	return Env(l.Config)
}

// Env returns the profile environment if trusted for chat apps, otherwise strips proxy and custom CA env vars.
func Env(cfg *config.Config) httpx.Env {
	if cfg.GetBool(gatewayconfig.TrustEnv) {
		return cfg.Getenv
	}
	return httpx.Untrusted(cfg.Getenv)
}

// Log returns a logger tagged with app and profile that masks config secrets before writing.
func (l *Link) Log() *zerolog.Logger {
	logger := log.Output(logx.Rewritten(logx.Out(), l.said)).With().Str("app", l.Platform.Name).Str("profile", l.Profile()).Logger()
	return &logger
}

// Receive enqueues an incoming message or event for sequential per-chat processing and returns immediately.
func (l *Link) Receive(message Message) {
	if message.Time.IsZero() {
		message.Time = time.Now()
	}
	l.mu.Lock()
	// Deduplicate repeated deliveries by chat ID and message ID.
	if message.ID != "" && message.Press == nil && message.Reaction == nil && !message.Edited && !message.Withdrawn {
		// The routed profile keeps one channel message a relay delivers to two profiles it serves apart.
		id := message.Profile + "\x00" + message.Chat.ID + "\x00" + message.ID
		if slices.Contains(l.seen, id) {
			l.mu.Unlock()
			// A repeated delivery already reached its session through the first copy.
			message.take(nil)
			return
		}
		if l.seen = append(l.seen, id); len(l.seen) > seenKept {
			l.seen = l.seen[len(l.seen)-seenKept:]
		}
	}
	// The messages an earlier link of this connection left waiting arrived first, so until they are back in their lanes a message that
	// arrives here waits behind them and is handled with them, in the order they all arrived (recovery.go adopt).
	if l.host != nil && len(l.held) > 0 {
		l.held = append(l.held, message)
		l.mu.Unlock()
		return
	}
	l.mu.Unlock()
	if l.host == nil {
		// A detached link hands the message over whole, which is as far as it can go, so a transport waiting on Taken learns it was taken.
		taken := message.Taken
		message.Taken = nil
		l.arrive(message)
		if taken != nil {
			taken(nil)
		}
		return
	}
	l.queue(message)
}

// queue appends message to its chat's lane and starts working through the lane unless it is already being worked through.
func (l *Link) queue(message Message) {
	l.mu.Lock()
	lane, idle := l.laned(message)
	l.mu.Unlock()
	if idle {
		l.work(lane)
	}
}

// laned appends message to its chat's lane, and reports the lane and whether nothing is working through it yet, in which case the
// caller starts that with work once it has released l.mu. Caller must hold l.mu.
func (l *Link) laned(message Message) (lane string, idle bool) {
	lane = message.Chat.ID + "\x00" + message.Chat.Thread
	waiting, running := l.lanes[lane]
	l.lanes[lane] = append(waiting, message)
	return lane, !running
}

// work takes the messages of lane through handle one after another until the lane is empty or the link closes.
func (l *Link) work(lane string) {
	l.host.background(func() {
		for {
			l.mu.Lock()
			queue := l.lanes[lane]
			if len(queue) == 0 || l.ctx.Err() != nil {
				delete(l.lanes, lane)
				l.mu.Unlock()
				// Messages still queued when the link closes never reach their sessions, so a redelivering transport keeps them.
				for i := range queue {
					queue[i].take(errUnreached)
				}
				return
			}
			next := queue[0]
			l.lanes[lane] = queue[1:]
			l.mu.Unlock()
			l.handle(lane, next)
		}
	})
}

// handle takes one message of a lane through receive. A panic gives up that message alone, tells a transport that waits on it that
// it was not taken, and leaves the lane to go on with the next one (crash.go).
func (l *Link) handle(lane string, next Message) {
	defer func() {
		if p := recover(); p != nil {
			l.host.crashed(l, nil, "handling a chat message", p)
			next.take(errCrashed)
		}
	}()
	// A burst the lane held may give way to a stop or reset from someone allowed to send one (burst.go).
	l.host.receive(l, l.burst(lane, next))
}

// Opened notifies the gateway that a user opened a chat so its session can be prepared before their first message.
func (l *Link) Opened(chat Chat, person Person) {
	if l.host == nil {
		return
	}
	l.Receive(Message{Chat: chat, From: person, opening: true})
}

// errUnreached is reported through Message.Taken for a message the link closed on before it reached its session.
var errUnreached = errors.New("The chat app link closed before the message reached its session.")

// busy reports whether a reply is currently running in message's target route.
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

// Tell displays a pending user action notice on the link status and sends it to the profile user.
func (l *Link) Tell(text string) {
	text = l.said(text)
	if l.host == nil {
		l.told(text)
		return
	}
	l.mu.Lock()
	changed := l.note != text
	l.note = text
	served := l.served()
	l.mu.Unlock()
	// The chat app lists show the note, so a client watching one hears of it.
	if changed {
		l.host.platformsMoved(served...)
	}
	if text != "" {
		l.host.sessions.TellIn(l.Profile(), text)
	}
}

// Needs marks the link as waiting for an external program to be installed, cleared on next connect.
func (l *Link) Needs(program string) {
	l.mu.Lock()
	changed := l.needs != program
	l.needs = program
	served := l.served()
	l.mu.Unlock()
	if changed && l.host != nil {
		l.host.platformsMoved(served...)
	}
}

// Remedy describes a configuration toggle offered to resolve a connection failure.
type Remedy struct {
	// Key is the setting key to toggle.
	Key string
	// State is the status label shown while the remedy is available.
	State string
	// Ask is the confirmation prompt shown before enabling the setting.
	Ask string
}

// Offers attaches a Remedy to the link status until the next successful connection.
func (l *Link) Offers(remedy Remedy) {
	l.mu.Lock()
	changed := l.remedy == nil || *l.remedy != remedy
	l.remedy = &remedy
	served := l.served()
	l.mu.Unlock()
	if changed && l.host != nil {
		l.host.platformsMoved(served...)
	}
}

// Admitted returns a channel that closes once the link is connected: the gateway took the account for this profile and attached the
// connection Connect returned, so what the link receives can be answered through it. A connection that kept inbound messages from an
// earlier one hands them to Receive only after that. A detached link has no gateway to admit it and is connected from the start, and
// a link that never connects never closes the channel.
func (l *Link) Admitted() <-chan struct{} {
	if l.parent != nil {
		return l.parent.Admitted()
	}
	return l.admitted
}

// admit closes the channel Admitted returns, once. Caller must hold l.mu.
func (l *Link) admit() {
	if l.admitted == nil {
		return
	}
	select {
	case <-l.admitted:
	default:
		close(l.admitted)
	}
}

// Online reports whether the link is connected: admitted, and not lost since. A connection that closes with the link no longer
// online keeps the inbound messages it still buffers for the connection after it, which hands them over once that one is admitted.
func (l *Link) Online() bool {
	if l.parent != nil {
		return l.parent.Online()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state == Connected
}

// Lost closes a dropped connection and schedules a retry after backoff (or after Later.Until).
func (l *Link) Lost(err error) {
	if l.host == nil {
		l.fell(err)
		return
	}
	l.mu.Lock()
	was := l.state == Connected
	if (!was && l.state != Connecting) || (l.ctx != nil && l.ctx.Err() != nil) {
		l.mu.Unlock()
		return
	}
	conn := l.conn
	l.conn = nil
	l.fail(err)
	if !was && l.failed != nil {
		close(l.failed)
	}
	problem, next := l.problem, l.next
	l.mu.Unlock()
	if was {
		l.host.counted(linkKey{l.Profile(), l.Platform.Name}, false)
		// Notify platform event hooks about the disconnect and retry schedule.
		l.host.event(l.ctx, l, "disconnected", map[string]any{"profile": l.Profile(), "error": problem, "retry_at": next.UTC().Format(time.RFC3339)})
	}
	if conn != nil {
		conn.Close()
	}
	// The link keeps its account while it waits to reconnect, so no other profile takes the same bot meanwhile. One that stopped
	// reconnecting lets it go.
	if l.parked() {
		l.letGo()
	}
}

// fail transitions the link to Failed and computes the next retry timestamp. Caller must hold l.mu.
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
	now := time.Now()
	if _, stopped := errors.AsType[*Stopped](err); stopped {
		l.outage.parked = true
	}
	// An account another program holds is retried at longer waits and then given up, so the two never trade the connection for good.
	if _, contended := errors.AsType[*Contended](err); contended {
		longer, parked := l.contend(now)
		if wait = max(wait, longer); parked {
			err, l.outage.parked = givenUp(l.Platform.Title, err), true
		}
	}
	if l.outage.since.IsZero() {
		l.outage.since = now
	}
	// Redact secrets and unexpanded config values before storing or logging the error.
	why := l.said(err.Error())
	l.state, l.problem, l.since, l.next = Failed, strs.Full(why), now, now.Add(wait)
	if l.outage.parked {
		// Nothing reconnects a given up account until someone asks, so no retry time is shown.
		l.next = time.Time{}
		l.Log().Error().Str("error", why).Msg("Chat app disconnected and stopped reconnecting")
	} else {
		l.Log().Warn().Str("error", why).Str("again", strs.Span(wait)).Msg("Chat app disconnected")
	}
	// A chat app failing for longer than the reconnect alert time is flagged, and the profile is told once.
	l.alert(now)
	if l.host != nil {
		l.host.platformsMoved(l.served()...)
	}
}

// served returns the profiles whose chat app lists show this connection: its own and every profile using it through a profile route.
// Caller must hold l.mu.
func (l *Link) served() []string {
	out := []string{l.Profile()}
	for profile := range l.lent {
		out = append(out, profile)
	}
	return out
}

// Later wraps a connection error with an earliest retry timestamp (for example a temporary suspension).
type Later struct {
	Err   error
	Until time.Time
}

func (l *Later) Error() string { return l.Err.Error() }

func (l *Later) Unwrap() error { return l.Err }

// Written returns the raw unexpanded config string under key so error notices never leak resolved env vars.
func (l *Link) Written(key string) string {
	return strings.TrimSpace(cast.ToString(l.Config.Written(key)))
}

// Serve binds an HTTP server at address for the link lifetime, returning the bound address.
func (l *Link) Serve(address, written string, handler http.Handler) (string, error) {
	if address = strings.TrimSpace(address); address == "" {
		return "", nil
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return "", fmt.Errorf("%s cannot listen on %s. Stop the conflicting process or change the address with /settings %s: %w",
			l.Platform.Title, strings.TrimSpace(written), gatewayconfig.Platform(l.Platform.Name), httpx.Unaddressed(err))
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

// Detached creates a standalone Link without a Gateway for tests or direct adapter usage.
func Detached(ctx context.Context, cfg *config.Config, platform Platform, arrive func(Message), fell func(error), told func(string)) *Link {
	link := &Link{Config: cfg, Settings: cfg.View(gatewayconfig.Platform(platform.Name)), Platform: platform, arrive: arrive, fell: fell,
		told: told, state: Connected, since: time.Now(), admitted: make(chan struct{})}
	link.admit()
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

// connection returns the active Connection (or parent connection if lent), or ErrOffline if disconnected.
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

// standing returns the timestamp when the link (or its parent link) entered its current state.
func (l *Link) standing() time.Time {
	if l.parent != nil {
		return l.parent.standing()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.since
}

// close shuts down HTTP servers, closes the platform connection within DisconnectTimeout, and releases the account lock.
func (l *Link) close() error {
	defer l.letGo()
	l.cancel()
	// Messages an earlier link left for this one, which no later link took over, never reach their sessions.
	l.unreached()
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
	go func() {
		defer func() {
			if p := recover(); p != nil {
				l.host.crashed(l, nil, "disconnecting a chat app", p)
				done <- errCrashed
			}
		}()
		done <- conn.Close()
	}()
	if wait <= 0 {
		return nil
	}
	select {
	case err := <-done:
		return err
	case <-time.After(wait):
		return fmt.Errorf("%s did not disconnect within %s.", l.Platform.Title, strs.Span(wait))
	}
}

// Status reports the connection state and diagnostics for a profile's platform.
type Status struct {
	Profile  string
	Platform Platform
	// Wanted is true when the platform is enabled and ready in config.
	Wanted bool
	// Here is true when this process schedules the profile's chat apps.
	Here bool
	// State is Connecting, Connected, Failed, or empty if not managed here.
	State string
	// Problem describes the most recent connection failure.
	Problem string
	// Note stores a pending user instruction from Link.Tell.
	Note string
	// Needs is the missing external program required to connect, or empty.
	Needs string
	// Remedy is an optional config toggle offered to resolve the failure.
	Remedy *Remedy
	// Since is when the current state began; Next is the next retry time when Failed.
	Since, Next time.Time
	// Identity is the connected account reported by Identified connections.
	Identity Person
	// Consecutive failures and process-lifetime connect/loss totals.
	Tries, Connects, Losses int
	// Failing is when the current run of failed attempts began, not counting time the computer slept, or zero while connected.
	Failing time.Time
	// Attention is true once the failures lasted longer than the reconnect alert time, or the link stopped reconnecting because
	// another program keeps its account. Reconnecting continues in the first case.
	Attention bool
	// Webhook is the address the chat app's console must call for its webhooks, or "" for an app that receives none or is not connected.
	Webhook string
}

// tally tracks process-lifetime connect and disconnect counts for a profile/platform pair.
type tally struct {
	connects, losses int
}

// counted increments the connect or disconnect counter for key.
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

// fingerprint hashes connection-affecting platform settings while excluding dynamic display and delivery keys.
func fingerprint(cfg *config.Config, platform Platform) string {
	name := platform.Name
	hosted := []string{gatewayconfig.Home(name), gatewayconfig.TaskCards(name), gatewayconfig.NoticeDelivery(name),
		gatewayconfig.RestartNotice(name), gatewayconfig.HomeTipped(name)}
	for _, leaf := range []string{gatewayconfig.LeafProgress, gatewayconfig.LeafGrouping, gatewayconfig.LeafCleanup,
		gatewayconfig.LeafStreaming, gatewayconfig.LeafInterim, gatewayconfig.LeafLongRunning,
		gatewayconfig.LeafBusyDetail, gatewayconfig.LeafSteerAck, gatewayconfig.LeafReasoning, gatewayconfig.LeafReasoningStyle,
		gatewayconfig.LeafThinking, gatewayconfig.LeafFriendly, gatewayconfig.LeafLiveStatus, gatewayconfig.LeafQuietWarnings,
		gatewayconfig.LeafFooter, gatewayconfig.LeafFooterFields, gatewayconfig.LeafSummary, gatewayconfig.LeafTyping, gatewayconfig.LeafStill} {
		hosted = append(hosted, gatewayconfig.Display(name, leaf))
	}
	hash := sha256.New()
	// Tracks TrustEnv and profile-wide AllowAll because changing either alters whether and how connections start.
	fmt.Fprintf(hash, "%s=%v\x00%s=%v\x00", gatewayconfig.TrustEnv, cfg.Get(gatewayconfig.TrustEnv),
		accessconfig.AllowAll, cfg.Get(accessconfig.AllowAll))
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

// Service returns the runner.Service descriptor for chat app connections, stopped last after active runs drain.
func (g *Gateway) Service() runner.Service {
	return runner.Service{Name: "chatapps", Title: "Chat apps", About: "Maintains chat app connections for scheduled profiles",
		Limit: g.config.GetDuration(gatewayconfig.DisconnectTimeout) + closeWait + farewellWait, Last: true, Claims: true}
}

// Start runs the connection reconciliation and media-cache cleanup loops until ctx is canceled.
func (g *Gateway) Start(ctx context.Context, _ *runner.Runner) error {
	g.mu.Lock()
	g.up = true
	g.mu.Unlock()
	g.lifecycle.mu.Lock()
	g.lifecycle.served = true
	g.lifecycle.mu.Unlock()
	defer func() {
		// At shutdown, end the chat sessions running here while their links can still deliver what session-end hooks say.
		if errors.Is(context.Cause(ctx), runner.ErrShutdown) {
			g.farewell(ctx)
			// A planned restart owes each home chat the back online notice once icebath runs again (startup.go).
			g.restartsPlanned()
		}
		g.down()
	}()
	g.keep()
	g.started(ctx)
	// Start the service's own timers, and settle what home chats are still owed from a planned restart (housekeep.go, startup.go).
	g.watchers(ctx)
	// Tell the chats that asked for the restart this process came up from that icebath restarted (restart.go), which stands in for
	// the back online notice there.
	g.askedRestart()
	g.restartBoot(ctx)
	g.background(func() { g.backOnline(ctx) })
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

// farewellWait bounds ending the chat sessions at shutdown and posting what their session-end hooks return.
const farewellWait = 15 * time.Second

// farewell ends the sessions this process follows for chat routes when icebath shuts down, before the links disconnect, and posts
// the messages their session-end hooks return to each session's chat as notices. Messages for a chat that cannot be reached are
// logged and dropped.
func (g *Gateway) farewell(ctx context.Context) {
	if g.runner == nil {
		return
	}
	driver, ok := g.runner.Driver()
	if !ok {
		return
	}
	ending, ok := driver.(runner.Finalizer)
	if !ok {
		return
	}
	g.mu.Lock()
	following := maps.Clone(g.follows)
	g.mu.Unlock()
	if len(following) == 0 {
		return
	}
	ids := slices.Sorted(maps.Keys(following))
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), farewellWait)
	defer cancel()
	for session, said := range ending.Finalize(bounded, ids, "shutdown") {
		f := following[session]
		if f == nil {
			continue
		}
		for _, text := range said {
			if strings.TrimSpace(text) == "" {
				continue
			}
			if bounded.Err() != nil {
				f.link.Log().Warn().Str("session", session).Msg("A session-end message was dropped because shutdown ran out of time")
				continue
			}
			g.tell(bounded, f.link, f.route, text)
		}
	}
}

// shuttingDown is posted to chats whose running task a process stop interrupts, and restarting when the stop is a planned restart.
const (
	shuttingDown = "⚠️ icebath is shutting down, so your current task will be interrupted. When it is back online, send any message " +
		"and it will try to pick up where it left off."
	restarting = "⚠️ icebath is restarting, so your current task will be interrupted. Send any message once it is back and it will " +
		"try to pick up where it left off."
)

// Halting tells each chat with a turn running here, or linked to the session of a run in live, that icebath is stopping and its task
// will be interrupted, or that it is restarting when the runner marked the stop as a planned restart. The runner calls it once at a
// process stop, before it stops any run and while the links are still connected. Each chat and thread hears it once, from the bot of
// the session's own profile, replying to the message the task answers and marked as interim so it is not taken for the reply. Chat
// apps that suppress warning notices or have restart notices off stay quiet, except towards the chat that asked for the restart
// (restart.go hushed). The home chats are told after that, and what the next start owes them is settled (homes.go). A process that
// hosts no chat apps, such as a command or a window on another process's server, has no chat to tell, and its stop is no stop of the
// host the notice loop chain counts, so it reads no settings, lists no profiles and leaves the chain alone (homes.go hosting).
func (g *Gateway) Halting(ctx context.Context, live []runner.Record) {
	g.lifecycle.mu.Lock()
	g.lifecycle.winding = true
	g.lifecycle.mu.Unlock()
	if !g.hosting() {
		return
	}
	notice := shuttingDown
	if g.runner != nil && g.runner.Restarts() {
		notice = restarting
	}
	running := map[string]bool{}
	for _, record := range live {
		if record.Session != "" {
			running[record.Profile+"\x00"+record.Session] = true
		}
	}
	g.mu.Lock()
	routes := slices.Collect(maps.Values(g.routes))
	g.mu.Unlock()
	type spot struct {
		link         *Link
		chat, thread string
	}
	told := map[spot]bool{}
	// The chats the notice really reached, which the home chat broadcast does not tell a second time.
	var reaching sync.Mutex
	delivered := map[string]bool{}
	var posting sync.WaitGroup
	for _, r := range routes {
		r.mu.Lock()
		profile, platform, session, chat, asked, user, busy := r.Profile, r.Platform, r.Session, r.Chat, r.Asked, r.User, r.busy
		r.mu.Unlock()
		if !busy && !running[profile+"\x00"+session] {
			continue
		}
		link, ok := g.linked(profile, platform)
		if !ok || g.hushed(link, chat) {
			continue
		}
		if _, err := link.connection(); err != nil {
			continue
		}
		at := spot{link: link, chat: chat.ID, thread: chat.Thread}
		if told[at] {
			continue
		}
		told[at] = true
		posting.Go(func() {
			defer g.sparedOn(link, r, "telling a chat that icebath is stopping")
			if _, _, err := g.posts(g.inLanguage(ctx, link, r, user), link, chat, notice, sending{reply: asked, role: Interim}); err != nil {
				link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Could not tell the chat that icebath is stopping")
				return
			}
			reaching.Lock()
			delivered[homeKey(profile, platform, chat)] = true
			reaching.Unlock()
		})
	}
	posting.Wait()
	g.homesHalting(ctx, notice, delivered)
}

// down closes all active links and waits up to closeWait for background chat work on service stop.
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
		closing.Go(func() {
			defer g.spared(link, "disconnecting a chat app")
			g.drop(link)
		})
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
		log.Warn().Msg("Chat app tasks did not finish before shutdown timeout")
	}
}

// running reports whether the gateway service is active.
func (g *Gateway) running() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.up
}

// winding reports whether the process began to stop, while the chat apps are still connected to deliver what the stop owes.
func (g *Gateway) winding() bool {
	g.lifecycle.mu.Lock()
	defer g.lifecycle.mu.Unlock()
	return g.lifecycle.winding
}

// Unready returns a summary of wanted platforms not yet Connected, or empty once all are connected.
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
			waiting = append(waiting, link.Platform.Title+" ("+link.Config.Profile()+") failed to connect: "+
				strs.Full(strs.Line(strs.Filled(problem, "the last attempt failed"))))
		default:
			waiting = append(waiting, link.Platform.Title+" ("+link.Config.Profile()+") is connecting.")
		}
	}
	slices.Sort(waiting)
	return strings.Join(waiting, " ")
}

// keep reconciles active connections with scheduled profile configs, greetings, command menus, and pending handoffs.
func (g *Gateway) keep() {
	if g.ctx.Err() != nil || !g.running() {
		return
	}
	wanted := map[linkKey]bool{}
	for _, profile := range g.runner.Scheduled() {
		cfg := g.settings(profile)
		// A chat app that carries every chat of the profile keeps the others off (gateway.go carrier).
		carrier, carried := g.carrier(cfg)
		var off []Platform
		for _, platform := range g.Platforms(cfg) {
			if !Wanted(cfg, platform) {
				continue
			}
			if carried && platform.Name != carrier.Name {
				off = append(off, platform)
				continue
			}
			key := linkKey{profile, platform.Name}
			wanted[key] = true
			g.ensure(key, cfg, platform)
		}
		g.turnedOff(cfg, carrier, off)
		// Send pending access greetings approved by another process.
		g.access.Greet(g.ctx, cfg)
	}
	// Acquire account locks for connections that learned their identity after connecting.
	g.signed()
	// Refresh platform command menus when commands change.
	g.republish()
	// Claim and adopt sessions handed off from local terminals.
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
	// Reconnect chat apps announced under an outdated shared webhook listener address (ingress.go).
	g.rebase()
}

// turnedOff logs once per change which enabled chat apps of cfg's profile stay off because carrier carries every chat there, at warn
// when the user enabled one of them explicitly.
func (g *Gateway) turnedOff(cfg *config.Config, carrier Platform, off []Platform) {
	var titles []string
	chosen := false
	for _, platform := range off {
		titles = append(titles, platform.Title)
		chosen = chosen || Chosen(cfg, platform)
	}
	stamp := strings.Join(titles, "\x00")
	g.mu.Lock()
	if g.carried == nil {
		g.carried = map[string]string{}
	}
	same := g.carried[cfg.Profile()] == stamp
	g.carried[cfg.Profile()] = stamp
	g.mu.Unlock()
	if same || len(off) == 0 {
		return
	}
	event := log.Info()
	if chosen {
		event = log.Warn()
	}
	event.Str("profile", cfg.Profile()).Str("app", carrier.Name).Strs("off", titles).
		Msg(carrier.Title + " carries every chat of this profile, so " + strs.And(titles) + " stay off. Turn on Direct apps alongside with " +
			"/settings " + gatewayconfig.Platform(carrier.Name) + " to keep them.")
}

// ensure creates, rebuilds (on config change), or retries (after backoff) the connection for key.
func (g *Gateway) ensure(key linkKey, cfg *config.Config, platform Platform) {
	// A connection pass and a reconnect someone asked for may get here together, and two of them replacing one link would leave a
	// connection nothing tracks.
	g.ensuring.Lock()
	defer g.ensuring.Unlock()
	made := fingerprint(cfg, platform)
	g.mu.Lock()
	link := g.links[key]
	g.mu.Unlock()
	if link != nil {
		link.mu.Lock()
		now := time.Now()
		same, state, due, parked := link.made == made, link.state, !link.next.After(now), link.outage.parked
		link.mu.Unlock()
		// Updated settings may authenticate a different account, so they start over; the same settings retry once the wait is over,
		// unless the link gave the account up to another program or its reconnection is paused.
		if same && (state != Failed || !due || parked || g.pausedSince(key, link)) {
			return
		}
		next := g.link(cfg, platform, made)
		if same {
			// The retry inherits what the failed link knew and the messages still waiting in it (recovery.go).
			link.mu.Lock()
			link.slept(now)
			link.mu.Unlock()
			link.handOver(next)
		}
		g.mu.Lock()
		delete(g.links, key)
		g.mu.Unlock()
		g.drop(link)
		link = next
	} else {
		link = g.link(cfg, platform, made)
	}
	g.mu.Lock()
	// Do not start a new connection if the service stopped concurrently.
	if !g.up {
		g.mu.Unlock()
		link.cancel()
		link.unreached()
		link.letGo()
		return
	}
	g.links[key] = link
	g.mu.Unlock()
	// A connection configured or rebuilt here starts out connecting, which the chat app list shows.
	g.platformsMoved(key.profile)
	g.background(func() { g.connect(link) })
}

// link constructs an unstarted Link for cfg and platform.
func (g *Gateway) link(cfg *config.Config, platform Platform, made string) *Link {
	link := &Link{Config: cfg, Settings: cfg.View(gatewayconfig.Platform(platform.Name)), Platform: platform, host: g, made: made,
		state: Connecting, since: time.Now(), lanes: map[string][]Message{}, failed: make(chan struct{}), admitted: make(chan struct{})}
	link.ctx, link.cancel = context.WithCancel(g.ctx)
	return link
}

// dialed is what one attempt to connect a chat app came to.
type dialed struct {
	conn Connection
	err  error
}

// closeLate closes the connection of an attempt that finished after connect stopped waiting for it.
func (g *Gateway) closeLate(link *Link, done <-chan dialed) {
	defer g.spared(link, "closing a chat app connection that came too late")
	if late := <-done; late.conn != nil {
		late.conn.Close()
	}
}

// connect opens the platform connection, acquires its account lock, and starts catch-up and obligation recovery (accounts.go).
func (g *Gateway) connect(link *Link) {
	if g.access != nil {
		if refusal := g.access.RefusesStart(link.Config, link.Platform.Name, link.Platform.Title, link.Platform.Access); refusal != nil {
			link.mu.Lock()
			if link.ctx.Err() == nil {
				link.outage.parked = true
				link.fail(refusal)
			}
			link.mu.Unlock()
			return
		}
	}
	if refusal := g.waiting(link); refusal != nil {
		link.mu.Lock()
		if link.ctx.Err() == nil {
			link.fail(refusal)
		}
		link.mu.Unlock()
		return
	}
	limit := g.config.GetDuration(gatewayconfig.ConnectTimeout)
	done := make(chan dialed, 1)
	go func() {
		// A chat app whose connecting code panics fails this attempt like any other error, and is tried again after the wait.
		defer func() {
			if p := recover(); p != nil {
				g.crashed(link, nil, "connecting a chat app", p)
				done <- dialed{nil, fmt.Errorf("%s hit an internal error while connecting. Type /logs --level error to see what failed.",
					link.Platform.Title)}
			}
		}()
		conn, err := link.Platform.Connect(link.ctx, link)
		done <- dialed{conn, err}
	}()
	var result dialed
	select {
	case result = <-done:
	case <-time.After(limit):
		result.err = fmt.Errorf("%s timed out connecting after %s.", link.Platform.Title, strs.Span(limit))
		// Close late connections that finish after timeout.
		go g.closeLate(link, done)
		if link.parked() {
			link.cancel()
		}
	case <-link.ctx.Done():
		go g.closeLate(link, done)
		return
	case <-link.failed:
		go g.closeLate(link, done)
		if link.parked() {
			link.cancel()
		}
		return
	}
	// The dialing goroutine may start adapter workers before returning, so keep the connection private until admission to prevent an early
	// Lost call from closing it or overwriting its error.
	if pending, ok := result.conn.(Pending); result.err == nil && ok {
		if ready := pending.Ready(); ready != nil {
			select {
			case <-ready:
			default:
				link.mu.Lock()
				served := link.served()
				link.mu.Unlock()
				g.platformsMoved(served...)
				select {
				case <-ready:
				case <-link.failed:
				case <-link.ctx.Done():
				}
			}
		}
	}
	link.mu.Lock()
	if result.err == nil && link.state == Connecting && link.ctx.Err() == nil {
		link.mu.Unlock()
		result.err = g.claim(link, result.conn)
		link.mu.Lock()
	}
	if link.ctx.Err() != nil || link.state != Connecting || result.err != nil {
		if link.ctx.Err() == nil && link.state == Connecting {
			link.fail(result.err)
		}
		parked := link.outage.parked
		release := link.ctx.Err() != nil || parked
		link.mu.Unlock()
		if parked {
			link.cancel()
		}
		if result.conn != nil {
			result.conn.Close()
		}
		if release {
			link.letGo()
		}
		return
	}
	link.conn, link.state, link.problem, link.since, link.tries, link.next = result.conn, Connected, "", time.Now(), 0, time.Time{}
	// Clear prerequisite prompts once connected.
	link.needs, link.remedy = "", nil
	// The outage is over; a profile told that the chat app needed attention hears that it is back (recovery.go).
	link.recovered(time.Now())
	served := link.served()
	// The connection is attached, so one that waited to hand over the messages an earlier one kept does so now (Admitted).
	link.admit()
	link.mu.Unlock()
	g.platformsMoved(served...)
	g.counted(linkKey{link.Profile(), link.Platform.Name}, true)
	link.Log().Info().Msg("Chat app connected")
	// Notify platform event hooks with optional account identity.
	connected := map[string]any{"profile": link.Profile(), "account_id": "", "account_name": ""}
	if identified, ok := result.conn.(Identified); ok {
		connected["account_id"], connected["account_name"] = identified.Identity().ID, identified.Identity().Name
	}
	g.event(link.ctx, link, "connected", connected)
	// Publish command menu and purge stale group context if disabled.
	link.mu.Lock()
	link.menu, link.menuAt = "", time.Now()
	link.mu.Unlock()
	g.background(func() { g.publish(link.ctx, link) })
	g.background(func() { g.unsay(link.ctx, link) })
	g.resume(link)
	// Resume borrowed profile routes sharing this connection.
	for _, lent := range g.lends(link) {
		g.resume(lent)
	}
	// Recover pending delivery obligations for this link and its lent routes (obligations.go).
	g.reclaim(link)
	// Send the scheduled deliveries the runner held while this chat app was not connected (send.go sendable).
	if g.runner != nil {
		g.runner.Wake()
	}
	// Handle the messages an earlier link of this connection left waiting when it dropped (recovery.go).
	link.adopt()
	// Tell home chats what they are owed now that this chat app can reach them: that icebath is back after a planned restart, and
	// that the session store of a profile served through it does not work (startup.go). A chat that asked for the restart is told
	// that icebath restarted (restart.go).
	g.restartReplay()
	g.background(func() { g.backOnline(g.ctx) })
	for _, served := range append([]*Link{link}, g.lends(link)...) {
		g.background(func() { g.storeWarned(served) })
	}
}

// drop closes a link and stops following its chat sessions.
func (g *Gateway) drop(link *Link) {
	if err := link.close(); err != nil {
		link.Log().Warn().Err(err).Msg("Chat app did not close cleanly")
	}
	g.unfollow(link)
	link.mu.Lock()
	served := link.served()
	link.mu.Unlock()
	g.platformsMoved(served...)
}

// linked returns the active Link for profile and platform, including lent parent links.
func (g *Gateway) linked(profile, platform string) (*Link, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if link, ok := g.links[linkKey{profile, platform}]; ok {
		return link, true
	}
	// Check connections borrowed from another profile.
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

// holding returns why the chat apps of profile still hold inbound messages no session has taken yet, or empty: messages waiting in
// or being handled by a link's chat lanes, or a connection still buffering input before dispatching it (Holder).
func (g *Gateway) holding(profile string) string {
	g.mu.Lock()
	var links []*Link
	for key, link := range g.links {
		if key.profile == profile {
			links = append(links, link)
		}
		link.mu.Lock()
		if lent := link.lent[profile]; lent != nil {
			links = append(links, lent)
		}
		link.mu.Unlock()
	}
	g.mu.Unlock()
	var titles []string
	for _, link := range links {
		link.mu.Lock()
		queued, conn := len(link.lanes) > 0, link.conn
		link.mu.Unlock()
		holder, buffers := conn.(Holder)
		if (queued || buffers && holder.Holding()) && !slices.Contains(titles, link.Platform.Title) {
			titles = append(titles, link.Platform.Title)
		}
	}
	if len(titles) == 0 {
		return ""
	}
	slices.Sort(titles)
	return strs.And(titles) + " still has messages on their way to sessions of the profile " + profile +
		". Wait a moment for them to arrive, then try again."
}

// Stop closes all links and clears cached state for profile prior to moving or deleting its directory.
func (g *Gateway) Stop(profile string) error {
	g.mu.Lock()
	var gone []*Link
	for key, link := range g.links {
		if key.profile == profile {
			gone = append(gone, link)
			delete(g.links, key)
		}
	}
	// Evict in-memory routes and cached context so they reload cleanly on reconnect.
	for key, r := range g.routes {
		if r.Profile == profile {
			delete(g.routes, key)
		}
	}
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

// Statuses returns connection status snapshots for all registered platforms in profile.
func (g *Gateway) Statuses(profile string) []Status {
	cfg := g.settings(profile)
	here := g.runner != nil && g.runner.Scheduling(cfg.Profile())
	var out []Status
	for _, platform := range g.Platforms(cfg) {
		status := Status{Profile: cfg.Profile(), Platform: platform, Wanted: g.wanted(cfg, platform), Here: here}
		g.mu.Lock()
		t := g.tallies[linkKey{cfg.Profile(), platform.Name}]
		g.mu.Unlock()
		status.Connects, status.Losses = t.connects, t.losses
		if link, ok := g.linked(cfg.Profile(), platform.Name); ok {
			link.mu.Lock()
			status.State, status.Problem, status.Since, status.Next, status.Note = link.state, link.problem, link.since, link.next, link.note
			status.Needs, status.Remedy = link.needs, link.remedy
			status.Tries = link.tries
			status.Failing, status.Attention = link.outage.since, link.attention(time.Now())
			conn := link.conn
			link.mu.Unlock()
			if status.State == Connected {
				status.Webhook = g.webhook(link)
				if identified, ok := conn.(Identified); ok {
					status.Identity = identified.Identity()
				}
			}
		}
		g.sessionsOnlyStatus(&status)
		out = append(out, status)
	}
	return out
}

// Keep triggers an immediate asynchronous connection reconciliation pass.
func (g *Gateway) Keep() {
	if g.runner != nil {
		g.background(g.keep)
	}
}

// Reconnect drops and immediately re-establishes profile's connection to platform.
func (g *Gateway) Reconnect(profile, platform string) error {
	cfg := g.settings(profile)
	found, ok := g.Platform(cfg, platform)
	if !ok {
		return fmt.Errorf("No chat app named %s exists.", platform)
	}
	if why := Unready(cfg, found); why != "" {
		return errors.New(why)
	}
	if carrier, carried := g.carrier(cfg); carried && carrier.Name != found.Name {
		return errors.New(carriedOff(cfg, carrier, found, "connect it"))
	}
	if g.access != nil {
		if refusal := g.access.RefusesStart(cfg, found.Name, found.Title, found.Access); refusal != nil {
			return refusal
		}
	}
	if !g.running() {
		return errors.New("Chat apps are stopped in this icebath instance. Start them in /services.")
	}
	if g.ServesSessionsOnly() {
		return errSessionsOnly
	}
	if !g.runner.Scheduling(cfg.Profile()) {
		return fmt.Errorf("Another icebath process on this machine is managing chat apps for %s.", cfg.Profile())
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
