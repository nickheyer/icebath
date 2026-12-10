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

	mu      sync.Mutex
	conn    Connection
	state   string
	problem string
	since   time.Time
	tries   int
	next    time.Time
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
	// Set when the platform rejects drafts, falling back to message edits (stream.go).
	undrafted bool
	// Account lock release callback and last conflicting identity (accounts.go).
	account func()
	refused Person
	// Serialized command menu digest and last check timestamp (events.go).
	menu   string
	menuAt time.Time
	// Parent link for borrowed connections and child links lent to other profiles (profiles.go).
	parent *Link
	lent   map[string]*Link
	// woken signals the catch-up loop when a route schedules a retry (follow.go).
	woken chan struct{}
	// Retry wake channel and crash-recovery row map keyed by route key (obligations.go).
	retrying chan struct{}
	crashed  map[string]int64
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
	logger := log.Output(logx.Rewritten(logx.Out, l.said)).With().Str("app", l.Platform.Name).Str("profile", l.Profile()).Logger()
	return &logger
}

// Receive enqueues an incoming message or event for sequential per-chat processing and returns immediately.
func (l *Link) Receive(message Message) {
	if message.Time.IsZero() {
		message.Time = time.Now()
	}
	lane := message.Chat.ID + "\x00" + message.Chat.Thread
	l.mu.Lock()
	// Deduplicate repeated deliveries by chat ID and message ID.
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

// Opened notifies the gateway that a user opened a chat so its session can be prepared before their first message.
func (l *Link) Opened(chat Chat, person Person) {
	if l.host == nil {
		return
	}
	l.Receive(Message{Chat: chat, From: person, opening: true})
}

// batchable reports whether message is plain user text eligible for burst batching.
func batchable(message Message) bool {
	text := strings.TrimSpace(message.Text)
	return text != "" && !strings.HasPrefix(text, "/") && len(message.Files) == 0 && message.Press == nil && message.Reaction == nil &&
		!message.Edited && !message.Withdrawn && !message.Stop && !message.Spoken && !message.Private
}

// batch coalesces consecutive plain text messages from the same user within the configured batch window.
func (l *Link) batch(lane string, message Message) Message {
	if !batchable(message) {
		return message
	}
	delay := l.Config.GetDuration(gatewayconfig.BatchDelay)
	split := max(l.Config.GetDuration(gatewayconfig.BatchSplitDelay), delay)
	// Use the busy-chat gap and total cap when a reply is already active.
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
	l.note = text
	l.mu.Unlock()
	if text != "" {
		l.host.sessions.TellIn(l.Profile(), text)
	}
}

// Needs marks the link as waiting for an external program to be installed, cleared on next connect.
func (l *Link) Needs(program string) {
	l.mu.Lock()
	l.needs = program
	l.mu.Unlock()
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
	l.remedy = &remedy
	l.mu.Unlock()
}

// Lost closes a dropped connection and schedules a retry after backoff (or after Later.Until).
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
	// Notify platform event hooks about the disconnect and retry schedule.
	l.host.event(l.ctx, l, "disconnected", map[string]any{"profile": l.Profile(), "error": problem, "retry_at": next.UTC().Format(time.RFC3339)})
	if conn != nil {
		conn.Close()
	}
	l.letGo()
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
	// Redact secrets and unexpanded config values before storing or logging the error.
	why := l.said(err.Error())
	l.state, l.problem, l.since, l.next = Failed, strs.Full(why), time.Now(), time.Now().Add(wait)
	l.Log().Warn().Str("error", why).Str("again", strs.Span(wait)).Msg("Chat app disconnected")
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
		return "", fmt.Errorf("%s cannot listen on %s. Stop the conflicting process or change the address in %s settings: %w",
			l.Platform.Title, strings.TrimSpace(written), l.Platform.Title, httpx.Unaddressed(err))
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
	hosted := []string{gatewayconfig.Home(name), gatewayconfig.TaskCards(name), gatewayconfig.NoticeDelivery(name)}
	for _, leaf := range []string{gatewayconfig.LeafProgress, gatewayconfig.LeafGrouping, gatewayconfig.LeafCleanup,
		gatewayconfig.LeafStreaming, gatewayconfig.LeafInterim, gatewayconfig.LeafLongRunning,
		gatewayconfig.LeafBusyDetail, gatewayconfig.LeafSteerAck, gatewayconfig.LeafReasoning, gatewayconfig.LeafReasoningStyle,
		gatewayconfig.LeafThinking, gatewayconfig.LeafFriendly, gatewayconfig.LeafLiveStatus, gatewayconfig.LeafQuietWarnings,
		gatewayconfig.LeafFooter, gatewayconfig.LeafFooterFields, gatewayconfig.LeafSummary, gatewayconfig.LeafTyping, gatewayconfig.LeafStill} {
		hosted = append(hosted, gatewayconfig.Display(name, leaf))
	}
	hash := sha256.New()
	// Include TrustEnv because changing it alters the proxy/CA environment used by new connections.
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

// Service returns the runner.Service descriptor for chat app connections, stopped last after active runs drain.
func (g *Gateway) Service() runner.Service {
	return runner.Service{Name: "chatapps", Title: "Chat apps", About: "Maintains chat app connections for scheduled profiles",
		Limit: g.config.GetDuration(gatewayconfig.DisconnectTimeout) + closeWait, Last: true, Claims: true}
}

// Start runs the connection reconciliation and media-cache cleanup loops until ctx is canceled.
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
		log.Warn().Msg("Chat app tasks did not finish before shutdown timeout")
	}
}

// running reports whether the gateway service is active.
func (g *Gateway) running() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.up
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
		for _, platform := range g.Platforms(cfg) {
			if !Wanted(cfg, platform) {
				continue
			}
			key := linkKey{profile, platform.Name}
			wanted[key] = true
			g.ensure(key, cfg, platform)
		}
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
}

// ensure creates, rebuilds (on config change), or retries (after backoff) the connection for key.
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
			// Reset retry state because updated settings may authenticate a different account.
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
	// Do not start a new connection if the service stopped concurrently.
	if !g.up {
		g.mu.Unlock()
		link.cancel()
		return
	}
	g.links[key] = link
	g.mu.Unlock()
	g.background(func() { g.connect(link) })
}

// link constructs an unstarted Link for cfg and platform.
func (g *Gateway) link(cfg *config.Config, platform Platform, made string) *Link {
	link := &Link{Config: cfg, Settings: cfg.View(gatewayconfig.Platform(platform.Name)), Platform: platform, host: g, made: made,
		state: Connecting, since: time.Now(), lanes: map[string][]Message{}}
	link.ctx, link.cancel = context.WithCancel(g.ctx)
	return link
}

// connect opens the platform connection, acquires its account lock, and starts catch-up and obligation recovery (accounts.go).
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
		result.err = fmt.Errorf("%s timed out connecting after %s.", link.Platform.Title, strs.Span(limit))
		// Close late connections that finish after timeout.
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
	// Reject connections if another profile or process already locks the account.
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
	// Clear prerequisite prompts once connected.
	link.needs, link.remedy = "", nil
	link.mu.Unlock()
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
}

// drop closes a link and stops following its chat sessions.
func (g *Gateway) drop(link *Link) {
	if err := link.close(); err != nil {
		link.Log().Warn().Err(err).Msg("Chat app did not close cleanly")
	}
	g.unfollow(link)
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
	if !Wanted(cfg, found) {
		return fmt.Errorf("%s is not configured or is disabled. Configure it in /settings chat apps.", found.Title)
	}
	if !g.running() {
		return errors.New("Chat apps are stopped in this icebath instance. Start them in /services.")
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
