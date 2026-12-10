package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/osv"
	"github.com/nickheyer/icebath/v2/internal/packages"
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What sampling needs to reach the helper models of a profile when no session is calling
type Helpers struct {
	Tasks       *auxiliary.Registry
	Providers   *provider.Registry
	Transports  *transport.Registry
	Credentials *credentials.Registry
	// Package manager whose Node, npm and uv run the npx, npm, node, uv and uvx servers
	Packages *packages.Packages
	// Hook points the consents servers ask for are told to, as approvals
	Hooks *hooks.Hooks
	// Terminal host whose environment of a profile's commands the clone and setup of a server installed from source run in
	Terminal *terminal.Terminal
	// Runner host, whose routes servers deliver the events subscribed to and whose runs follow each
	Runner *runner.Runner
}

// Engine of the MCP plugin: the servers each profile connects, their tools, sign ins and connection operations
type Manager struct {
	// Ends as the manager closes, which ends every wait of the manager's own
	ctx    context.Context
	cancel context.CancelFunc

	config  *config.Config
	catalog *mcp.Registry
	helpers Helpers
	owner   mcp.Owner
	// Sign ins in progress, by id
	logins sync.Map
	// Connection operations of manage_connections
	ops *operations
	// Pools of lent servers being stopped apart from what let go of them, which Close waits for
	retiring sync.WaitGroup
	// Refresh loops of event subscriptions running, which a new subscription wakes
	wakers wakers
	// Signalled each time anything the settings of a profile with a pool come from changed, which following takes up
	changed chan struct{}
	// Ends the following of the settings in use, set once the first pool was made
	unfollow func()
	// Starts following and the following of the settings in use, once, as the first pool is made
	followOnce sync.Once
	// The goroutine following runs in, which Close waits for
	watching sync.WaitGroup
	// Tells the user on the profile of the settings something in the app, such as that the servers settings changed
	say func(cfg *config.Config, text string)
	// Tools host the manager's tools are registered in, which a reload tells that every check of a tool counts as asked again. nil for a
	// manager registered nowhere
	tools *tools.Registry

	mu    sync.Mutex
	pools map[string]*pool
	// Pools of the servers programs lent sessions, each by the profile, the folder and the servers it is of
	lent   map[string]*pool
	closed bool
	// Times the servers of each profile were loaded again from scratch by Reload, by profile
	reloads map[string]uint64
}

func newManager(cfg *config.Config, catalog *mcp.Registry, helpers Helpers, owner mcp.Owner) *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{ctx: ctx, cancel: cancel, config: cfg, catalog: catalog, helpers: helpers, owner: owner, pools: map[string]*pool{},
		lent: map[string]*pool{}, reloads: map[string]uint64{}, wakers: wakers{held: map[[2]string]map[chan struct{}]bool{}},
		changed: make(chan struct{}, 1)}
	m.ops = newOperations(m)
	// Without the runner host nothing shows the user a word, so what would be told goes to the log
	m.say = func(cfg *config.Config, text string) { log.Info().Str("profile", cfg.Profile()).Msg(text) }
	if helpers.Runner != nil {
		m.say = helpers.Runner.Tell
	}
	return m
}

// Why no server of the pool starts any more, empty while one may: icebath is shutting down, or the pool of a profile's own servers is no
// longer the profile's, as the profile stopped or was deleted while something connected it
func (p *pool) retired() string {
	p.m.mu.Lock()
	defer p.m.mu.Unlock()
	switch {
	case p.m.closed:
		return "The server was not started because icebath is shutting down."
	case p.loan == nil && p.m.pools[p.profile] != p:
		return "The server was not started because its profile stopped."
	}
	return ""
}

// Servers of one profile
type pool struct {
	m       *Manager
	profile string
	cfg     *config.Config

	mu      sync.Mutex
	servers map[string]*server
	// Servers connecting now, and why the last connect of each failed
	connecting map[string]bool
	failures   map[string]string
	// When a server that failed to connect may be tried again, and how many times it failed in a row
	cooldown map[string]time.Time
	strikes  map[string]int
	run      *discovery
	// Folder ${workspaceFolder} and stdio servers without a cwd start in, the one of the session that first asked
	workspace string
	providers map[string]*mcp.Provider
	warned    map[string]bool
	stderr    *logx.File
	tallies   tallies
	// Servers of the catalog extensions ship, as the servers were last read
	bundled []mcp.Entry
	// What a pool of lent servers is of, nil for the pool of a profile's own servers
	loan *loan
	// asker is the latest preparing session's install consent, which a server's runtime install asks through.
	asker packages.Consent
	// Settings each enabled server of the profile runs with, as they were applied, by name: nil until a discovery first takes the settings
	// up, and again once every server stopped. And the settings the user was last told wait for /reload-mcp, nil while none wait
	applied, looked entries
	// Ends the following of the profile's own settings, nil for a pool that follows none
	unfollow func()
	// Times every server of the pool was stopped at once, and each server was dropped, which stops what a discovery pass that started before
	// connects of them
	closes uint64
	drops  map[string]uint64
	// What reloads and applied changes of the settings did to each server that no note told the open sessions yet, by name, the count of
	// those changes, whose last alone tells them, and the discovery passes their note waits for
	unnoted map[string]string
	changes uint64
	noting  []*discovery

	// Tools of every server, built again once something changed, and how many tools each server offered before a name two servers map to
	// went to the first
	defsMu  sync.Mutex
	defs    []tools.Def
	counts  map[*server]int
	version atomic.Int64
	built   int64
}

// One discovery pass of a profile
type discovery struct {
	done chan struct{}
}

// Key of the mark of the discovery pass a connect runs for, in the context it runs with
type passKey struct{}

// What a discovery pass started after: how many times every server of the pool was stopped at once, and each server was dropped
type passMark struct {
	closes uint64
	drops  map[string]uint64
}

// Whether every server of the pool was stopped at once, or the server dropped, since the discovery pass the context is of started, so the
// settings the pass read of the server are no longer the ones to connect it with, p.mu held. False for a connect no pass makes
func (p *pool) passed(ctx context.Context, name string) bool {
	mark, ok := ctx.Value(passKey{}).(passMark)
	return ok && (mark.closes != p.closes || mark.drops[name] != p.drops[name])
}

func (d *discovery) alive() bool {
	select {
	case <-d.done:
		return false
	default:
		return true
	}
}

// Pool of the profile the settings are of, made the first time it is asked for. A pool made follows the settings of its own profile from
// then on, which the follower of the settings in use does not read once another profile is in use, and the first one made starts following
func (m *Manager) pool(cfg *config.Config) *pool {
	profile := cfg.Profile()
	if p := m.existing(profile); p != nil {
		return p
	}
	// The follower reads the files its settings come from as it starts, so it is made before the lock that every tool listing takes
	own := m.config.In(profile)
	unfollow := own.Follow(m.signal)
	m.mu.Lock()
	p := m.pools[profile]
	made := p == nil && !m.closed
	if p == nil {
		p = &pool{m: m, profile: profile, cfg: own, servers: map[string]*server{}, connecting: map[string]bool{}, failures: map[string]string{},
			cooldown: map[string]time.Time{}, strikes: map[string]int{}, providers: map[string]*mcp.Provider{}, warned: map[string]bool{},
			tallies: tallies{spent: map[[2]string]float64{}, asks: map[[2]string]*sync.Mutex{}}}
		if made {
			p.unfollow = unfollow
		}
		m.pools[profile] = p
	}
	m.mu.Unlock()
	if !made {
		unfollow()
		return p
	}
	m.followOnce.Do(m.follow)
	return p
}

// Pool of a profile when it exists, nil before anything asked for it
func (m *Manager) existing(profile string) *pool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pools[profile]
}

// Marks the tools to be built again
func (p *pool) touch() { p.version.Add(1) }

// Folder of the profile
func (p *pool) dir() string { return p.cfg.ProfileDir(p.profile) }

// Folder the profile's servers work in: that of the first session that connected them, otherwise the profile's own, never the folder the
// server process started in, which no window of a shared server works in
func (p *pool) workspaceDir() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.workspace != "" {
		return p.workspace
	}
	return p.dir()
}

// Every server the profile sets up, those extensions ship included, by name: suspicious ones and ones with broken cost tables left out,
// none at all in safe mode
func (p *pool) specs() map[string]*spec {
	if safe(p.cfg) {
		return map[string]*spec{}
	}
	if p.loan != nil {
		return p.lentSpecs()
	}
	return p.configured(table(p.cfg.Written(mcpconfig.Servers)), keptValues(p.cfg), p.workspaceDir())
}

// Values the profile keeps for its servers to read, read from the settings the first time they are asked for
func keptValues(cfg *config.Config) func() map[string]any {
	var values map[string]any
	read := false
	return func() map[string]any {
		if !read {
			values, read = table(cfg.Get(mcpconfig.Values)), true
		}
		return values
	}
}

// Servers of the servers table and those extensions ship, by name, rendered with the values the profile keeps and started in the
// workspace: suspicious ones and ones with broken cost tables left out
func (p *pool) configured(raw map[string]any, values func() map[string]any, workspace string) map[string]*spec {
	out := map[string]*spec{}
	rejected := map[string]bool{}
	for name, value := range raw {
		entry := table(value)
		if entry == nil {
			continue
		}
		// The server is read once, then judged as written and as it reads once every ${NAME} in it is put in, so no reference hides what it
		// stands for, and what is said of it names its references as written
		s := parsed(renderWith(p.cfg, workspace, values(), nil), name, entry)
		issues := validate(name, entry)
		if len(issues) == 0 {
			for _, issue := range validate(name, s.rendered) {
				issues = append(issues, s.unrendered(issue))
			}
		}
		if len(issues) > 0 {
			log.Warn().Str("server", name).Str("issues", strings.Join(issues, " ")).Msg("Skipping suspicious MCP server")
			rejected[name] = true
			continue
		}
		if s.CostErr != nil {
			log.Error().Str("server", name).Err(s.CostErr).Msg("Skipping MCP server: fix its tool_costs, spend_limit or cost_unit")
			rejected[name] = true
			continue
		}
		p.mu.Lock()
		s.warnWhitespace(p.warned)
		p.mu.Unlock()
		out[name] = s
	}
	bundled := p.m.catalog.Bundled(p.cfg)
	p.mu.Lock()
	p.bundled = bundled
	p.mu.Unlock()
	for _, entry := range bundled {
		switch _, native := out[entry.Name]; {
		case rejected[entry.Name]:
			log.Warn().Str("server", entry.Name).Str("extension", entry.Extension).
				Msg("An extension's MCP server was skipped because the profile's own entry with that name was rejected")
		case native:
			// The profile's own settings win over what the extension ships
		default:
			s := parsed(renderWith(p.cfg, workspace, values(), nil), entry.Name, entryConfig(entry, ""))
			s.Extension = entry.Extension
			out[entry.Name] = s
		}
	}
	return out
}

// Settings of one server the profile has, false when it has none of that name
func (p *pool) spec(name string) (*spec, bool) {
	s, ok := p.specs()[name]
	return s, ok
}

// ask keeps the session's install consent for the servers this pool connects next.
func (p *pool) ask(consent packages.Consent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asker = consent
}

// discover starts a discovery pass of every enabled server that is not connected, unless a pass runs, and returns the pass that runs or
// ran last
func (p *pool) discover(workspace string) *discovery {
	p.mu.Lock()
	first := p.workspace == "" && workspace != ""
	p.mu.Unlock()
	if first {
		p.settle(workspace)
	}
	p.mu.Lock()
	if p.run != nil && p.run.alive() {
		run := p.run
		p.mu.Unlock()
		return run
	}
	p.mu.Unlock()
	awaiting := p.awaiting()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.run != nil && p.run.alive() {
		return p.run
	}
	run := &discovery{done: make(chan struct{})}
	if len(awaiting) == 0 {
		close(run.done)
		if p.run == nil {
			p.run = run
		}
		return p.run
	}
	p.run = run
	ctx := context.WithValue(context.Background(), passKey{}, passMark{closes: p.closes, drops: maps.Clone(p.drops)})
	if p.asker != nil {
		ctx = packages.WithConsent(ctx, p.asker)
	}
	go func() {
		defer close(run.done)
		p.connectAll(ctx, awaiting)
	}()
	return run
}

// Enabled servers of the settings with no server running, none connecting and no cooldown waiting. The first call after nothing ran takes
// every enabled server's settings up as applied. While tools.mcp.auto_reload is off a server whose settings are not the ones applied
// waits, so a server added or changed since joins no tool list until Reconnect or /reload-mcp
func (p *pool) awaiting() map[string]*spec {
	specs := p.specs()
	held := p.loan == nil && !p.cfg.GetBool(mcpconfig.AutoReload)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.applied == nil && p.loan == nil {
		p.applied = entriesOf(specs)
	}
	out := map[string]*spec{}
	for name, s := range specs {
		_, live := p.servers[name]
		if s.Enabled && !live && !p.connecting[name] && time.Now().After(p.cooldown[name]) && (!held || p.applied.holds(s)) {
			out[name] = s
		}
	}
	return out
}

// Connects the servers at most discovery_concurrency at a time, a lazy one with a fresh schema cache registered from it without a process
func (p *pool) connectAll(ctx context.Context, specs map[string]*spec) {
	limit := p.cfg.GetInt(mcpconfig.DiscoveryConcurrency)
	if limit <= 0 {
		limit = len(specs)
	}
	slots := make(chan struct{}, max(limit, 1))
	var wg sync.WaitGroup
	lazy := 0
	for _, name := range slices.Sorted(maps.Keys(specs)) {
		s := specs[name]
		if s.Lazy && p.registerCached(ctx, s) {
			lazy++
			continue
		}
		p.mu.Lock()
		if p.passed(ctx, name) {
			// The server stopped since the pass started, and the pass that starts after connects it with its settings as they read then
			p.mu.Unlock()
			continue
		}
		p.connecting[name] = true
		p.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			p.connect(ctx, s)
		}()
	}
	wg.Wait()
	if lazy > 0 {
		log.Info().Str("profile", p.profile).Int("servers", lazy).
			Msg("MCP servers registered from their schema cache without starting them")
	}
}

// Connects one server within its connect timeout, keeping a task that parked by itself so it comes back when it can. A server that connects
// runs with its settings as they read now, which are kept as applied. A server that does not start is no longer connecting, so the next
// discovery tries it again
func (p *pool) connect(ctx context.Context, s *spec) (*server, error) {
	if err := s.unreached(); err != nil {
		p.mu.Lock()
		// A pass the server stopped after holds settings read before, so its failure is none of the server's
		if !p.passed(ctx, s.Name) {
			delete(p.connecting, s.Name)
			p.failures[s.Name] = err.Error()
		}
		p.mu.Unlock()
		return nil, err
	}
	srv := newServer(p, s)
	p.mu.Lock()
	if why := p.retired(); why != "" {
		delete(p.connecting, s.Name)
		p.mu.Unlock()
		return nil, errors.New(why)
	}
	if p.loan != nil && p.loan.gone {
		delete(p.connecting, s.Name)
		p.mu.Unlock()
		return nil, errors.New("The server was not started because its sessions released it.")
	}
	if p.passed(ctx, s.Name) {
		p.mu.Unlock()
		return nil, errors.New("The server was not started because its settings changed or the servers reconnected.")
	}
	closes, drops := p.closes, p.drops[s.Name]
	old := p.servers[s.Name]
	p.servers[s.Name] = srv
	p.connecting[s.Name] = true
	delete(p.failures, s.Name)
	p.mu.Unlock()
	if old != nil {
		old.shutdown()
	}
	connectCtx, cancel := context.WithTimeout(ctx, s.ConnectTimeout+30*time.Second)
	err := srv.start(connectCtx)
	timedOut := errors.Is(connectCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	cancel()
	p.mu.Lock()
	// A close or a drop as the server started forgot that it connects, so what connects under its name now is another's
	if p.closes == closes && p.drops[s.Name] == drops {
		delete(p.connecting, s.Name)
	}
	if p.servers[s.Name] != srv {
		// The server was stopped or replaced while it started, as its settings changed or the servers reconnected, so how its start ended
		// is none of the server's own: no failure, strike or cooldown is kept for it, and nothing it ran with counts as applied
		p.mu.Unlock()
		srv.shutdown()
		log.Debug().Str("server", s.Name).Str("profile", p.profile).Msg("MCP server stopped while it connected")
		if err == nil {
			err = errors.New("The server stopped while it connected, because its settings changed or the servers reconnected.")
		}
		return nil, err
	}
	if err == nil {
		delete(p.cooldown, s.Name)
		delete(p.strikes, s.Name)
		// What the server runs with now, which a change that only touched its tools may have put in place while it started
		p.took(srv.currentSpec())
		p.mu.Unlock()
		p.touch()
		return srv, nil
	}
	if timedOut {
		err = fmt.Errorf("The server did not answer within %s.", strs.Span(s.ConnectTimeout+30*time.Second))
	}
	failure := s.unrendered(describe(err))
	p.failures[s.Name] = failure
	p.strikes[s.Name]++
	p.cooldown[s.Name] = time.Now().Add(min(30*time.Second<<(p.strikes[s.Name]-1), 600*time.Second))
	keep := !timedOut && srv.alive()
	if !keep && p.servers[s.Name] == srv {
		delete(p.servers, s.Name)
	}
	p.mu.Unlock()
	if !keep {
		srv.shutdown()
	}
	p.logFailure(s, failure)
	p.touch()
	return nil, err
}

// logFailure logs a server that failed to connect with the failure as it is stored for the server, the command of a server that runs on
// this computer, and the last lines that the server wrote to the profile's stderr log since its start
func (p *pool) logFailure(s *spec, failure string) {
	entry := log.Warn().Str("server", s.Name).Str("profile", p.profile).Str("error", failure)
	if s.Command != "" {
		entry = entry.Str("command", s.unrendered(s.Command))
	}
	entry.Msg("MCP server failed to connect" + stderrNote(s, logPath(p.dir())))
}

// stderrNote returns the last lines that the server wrote to the stderr log at path since its start, as a note that ends the log line of
// a failed connect, or an empty text when the log holds no such lines. The server writes those lines, so they go through mcp.Redact,
// and each value that a reference in the server's settings stood for shows as the reference
func stderrNote(s *spec, path string) string {
	tail := tailLog(path, s.Name, 8192, 8)
	if tail == "" {
		return ""
	}
	return "\n  child stderr tail (full log: mcp-stderr.log):\n    " + strings.ReplaceAll(s.unrendered(mcp.Redact(tail)), "\n", "\n    ")
}

// Whether the run goroutine still runs
func (s *server) alive() bool {
	select {
	case <-s.done:
		return false
	default:
		return true
	}
}

// Registers a lazy server from its schema cache without starting it, false when the cache holds nothing current for it or the server
// stopped since the pass of the context started
func (p *pool) registerCached(ctx context.Context, s *spec) bool {
	cached, utility, ok := p.cached(s)
	if !ok {
		return false
	}
	srv := newServer(p, s)
	srv.state, srv.cached, srv.cachedUtility = stateLazy, cached, utility
	p.mu.Lock()
	if p.passed(ctx, s.Name) {
		p.mu.Unlock()
		return false
	}
	p.servers[s.Name] = srv
	p.took(s)
	p.mu.Unlock()
	p.touch()
	log.Info().Str("server", s.Name).Int("tools", len(cached)).Msg("MCP server registered lazily from its schema cache")
	return true
}

// A server's tools changed: built again, and the schema cache written for its next lazy start
func (p *pool) connected(s *server) {
	p.touch()
	p.writeCache(s)
}

// Server of the name the profile runs, a lazy one started and a dormant stdio one woken first
func (p *pool) live(ctx context.Context, name string, wait time.Duration) (*server, error) {
	p.mu.Lock()
	srv := p.servers[name]
	p.mu.Unlock()
	if srv == nil {
		return nil, fmt.Errorf("MCP server '%s' is not connected", name)
	}
	state, session, _ := srv.snapshot()
	switch {
	case session != nil:
		return srv, nil
	case state == stateLazy:
		log.Info().Str("server", name).Msg("MCP server lazy start on first use")
		s := srv.currentSpec()
		started, err := p.connect(ctx, s)
		if err != nil {
			return nil, err
		}
		p.dropPhantoms(srv, started)
		return started, nil
	case state == stateRecycled:
		srv.signal()
		wait = max(wait, 15*time.Second)
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	if err := srv.wait(waitCtx); err != nil {
		return srv, err
	}
	return srv, nil
}

// Logs the cached tools a lazily started server no longer serves, dropped from its tools now it lists its own. The server chose the tool
// names, so they show through mcp.Redact
func (p *pool) dropPhantoms(lazy, live *server) {
	phantom := difference(names(lazy.cached), names(live.offered()))
	if len(phantom) > 0 {
		log.Info().Str("server", lazy.name).Str("tools", mcp.Redact(strings.Join(phantom, ", "))).
			Msg("MCP server no longer serves tools its schema cache listed, so they were dropped")
	}
}

// Stops every server of the profile and forgets them, and what was applied of their settings, so the next discovery applies the settings
// as they read then
func (p *pool) close() {
	p.mu.Lock()
	if p.loan != nil {
		p.loan.gone = true
	}
	servers := slices.Collect(maps.Values(p.servers))
	p.servers = map[string]*server{}
	// What a pass that started before connects stops here, and no connect of before counts as connecting
	p.closes++
	p.connecting = map[string]bool{}
	p.applied, p.looked = nil, nil
	stderr := p.stderr
	p.stderr = nil
	p.mu.Unlock()
	var wg sync.WaitGroup
	for _, srv := range servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			srv.shutdown()
		}()
	}
	wg.Wait()
	if stderr != nil {
		stderr.Close()
	}
	p.touch()
}

// Stops the named servers and forgets them, with what was applied of their settings, as none of them runs any more. A pass that started
// before connects none of them, and none counts as connecting until a pass that starts after takes it up
func (p *pool) drop(names ...string) {
	var wg sync.WaitGroup
	for _, name := range names {
		p.mu.Lock()
		if p.drops == nil {
			p.drops = map[string]uint64{}
		}
		p.drops[name]++
		delete(p.connecting, name)
		srv := p.servers[name]
		delete(p.servers, name)
		delete(p.failures, name)
		delete(p.cooldown, name)
		delete(p.strikes, name)
		delete(p.applied, name)
		p.mu.Unlock()
		if srv != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				srv.shutdown()
			}()
		}
	}
	wg.Wait()
	p.touch()
}

// Shared stderr log of the profile's stdio servers, written as every log of icebath is: turned over past the size the settings give,
// several processes writing it safely, its folder made with the first line
func (p *pool) stderrLog() io.Writer {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stderr == nil {
		p.stderr = logs.File(p.cfg, logPath(p.dir()))
	}
	return p.stderr
}

// Variables of the profile's commands every stdio child gets: those that carry no secret
var safeEnv = []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "LC_ALL", "TERM", "SHELL", "TMPDIR", terminal.LineageEnv}

// Windows variables launchers need, matched in any casing
var safeWindowsEnv = map[string]bool{"ALLUSERSPROFILE": true, "APPDATA": true, "COMMONPROGRAMFILES": true, "COMMONPROGRAMFILES(X86)": true,
	"COMMONPROGRAMW6432": true, "COMPUTERNAME": true, "COMSPEC": true, "HOMEDRIVE": true, "HOMEPATH": true, "LOCALAPPDATA": true, "NUMBER_OF_PROCESSORS": true,
	"OS": true, "PATHEXT": true, "PROCESSOR_ARCHITECTURE": true, "PROGRAMDATA": true, "PROGRAMFILES": true, "PROGRAMFILES(X86)": true, "PROGRAMW6432": true,
	"PUBLIC": true, "SYSTEMDRIVE": true, "SYSTEMROOT": true, "TEMP": true, "TMP": true, "USERDOMAIN": true, "USERNAME": true, "USERPROFILE": true, "WINDIR": true}

// Environment and command of a stdio child: the safe variables of the environment the profile's commands get, exported shell functions left
// out, with the server's own over them, a reference that rendered to nothing left out; npx, npm, node, uv and uvx the package manager's
// own, installed when missing and allowed, their folders first on PATH. Any other bare command found on the child's PATH, whose folder goes
// first on it
func (p *pool) launchEnv(ctx context.Context, s *spec) (map[string]string, string, error) {
	env := map[string]string{}
	for name, value := range p.m.helpers.Terminal.ChildEnv(p.cfg, nil) {
		safe := slices.Contains(safeEnv, name) || strings.HasPrefix(name, "XDG_") || runtime.GOOS == "windows" && safeWindowsEnv[strings.ToUpper(name)]
		if safe && !strings.HasPrefix(value, "()") {
			env[name] = value
		}
	}
	for name, value := range s.Env {
		if !s.Unset[name] {
			env[name] = value
		}
	}
	command := fsx.ExpandHome(s.Command)
	launcher := windowsLauncher.ReplaceAllString(command, "")
	if _, family := managedLaunchers[launcher]; family {
		executable, dirs, ok, err := p.managedLauncher(ctx, launcher)
		if err != nil {
			return nil, "", err
		}
		if ok {
			key, found := terminal.PathKey(env)
			if !found {
				key = "PATH"
			}
			env[key] = terminal.PrependMissing(env[key], dirs...)
			return env, executable, nil
		}
	}
	if !strings.ContainsAny(command, `/\`) {
		if found := lookPath(command, env); found != "" {
			command = found
		}
	}
	if dir := filepath.Dir(command); strings.ContainsRune(command, '/') || runtime.GOOS == "windows" && strings.ContainsRune(command, '\\') {
		key, ok := terminal.PathKey(env)
		if !ok {
			key = "PATH"
		}
		env[key] = terminal.PrependMissing(env[key], dir)
	}
	return env, command, nil
}

// Bare MCP launchers the package manager ships, by the package providing them
var managedLaunchers = map[string]string{"npx": packages.NPM, "npm": packages.NPM, "node": packages.NPM, "uv": packages.UV, "uvx": packages.UV}

var windowsLauncher = regexp.MustCompile(`(?i)\.(cmd|exe)$`)

// The package manager's executable of a launcher and the folders its children need first on PATH, installed under the profile's lazy install
// setting. false where the package manager has no build of it for this machine
func (p *pool) managedLauncher(ctx context.Context, command string) (string, []string, bool, error) {
	pm := p.m.helpers.Packages
	name := managedLaunchers[command]
	if missing, err := pm.Missing(name); err != nil || missing != "" {
		return "", nil, false, err
	}
	if _, err := pm.Ensure(ctx, p.cfg, name, packages.Ensuring{}); err != nil {
		return "", nil, false, err
	}
	var dirs []string
	if name == packages.UV {
		launcher, err := pm.UVLauncher(command)
		if err != nil {
			return "", nil, false, err
		}
		if launcher != "" {
			dirs = []string{filepath.Dir(launcher)}
		}
	} else {
		dirs = filepath.SplitList(pm.EnvFor([]string{packages.NPM}, map[string]string{"PATH": ""})["PATH"])
	}
	dirs = slices.DeleteFunc(dirs, func(dir string) bool { return dir == "" })
	executable := packages.Which(command, strings.Join(dirs, string(os.PathListSeparator)))
	if executable == "" {
		return "", nil, false, fmt.Errorf("The %s that icebath installs is missing from %s. Choose Check in /programs, which installs it again.", command,
			name)
	}
	return executable, dirs, true, nil
}

// Executable a bare command resolves to on the PATH of the child's environment, with the endings its PATHEXT names on Windows. Empty when
// none
func lookPath(command string, env map[string]string) string {
	key, _ := terminal.PathKey(env)
	exts := []string{""}
	if runtime.GOOS == "windows" {
		pathext := ""
		for name, value := range env {
			if strings.EqualFold(name, "PATHEXT") {
				pathext = value
			}
		}
		exts = append(exts, strings.Split(strings.ToLower(cmp.Or(pathext, ".COM;.EXE;.BAT;.CMD")), ";")...)
	}
	for _, dir := range filepath.SplitList(env[key]) {
		if dir == "" {
			dir = "."
		}
		for _, ext := range exts {
			candidate := filepath.Join(dir, command+ext)
			if fsx.Executable(candidate) {
				return candidate
			}
		}
	}
	return ""
}

// Longest the malware check may hold a stdio launch
const osvBound = 12 * time.Second

// Malware check of the package an npx, uvx or pipx launch runs, then the copy npx already cached, in the cache of the child's environment,
// in place of a resident npm exec
func (p *pool) preflight(ctx context.Context, server, command string, args []string, env map[string]string) (string, []string, error) {
	verdict := make(chan string, 1)
	go func() { verdict <- osv.Launch(ctx, p.cfg, command, args) }()
	select {
	case message := <-verdict:
		if message != "" {
			return "", nil, fmt.Errorf("The MCP server %s was not started. %s", server, message)
		}
	case <-time.After(osvBound):
		log.Warn().Str("server", server).Msg("MCP malware check timed out (network slow or unreachable), so the server starts without it")
	case <-ctx.Done():
		return "", nil, ctx.Err()
	}
	if strings.HasPrefix(strings.ToLower(filepath.Base(command)), "npx") {
		if bin, rest, ok := npxCached(env, args); ok {
			log.Debug().Str("server", server).Str("binary", bin).Msg("MCP server runs its npx cached binary directly")
			return bin, rest, nil
		}
	}
	return command, args, nil
}

// Signs requests to a remote server with OAuth, one provider per server and address
func (p *pool) provider(s *spec, opts mcp.HTTPOptions) (*mcp.Provider, error) {
	if s.OAuthErr != nil {
		return nil, s.OAuthErr
	}
	key := s.Name + "\x00" + s.URL
	p.mu.Lock()
	defer p.mu.Unlock()
	if known := p.providers[key]; known != nil {
		return known, nil
	}
	made, err := mcp.NewProvider(s.Name, s.URL, s.OAuth, p.store(s.Name), opts)
	if err != nil {
		return nil, err
	}
	p.providers[key] = made
	return made, nil
}

// OAuth state of a server on disk
func (p *pool) store(name string) *mcp.Store {
	return mcp.NewStore(filepath.Join(p.dir(), "mcp-tokens"), name)
}

// Forgets the providers of a server, after its sign in state changed on disk
func (p *pool) forgetProvider(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for key := range p.providers {
		if strings.HasPrefix(key, name+"\x00") {
			delete(p.providers, key)
		}
	}
}

// Stops following the settings and every server of every profile, those lent to sessions among them. Following ends before any pool
// closes, so no change of the settings connects a server again while the servers stop
func (m *Manager) Close() error {
	m.mu.Lock()
	m.closed = true
	pools := slices.AppendSeq(slices.Collect(maps.Values(m.pools)), maps.Values(m.lent))
	m.lent = map[string]*pool{}
	unfollow := m.unfollow
	m.mu.Unlock()
	if m.cancel != nil {
		m.cancel()
	}
	if unfollow != nil {
		unfollow()
	}
	for _, p := range pools {
		if p.unfollow != nil {
			p.unfollow()
		}
	}
	// Following wakes to find the manager closed, and returns
	m.signal()
	m.watching.Wait()
	for _, p := range pools {
		p.close()
	}
	m.retiring.Wait()
	return nil
}

// Stops following the settings of a profile being deleted, and its servers
func (m *Manager) Delete(profile string) error {
	m.mu.Lock()
	p := m.pools[profile]
	delete(m.pools, profile)
	var lent []*pool
	for key, held := range m.lent {
		if held.profile == profile {
			lent = append(lent, held)
			delete(m.lent, key)
		}
	}
	m.mu.Unlock()
	if p != nil {
		if p.unfollow != nil {
			p.unfollow()
		}
		p.close()
	}
	for _, held := range lent {
		held.close()
	}
	return nil
}

// Stops the servers of a profile before its folder moves to a new name, where they start again as they are next used
func (m *Manager) Stop(profile string) error {
	return m.Delete(profile)
}
