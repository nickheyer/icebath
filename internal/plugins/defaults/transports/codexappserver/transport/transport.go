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

	"github.com/nickheyer/icebath/v2/internal/config"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// goneWait bounds the wait on the way out for ended programs to be gone.
const goneWait = 5 * time.Second

// Work asked of the Codex app as icebath goes
var errClosing = errors.New("icebath is on its way out, so the Codex app takes no more work.")

// A session's turn refused while the profile requires a checkpoint before every compaction
var errCheckpointed = errors.New("compression requires a checkpoint, which the Codex app's own compaction skips")

// The Codex app: the Codex program's app server doing the agent's work for the sessions whose provider's request format names it, one
// app server and one Codex thread for each session, kept while the session works and ended once it served nothing for a while or icebath
// goes
type Codex struct {
	config     *config.Config
	providers  *provider.Registry
	transports *transport.Registry
	sessions   *sessions.Registry
	tools      *tools.Registry
	packages   *packages.Registry
	terminal   *terminal.Registry

	mu sync.Mutex
	// threads has the Codex app thread for each session that used Codex, keyed by profile and session
	threads map[string]*thread
	// Whether icebath is on its way out, so no app server starts from now on
	closed bool
	// Releases of the programs looked at, by path, with when each was looked at
	versions map[string]checked
	// Told of what happens to the app servers, for the measures of the install. nil until they are wired
	tell func(event Event)
	// Sign-ins of Codex's own running, one for each profile
	signing signings
	// Short-lived app servers of the profiles' errands running now, which end as icebath goes
	errands map[*appserver.Program]bool
	// The threads the sessions of each profile were bound to, kept in its folder
	index threadIndex
	// The models Codex offered each profile's own sign-in, read a while ago
	lists modelLists
	// The models host, which knows the efforts each model takes
	listing *models.Registry
	// Starts the look at idle app servers once the first one starts, and ends it as icebath goes
	sweeping sync.Once
	stop     chan struct{}
	// idled wakes the look at idle app servers as one stops serving.
	idled chan struct{}
}

// What happened to an app server or a turn of one, as the measures of the install count it
type Event struct {
	// Turned or Exited
	Kind    string
	Profile string
	// How a turn ended: completed, interrupted, failed, tools (it waits on tools of icebath's)
	Outcome string
	// Seconds a turn that ended took from its start, the waits on icebath's tools within it. Zero for one handed to them
	Seconds float64
	// What went wrong, in words, for a failure
	Failure string
}

// Kinds of events
const (
	Turned = "turn"
	Exited = "exited"
)

// Release of a program as it was looked at, with the version of the program's file it was read for (fsx.Version)
type checked struct {
	version appserver.Version
	failure error
	at      time.Time
	stamp   string
}

// Makes the Codex app and registers it as the transport of its request format, the keeper of its sessions' messages, and a
// registrant of the server, which closes it as icebath goes so no app server outlives icebath. A session closed or deleted ends its app
// server, and the threads of sessions deleted go from Codex's folder, those deleted while icebath was not running once it starts
func Register(registry *transport.Registry, cfg *config.Config, providers *provider.Registry, stores *sessions.Registry, toolset *tools.Registry,
	pk *packages.Registry, tm *terminal.Registry, served *server.Registry, listing *models.Registry) *Codex {
	c := &Codex{config: cfg, providers: providers, transports: registry, sessions: stores, tools: toolset, packages: pk, terminal: tm,
		threads: map[string]*thread{}, versions: map[string]checked{}, stop: make(chan struct{}), idled: make(chan struct{}, 1), listing: listing}
	registry.Register(c)
	served.Register(c)
	listing.Register(c)
	stores.OnRelease(c.released)
	stores.OnStart(func(ctx context.Context) { go c.tidy(context.WithoutCancel(ctx), c.config) })
	return c
}

// Has what happens to the app servers told to the measures of the install
func (c *Codex) Telling(tell func(event Event)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tell = tell
}

// Tells the measures what happened, when they listen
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

// A route of the Codex app keeps the messages of its sessions in its Codex thread
func (c *Codex) Holds(route provider.Route) bool {
	return route.Mode == provider.ModeCodexAppServer
}

// Serves nothing: the Codex app is registered with the server to be closed with it
func (c *Codex) Mount(*connect.Server) {}

// Ends every app server as icebath goes, waiting a moment for them to be gone
func (c *Codex) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	close(c.stop)
	threads := slices.Collect(maps.Values(c.threads))
	errands := slices.Collect(maps.Keys(c.errands))
	c.mu.Unlock()
	var running []*appserver.Program
	for _, t := range threads {
		if prog := t.retire(""); prog != nil {
			running = append(running, prog)
		}
	}
	// The short-lived app servers of the profiles' errands, a sign-in waiting on the user among them, end with icebath too
	for _, prog := range errands {
		go prog.Close()
		running = append(running, prog)
	}
	gone := time.After(goneWait)
	for _, prog := range running {
		select {
		case <-prog.Done():
		case <-gone:
			return fmt.Errorf("%s of the Codex app still ran %s after they were ended", strs.Count(len(running), "app server"), goneWait)
		}
	}
	return nil
}

// The Codex app of the session of the profile, made the first time it is asked for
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
	c.sweeping.Do(func() { go c.sweep() })
	return t, nil
}

// The Codex apps of the sessions of the profile, and of every profile when empty, in no order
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

// sweep ends idle app servers, sleeping until one is due or something changes.
func (c *Codex) sweep() {
	// Settings changes wake the sweep, for each profile with an app server running
	follows := map[string]func(){}
	defer func() {
		for _, stop := range follows {
			stop()
		}
	}()
	for {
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
		// A change between the pass and the follow is caught by one more pass
		if followed {
			c.poke()
		}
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

// poke wakes the sweep, as an app server stopped serving or a setting changed.
func (c *Codex) poke() {
	select {
	case c.idled <- struct{}{}:
	default:
	}
}

// Settings a request is read with: its own, otherwise those of the profile in use
func (c *Codex) settings(request *provider.Request) *config.Config {
	return cmp.Or(request.Config, c.config)
}

type client struct {
	c     *Codex
	route provider.Route
}

func (cl *client) Route() provider.Route { return cl.route }

// Runs the request: a request of a session's turn on the session's Codex app, anything else, such as a helper's request that runs on the
// session's model, over the provider's Responses API, as a request of no turn has nothing for Codex to do
func (cl *client) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	if request.Session == nil || request.SessionID == "" {
		return cl.responses(ctx, request, fn)
	}
	cfg := cl.c.settings(request)
	// Codex shortens the thread it keeps on its own, before any checkpoint of the memory service can be saved, so a profile that requires
	// one sends no session's turn to it (upstream _refuse_checkpoint_required_on_codex_app_server)
	if cfg.GetBool(contextsconfig.CheckpointRequired) {
		return nil, &provider.APIError{Provider: cl.route.Provider, Model: cmp.Or(request.Model, cl.route.Model), Kind: provider.ErrInvalidRequest,
			Own: true, Err: errCheckpointed, Message: fmt.Sprintf("%s is on, and the Codex app shortens its thread on its own with no checkpoint "+
				"saved first, so this turn was not sent to it. Turn %s off, or pick a route that does not run the Codex app.",
				contextsconfig.CheckpointRequired, contextsconfig.CheckpointRequired)}
	}
	t, err := cl.c.thread(cfg.Profile(), request.SessionID)
	if err != nil {
		return nil, err
	}
	return t.stream(ctx, cfg, cl.route, request, fn)
}

// Sends the request over the provider's Responses API, the wire its requests take when the Codex app does not run them
func (cl *client) responses(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	factory, ok := cl.c.transports.Factories()[provider.ModeCodexResponses]
	if !ok {
		return nil, fmt.Errorf("%s needs the OpenAI responses wire for requests of no session, and this build has none.", cl.route.Provider)
	}
	route := cl.route
	route.Mode = provider.ModeCodexResponses
	made, err := factory(route)
	if err != nil {
		return nil, err
	}
	return made.Stream(ctx, request, fn)
}
