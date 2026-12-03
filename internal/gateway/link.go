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

// How a profile's connection to an app stands
const (
	Connecting = "connecting"
	Connected  = "connected"
	// The last try failed, and another comes once its wait is over
	Failed = "failed"
)

// How often the host looks at which connections its profiles want, and tries the failed ones again
const keepEvery = 5 * time.Second

// Longest the host waits for what it has under way as it closes, and the least and most a failed connection waits before its next try
const (
	closeWait  = 10 * time.Second
	firstRetry = 5 * time.Second
	lastRetry  = 5 * time.Minute
)

// Ids of the messages a connection last saw that are remembered, so a copy the app sends again is not answered twice
const seenKept = 2048

// A profile's connection to one chat app, as its adapter sees the host and the host sees it: the settings it connects with, where the
// messages that arrive go, and how it stands
type Link struct {
	// Settings of the profile, and the app's own section of them
	Config   *config.Config
	Settings config.View
	Platform Platform

	host *Gateway
	// Where the messages of a connection no host keeps go, what hears that it fell, and what hears what it tells the person
	arrive func(Message)
	fell   func(error)
	told   func(string)
	// Ends with the connection: what the adapter listens and waits on is bound to it
	ctx    context.Context
	cancel context.CancelFunc
	// What the connection was made of, so a change of the app's settings makes it again
	made string

	mu      sync.Mutex
	conn    Connection
	state   string
	problem string
	since   time.Time
	tries   int
	next    time.Time
	// The connection the sessions handed to the app and claimed by an icebath that ended were last put back to waiting for, by since
	// when it stood (handoff.go)
	reclaimed time.Time
	// Sessions handed to the app whose icebath still let go of them when they were claimed, by when that was first found (handoff.go)
	awaited map[string]time.Time
	// What the connection waits on the person for, such as a code to type on their phone, empty for nothing
	note string
	// needs is the program the app waits for before it connects, or empty (Needs)
	needs string
	// remedy is the switch the app's row offers to turn on so it connects, or nil (Offers)
	remedy *Remedy
	// Listeners the adapter serves on, closed with the connection
	servers []*http.Server
	// Ids of the messages last seen, oldest first
	seen []string
	// Ids of the messages last answered or sent to a session, oldest first (edited.go)
	taken []string
	// The chats the connection last listed for a tool that sends messages, and when (directory.go)
	listed   []Chat
	listedAt time.Time
	// Messages of each chat waiting their turn, so those of one chat are handled in the order they came
	lanes map[string][]Message
	// The app took no draft, such as from an account it gives none, so replies grow in messages (stream.go)
	undrafted bool
	// Lets go of the lock on the account the connection is signed in as, nil while it holds none, and the account it was refused last as
	// another profile connects it, which it is not connected again for while that one holds it (accounts.go)
	account func()
	refused Person
	// The commands an app with a menu of its own was last handed, as one text, and when they were last looked at (events.go)
	menu   string
	menuAt time.Time
	// Connection of another profile this one answers chats through, nil for a connection of its own, and the connections other profiles
	// answer chats through this one with, by profile (profiles.go)
	parent *Link
	lent   map[string]*Link
	// woken wakes the link's catch-up loop when a chat falls behind (follow.go)
	woken chan struct{}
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

// late has the chat brought up to its session again once its wait is over, and wakes the catch-up loop to time it.
func (l *Link) late(r *route) {
	r.late()
	select {
	case l.wakes() <- struct{}{}:
	default:
	}
}

// Name of the profile the connection is of
func (l *Link) Profile() string {
	return l.Config.Profile()
}

// Context that ends with the connection
func (l *Link) Context() context.Context {
	return l.ctx
}

// Folder of the profile the connection keeps its own files in, such as the keys of a device or where a sync left off
func (l *Link) Folder() string {
	return Folder(l.Config, l.Platform.Name)
}

// Folder the profile of the settings keeps the files of an app in, for what the app's plugin does without a connection, such as a tool
// that reads what a connection wrote
func Folder(cfg *config.Config, name string) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "gateway", name)
}

// Client for the app's requests, through the proxy and with the authorities of the profile's environment; no limit of its own for zero
func (l *Link) Client(timeout time.Duration) *http.Client {
	return httpx.Client(l.Config.Getenv, timeout)
}

// Environment of the profile, which names the proxy and the authorities of the app's sockets
func (l *Link) Env() httpx.Env {
	return l.Config.Getenv
}

// Logger whose records name the app and the profile, every text of a record said as said gives it before the log of the process takes it:
// its message, and each value of its fields that is text, an error or holds text
func (l *Link) Log() *zerolog.Logger {
	logger := log.Output(logx.Rewritten(logx.Out, l.said)).With().Str("app", l.Platform.Name).Str("profile", l.Profile()).Logger()
	return &logger
}

// Hands the host a message that arrived. It returns at once: the messages of one chat are handled one after another in the order they
// came, those of different chats side by side
func (l *Link) Receive(message Message) {
	if message.Time.IsZero() {
		message.Time = time.Now()
	}
	lane := message.Chat.ID + "\x00" + message.Chat.Thread
	l.mu.Lock()
	// An app may hand a message out again, which is taken once: by its id within its chat, as ids may repeat from chat to chat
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

// Tells the host a person opened a chat without writing there yet, such as a thread of the app's own they started with the bot or the
// app's page of their direct chat with it: the chat's session is readied for them as their first message would ready it, where the
// profile lets them in, so what the app told of the chat is with the session before they write. The agent hears nothing of it and nothing
// is posted. It returns at once, taking its turn among the messages of the chat
func (l *Link) Opened(chat Chat, person Person) {
	if l.host == nil {
		return
	}
	l.Receive(Message{Chat: chat, From: person, opening: true})
}

// Whether a message is text alone a person wrote, which the texts they send right after it join
func batchable(message Message) bool {
	text := strings.TrimSpace(message.Text)
	return text != "" && !strings.HasPrefix(text, "/") && len(message.Files) == 0 && message.Press == nil && message.Reaction == nil &&
		!message.Edited && !message.Withdrawn && !message.Stop && !message.Spoken && !message.Private
}

// The message with the texts the same person sent right after it in the same chat, read as one where the profile batches them, so a
// thought sent in pieces is answered once: each piece waited for within the profile's delay of the one before, and within the longer
// one after a piece as long as the app takes in a message, which the app may have cut from a longer one. While a reply runs, the pieces
// are waited for within the delay of a busy chat instead, and no longer than its bound from the first
func (l *Link) batch(lane string, message Message) Message {
	if !batchable(message) {
		return message
	}
	delay := l.Config.GetDuration(gatewayconfig.BatchDelay)
	split := max(l.Config.GetDuration(gatewayconfig.BatchSplitDelay), delay)
	// While a reply runs a burst is closed by the quiet of a busy chat, and held no longer than its bound from the first message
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

// Whether a reply runs in the session of the chat the message was written in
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

// Tells the person on the profile what the connection needs of them, such as a code to type on their phone: shown in the app, and kept
// with how the connection stands until the next thing it tells; empty text says it needs nothing more. A value of the app's settings in it
// is said as the settings write it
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

// Remedy is a switch of an app's settings that may let it connect, which the app's row turns on.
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

// Says the connection fell and does not come back on its own, such as a token the app took away: the host closes it and connects again
// after a wait, no sooner than the time a Later names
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
	// The hooks of the events of chat apps hear the connection fell, why, and when it is tried again
	l.host.event(l.ctx, l, "disconnected", map[string]any{"profile": l.Profile(), "error": problem, "retry_at": next.UTC().Format(time.RFC3339)})
	if conn != nil {
		conn.Close()
	}
	l.letGo()
}

// Marks the connection failed, its next try after a wait twice the one before, or at the time a failure that is Later names when that is
// further off; the lock held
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
	// Why is said with every value of the app's settings as the settings write it, and its secrets masked
	why := l.said(err.Error())
	l.state, l.problem, l.since, l.next = Failed, strs.Full(why), time.Now(), time.Now().Add(wait)
	l.Log().Warn().Str("error", why).Str("again", strs.Span(wait)).Msg("A chat app is not connected")
}

// A failure of a connection no try mends before the time it names, such as an account the app banned for a while: handed to Lost, or
// given back by Connect, it has the next try wait for that time. Its error says why, and when where the app told
type Later struct {
	Err   error
	Until time.Time
}

func (l *Later) Error() string { return l.Err.Error() }

func (l *Later) Unwrap() error { return l.Err }

// Text of the setting under the key as the settings write it, every ${NAME} kept, the spaces around it trimmed: what a message of the
// connection says of a value of its settings, which never shows the value of a variable it names
func (l *Link) Written(key string) string {
	return strings.TrimSpace(cast.ToString(l.Config.Written(key)))
}

// Serves the handler at the address until the connection closes, for an app that posts its messages to icebath: the address taken, which
// names the port picked when the one asked for was zero. With no address nothing listens, and the posts arrive at the HTTP API alone.
// Written is the address as the settings write it, which a refusal says
func (l *Link) Serve(address, written string, handler http.Handler) (string, error) {
	if address = strings.TrimSpace(address); address == "" {
		return "", nil
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return "", fmt.Errorf("%s can't listen at %s. Stop the program that uses the address, or change the address in the settings of %s. "+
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

// A connection no host keeps: it ends with the context, the messages that arrive go to arrive, fell hears when the adapter says the
// connection is lost, and told what it tells the person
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

// The live connection, ErrOffline while there is none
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

// Since when the connection stands as it does, that of the profile whose connection this one answers through for a lent one
func (l *Link) standing() time.Time {
	if l.parent != nil {
		return l.parent.standing()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.since
}

// Ends the connection and what it served on, and lets go of the account it was signed in as once it closed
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

// How a profile's connection to an app stands, for the people who look after it
type Status struct {
	Profile  string
	Platform Platform
	// The profile has it turned on and set up
	Wanted bool
	// This icebath keeps the connections of the profile's apps, as another icebath of the computer may in its place
	Here bool
	// Connecting, Connected or Failed, empty for one this icebath does not keep
	State string
	// Why the last try failed
	Problem string
	// What the connection waits on the person for, empty for nothing
	Note string
	// Needs is the program the app waits for before it connects, or empty
	Needs string
	// Remedy is the switch the app's row offers to turn on so it connects, or nil
	Remedy *Remedy
	// Since when it stands so, and when a failed one is tried again
	Since, Next time.Time
	// Account the connection is signed in as, as far as the app told
	Identity Person
	// Tries that failed in a row, and since this process started the times it connected and the times a connection that stood fell
	Tries, Connects, Losses int
}

// How often a profile's connection to an app connected and fell in this process, which outlives each connection made
type tally struct {
	connects, losses int
}

// Counts a connection of the profile to the app that connected, or one that stood and fell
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

// What the connection is made of: every setting of the app's section as the profile has it, so a change of one makes the connection again.
// The home chat is no part of it, as it says only where deliveries go and a connection may name it itself, nor are what the host reads
// itself as each reply runs: how the chats show the work on a reply, the cards of tasks and who sees the notices, which /verbose and
// /footer in a chat may change. The words an app shows while the agent thinks are part of it, as the connection reads them
func fingerprint(cfg *config.Config, platform Platform) string {
	name := platform.Name
	hosted := []string{gatewayconfig.Home(name), gatewayconfig.TaskCards(name), gatewayconfig.NoticeDelivery(name)}
	for _, leaf := range []string{gatewayconfig.LeafProgress, gatewayconfig.LeafGrouping, gatewayconfig.LeafCleanup,
		gatewayconfig.LeafPreview, gatewayconfig.LeafStreaming, gatewayconfig.LeafInterim, gatewayconfig.LeafLongRunning,
		gatewayconfig.LeafBusyDetail, gatewayconfig.LeafSteerAck, gatewayconfig.LeafReasoning, gatewayconfig.LeafReasoningStyle,
		gatewayconfig.LeafThinking, gatewayconfig.LeafFriendly, gatewayconfig.LeafLiveStatus, gatewayconfig.LeafQuietWarnings,
		gatewayconfig.LeafFooter, gatewayconfig.LeafFooterFields, gatewayconfig.LeafSummary, gatewayconfig.LeafTyping, gatewayconfig.LeafStill} {
		hosted = append(hosted, gatewayconfig.Display(name, leaf))
	}
	hash := sha256.New()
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

// The connections of the chat apps as a service of this icebath. The results of runs go out through them, so they stop after the runs
func (g *Gateway) Service() runner.Service {
	return runner.Service{Name: "chatapps", Title: "Chat apps", About: "Keeps the connections of the chat apps of the profiles this icebath runs",
		Limit: g.config.GetDuration(gatewayconfig.DisconnectTimeout) + closeWait, Last: true, Claims: true}
}

// Keeps the connections of the profiles this icebath runs while the service runs: looked at now and every little while after, the media
// caches looked through now and every hour after. As it stops every connection closes and what was started for their chats is waited
// for, so no chat app stays connected while the service is down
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

// Ends every connection as the service of the chat apps stops, all at once, and waits a while for what was started for their chats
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
		log.Warn().Msg("Work for the chats of the chat apps did not end in time as their service stopped")
	}
}

// Whether the service of the chat apps runs in this icebath
func (g *Gateway) running() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.up
}

// Why the chat apps are not ready: each app a profile this icebath runs wants that is not connected, with why; empty once every one is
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

// Brings the connections in line with what the profiles this icebath runs want: one made for each app turned on and set up, a failed one
// tried again once its wait is over, one whose settings changed made again, and one no longer wanted closed. Nothing while the service of
// the chat apps is down
func (g *Gateway) keep() {
	if g.ctx.Err() != nil || !g.running() {
		return
	}
	wanted := map[linkKey]bool{}
	for _, profile := range g.runner.Scheduled() {
		cfg := g.settings(profile)
		for _, platform := range g.Platforms(cfg) {
			if !g.wanted(cfg, platform) {
				continue
			}
			key := linkKey{profile, platform.Name}
			wanted[key] = true
			g.ensure(key, cfg, platform)
		}
		// People approved in another icebath are told so through the connections this one holds
		g.access.Greet(g.ctx, cfg)
	}
	// A connection that told the account it is signed in as only once it was made takes that account now
	g.signed()
	// The menus of commands of the apps follow the commands as they change
	g.republish()
	// Sessions handed to an app from elsewhere go on in its home chat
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

// Makes the connection when there is none, again when its settings changed or its wait after a failure is over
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
			// Settings made anew may sign in as another account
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

// A connection of the profile of the settings to the app, not yet made
func (g *Gateway) link(cfg *config.Config, platform Platform, made string) *Link {
	link := &Link{Config: cfg, Settings: cfg.View(gatewayconfig.Platform(platform.Name)), Platform: platform, host: g, made: made,
		state: Connecting, since: time.Now(), lanes: map[string][]Message{}}
	link.ctx, link.cancel = context.WithCancel(g.ctx)
	return link
}

// Connects within the time the settings give, then sends the chats what their sessions wrote while nothing was connected. The account it
// is signed in as is the profile's alone while it is connected, and one another profile connects is left alone (accounts.go)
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
	// A connection signed in as an account another profile or another icebath of this computer connects already is closed again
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
	// The hooks of the events of chat apps hear the connection came up, and as which account where the app tells
	connected := map[string]any{"profile": link.Profile(), "account_id": "", "account_name": ""}
	if identified, ok := result.conn.(Identified); ok {
		connected["account_id"], connected["account_name"] = identified.Identity().ID, identified.Identity().Name
	}
	g.event(link.ctx, link, "connected", connected)
	// An app with a menu of commands lists those a person may run
	link.mu.Lock()
	link.menu, link.menuAt = "", time.Now()
	link.mu.Unlock()
	g.background(func() { g.publish(link.ctx, link) })
	// What was said in its chats of several people is let go of where the profile no longer shows its sessions such messages
	g.background(func() { g.unsay(link.ctx, link) })
	g.resume(link)
	// The chats other profiles answer through this connection go on as well
	for _, lent := range g.lends(link) {
		g.resume(lent)
	}
}

// Closes a connection no longer wanted, and stops following the sessions of its chats
func (g *Gateway) drop(link *Link) {
	if err := link.close(); err != nil {
		link.Log().Warn().Err(err).Msg("A chat app did not close cleanly")
	}
	g.unfollow(link)
}

// The live connection of the profile to the app
func (g *Gateway) linked(profile, platform string) (*Link, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if link, ok := g.links[linkKey{profile, platform}]; ok {
		return link, true
	}
	// A profile with no account of its own on the app writes through the one that answers chats for it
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

// Ends the connections of the profile before its folder moves or goes, which the profile's next claim makes again
func (g *Gateway) Stop(profile string) error {
	g.mu.Lock()
	var gone []*Link
	for key, link := range g.links {
		if key.profile == profile {
			gone = append(gone, link)
			delete(g.links, key)
		}
	}
	// What the host holds of the profile's chats is read again from its sessions once the profile connects again, under whatever name
	for key, r := range g.routes {
		if r.Profile == profile {
			delete(g.routes, key)
		}
	}
	// As is what was said in its chats of several people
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

// How the profile's connection to each of its apps stands, in the order the apps were registered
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

// Brings the connections in line with what the profiles want now, without waiting for the next look, such as once a person turned an
// app on or off
func (g *Gateway) Keep() {
	if g.runner != nil {
		g.background(g.keep)
	}
}

// Makes the profile's connection to the app again now, such as after a person fixed what was wrong with it
func (g *Gateway) Reconnect(profile, platform string) error {
	cfg := g.settings(profile)
	found, ok := g.Platform(cfg, platform)
	if !ok {
		return fmt.Errorf("There is no chat app named %s.", platform)
	}
	if !g.wanted(cfg, found) {
		return fmt.Errorf("%s is not set up or is turned off. Set it up in /settings chat apps.", found.Title)
	}
	if !g.running() {
		return errors.New("The chat apps are down in this icebath, so nothing connects. Bring them up in /services.")
	}
	if !g.runner.Scheduling(cfg.Profile()) {
		return fmt.Errorf("Another icebath of this computer runs the chat apps of %s now.", cfg.Profile())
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
