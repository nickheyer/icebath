package transport

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Shutdown timeout waiting for app server processes to exit.
const goneWait = 5 * time.Second

// sweepRetry is how long the idle sweep waits before its next pass after a pass panicked.
const sweepRetry = time.Minute

// Returned when new Codex app work arrives after shutdown begins.
var errClosing = errors.New("icebath is shutting down and cannot accept new Codex app work.")

// Underlying error when a profile requires checkpoints before compaction.
var errCheckpointed = errors.New("compaction requires a checkpoint, which built-in Codex compaction skips")

// Codex manages long-lived Codex app server subprocesses and session threads for providers using ModeCodexAppServer.
type Codex struct {
	config     *config.Config
	providers  *provider.Registry
	transports *transport.Registry
	sessions   *sessions.Registry
	tools      *tools.Registry
	packages   *packages.Registry
	terminal   *terminal.Registry

	mu sync.Mutex
	// Active session threads keyed by profile and session ID.
	threads map[string]*thread
	// True after Close begins so no new app servers launch.
	closed bool
	// Codex binary versions cached by binary path.
	versions map[string]checked
	// Optional telemetry callback for turn and exit events.
	tell func(event Event)
	// In-progress interactive sign-in flows keyed by profile.
	signing signings
	// Short-lived app server processes tracked for cleanup on shutdown.
	errands map[*appserver.Program]bool
	// Per-profile index mapping session IDs to bound Codex threads.
	index threadIndex
	// Cached model lists per profile.
	lists modelLists
	// Models registry providing per-model reasoning effort constraints.
	listing *models.Registry
	// Idle-reaper goroutine coordination.
	sweeping sync.Once
	stop     chan struct{}
	// Signals the idle reaper when a server stops serving or settings change.
	idled chan struct{}
	// life ends when Close begins, which cuts short every cleanup of orphaned threads, and background counts those cleanups and the idle
	// sweep, which Close waits for.
	life       context.Context
	end        context.CancelFunc
	background sync.WaitGroup
}

// Event describes a Codex app server turn completion or unexpected exit for telemetry.
type Event struct {
	// Event kind: Turned or Exited.
	Kind    string
	Profile string
	// Turn outcome: completed, interrupted, failed, or tools.
	Outcome string
	// Turn duration in seconds (0 when returning control to icebath tools).
	Seconds float64
	// Failure reason for failed turns or unexpected exits.
	Failure string
}

// Telemetry event kind constants.
const (
	Turned = "turn"
	Exited = "exited"
)

// checked caches a Codex version probe result against the binary's file stamp.
type checked struct {
	version appserver.Version
	failure error
	at      time.Time
	stamp   string
}

// Register creates and registers the Codex app transport, session cleanup hooks, and model lister.
func Register(registry *transport.Registry, cfg *config.Config, providers *provider.Registry, stores *sessions.Registry, toolset *tools.Registry,
	pk *packages.Registry, tm *terminal.Registry, served *server.Registry, listing *models.Registry) *Codex {
	c := &Codex{config: cfg, providers: providers, transports: registry, sessions: stores, tools: toolset, packages: pk, terminal: tm,
		threads: map[string]*thread{}, versions: map[string]checked{}, stop: make(chan struct{}), idled: make(chan struct{}, 1), listing: listing}
	c.life, c.end = context.WithCancel(context.Background())
	registry.Register(c)
	served.Register(c)
	listing.Register(c)
	stores.OnRelease(c.released)
	stores.OnStart(func(ctx context.Context) { c.tidyAside(ctx, c.config) })
	return c
}

// Telling registers a callback to receive Codex app server telemetry events.
func (c *Codex) Telling(tell func(event Event)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tell = tell
}

// told dispatches event to the registered telemetry callback if present.
func (c *Codex) told(event Event) {
	c.mu.Lock()
	tell := c.tell
	c.mu.Unlock()
	if tell != nil {
		tell(event)
	}
}

func (c *Codex) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{
		provider.ModeCodexAppServer: func(route provider.Route) (provider.Client, error) { return &client{c: c, route: route}, nil },
	}
}

// Holds reports whether route stores session conversation state inside a Codex thread.
func (c *Codex) Holds(route provider.Route) bool {
	return route.Mode == provider.ModeCodexAppServer
}

// Mount is a no-op because Codex registers as a server component only for shutdown cleanup via Close.
func (c *Codex) Mount(*connect.Server) {}

// Close shuts down all active session and errand app servers and waits up to goneWait for exit.
func (c *Codex) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	close(c.stop)
	c.end()
	threads := slices.Collect(maps.Values(c.threads))
	errands := slices.Collect(maps.Keys(c.errands))
	c.mu.Unlock()
	var running []*appserver.Program
	for _, t := range threads {
		if prog := t.retire(""); prog != nil {
			running = append(running, prog)
		}
	}
	// Terminate short-lived errand app servers (such as active login flows) alongside session servers.
	for _, prog := range errands {
		closeAside(prog)
		running = append(running, prog)
	}
	gone := time.After(goneWait)
	for _, prog := range running {
		select {
		case <-prog.Done():
		case <-gone:
			return fmt.Errorf("%s did not exit within %s of shutdown", strs.Count(len(running), "Codex app server"), goneWait)
		}
	}
	settled := make(chan struct{})
	go func() {
		c.background.Wait()
		close(settled)
	}()
	select {
	case <-settled:
	case <-gone:
		return fmt.Errorf("Codex background work did not stop within %s of shutdown", goneWait)
	}
	return nil
}

// closeAside stops prog on a goroutine of its own so the caller does not wait for the app server to exit.
func closeAside(prog *appserver.Program) {
	go func() {
		defer transport.Recovered("stopping a Codex app server")
		prog.Close()
	}()
}

// thread returns or creates the thread state for profile and session.
func (c *Codex) thread(profile, session string) (*thread, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, errClosing
	}
	key := profile + "\x00" + session
	t := c.threads[key]
	if t == nil {
		t = &thread{c: c, profile: profile, session: session, asking: map[string]context.CancelFunc{}}
		c.threads[key] = t
	}
	c.sweeping.Do(func() { c.background.Go(c.sweep) })
	return t, nil
}

// threadsOf returns active threads for profile, or all threads if profile is empty.
func (c *Codex) threadsOf(profile string) []*thread {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []*thread
	for _, t := range c.threads {
		if profile == "" || t.profile == profile {
			out = append(out, t)
		}
	}
	return out
}

// sweep periodically terminates idle Codex app servers and reacts to profile idle-timeout changes.
func (c *Codex) sweep() {
	defer transport.Recovered("sweeping idle Codex app servers")
	// Watch profile configs for idle timeout updates while servers are running.
	follows := map[string]func(){}
	defer func() {
		for _, stop := range follows {
			stop()
		}
	}()
	for {
		next := c.pass(follows)
		var timer *time.Timer
		var due <-chan time.Time
		if !next.IsZero() {
			timer = time.NewTimer(time.Until(next))
			due = timer.C
		}
		stopped := false
		select {
		case <-c.stop:
			stopped = true
		case <-due:
		case <-c.idled:
		}
		if timer != nil {
			timer.Stop()
		}
		if stopped {
			return
		}
	}
}

// pass retires idle app servers and keeps a settings watch on each profile that still runs one, returning when the next server falls
// idle. A panic in the pass is written to the log and the next pass comes after sweepRetry, so the sweep keeps running.
func (c *Codex) pass(follows map[string]func()) (next time.Time) {
	defer func() {
		if p := recover(); p != nil {
			transport.Crashed("retiring idle Codex app servers", p)
			next = time.Now().Add(sweepRetry)
		}
	}()
	next, running := c.retireIdle()
	for profile, stop := range follows {
		if !running[profile] {
			stop()
			delete(follows, profile)
		}
	}
	followed := false
	for profile := range running {
		if follows[profile] == nil {
			follows[profile] = c.config.In(profile).Follow(c.poke)
			followed = true
		}
	}
	// Re-check once after adding a watcher so updates between passes are not missed.
	if followed {
		c.poke()
	}
	return next
}

// retireIdle ends the app servers past their idle limit, and returns the next due time.
func (c *Codex) retireIdle() (time.Time, map[string]bool) {
	var next time.Time
	running := map[string]bool{}
	for _, t := range c.threadsOf("") {
		at, runs := t.idleEnd(c.config.In(t.profile).GetDuration(codexappconfig.Idle))
		if !runs {
			continue
		}
		if !at.IsZero() && !at.After(time.Now()) {
			t.retire("")
			continue
		}
		running[t.profile] = true
		if !at.IsZero() && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	return next, running
}

// poke wakes the sweep when an app server stops serving or a setting changes.
func (c *Codex) poke() {
	select {
	case c.idled <- struct{}{}:
	default:
	}
}

// settings returns request-specific configuration or falls back to the transport default.
func (c *Codex) settings(request *provider.Request) *config.Config {
	return cmp.Or(request.Config, c.config)
}

type client struct {
	c     *Codex
	route provider.Route
}

func (cl *client) Route() provider.Route { return cl.route }

// Stream executes a session turn on the Codex app server, delegating sessionless requests to the Responses transport.
func (cl *client) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	if request.Session == nil || request.SessionID == "" {
		return cl.responses(ctx, request, fn)
	}
	cfg := cl.c.settings(request)
	// Codex compacts threads automatically without saving a memory checkpoint, so reject turns when checkpoints are required.
	if cfg.GetBool(contextsconfig.CheckpointRequired) {
		return nil, &provider.APIError{Provider: cl.route.Provider, Model: cmp.Or(request.Model, cl.route.Model), Kind: provider.ErrInvalidRequest,
			Own: true, Err: errCheckpointed, Message: fmt.Sprintf("%s is enabled, and the Codex app compacts threads automatically without saving a checkpoint first. "+
				"Disable %s or select a route that does not use the Codex app.",
				contextsconfig.CheckpointRequired, contextsconfig.CheckpointRequired)}
	}
	t, err := cl.c.thread(cfg.Profile(), request.SessionID)
	if err != nil {
		return nil, err
	}
	return t.stream(ctx, cfg, cl.route, request, fn)
}

// responses routes sessionless helper requests over the OpenAI Responses API transport.
func (cl *client) responses(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	factory, ok := cl.c.transports.Factories()[provider.ModeCodexResponses]
	if !ok {
		return nil, fmt.Errorf("%s requires the OpenAI Responses transport for sessionless requests, which is unavailable in this build.", cl.route.Provider)
	}
	route := cl.route
	route.Mode = provider.ModeCodexResponses
	made, err := factory(route)
	if err != nil {
		return nil, err
	}
	return made.Stream(ctx, request, fn)
}
