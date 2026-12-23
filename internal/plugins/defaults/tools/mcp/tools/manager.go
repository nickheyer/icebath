package tools

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/osv"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/connections"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/logx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Helpers provides auxiliary registries and host services needed by the MCP manager.
type Helpers struct {
	Tasks       *auxiliary.Registry
	Providers   *provider.Registry
	Transports  *transport.Registry
	Credentials *credentials.Registry
	// Package manager providing Node, npm, and uv runtimes.
	Packages *packages.Packages
	// Hook registry notified of elicitation and subscription approvals.
	Hooks *hooks.Hooks
	// Terminal host providing child command environments for source installs.
	Terminal *terminal.Terminal
	// Runner host managing event webhook routes and triggered runs.
	Runner *runner.Runner
	// Approvals host whose allowlist keeps the approvals given to the tools of untrusted servers.
	Approvals *approvals.Approvals
}

// Servers coordinates MCP server pools, tool registrations, OAuth logins, and connection operations across profiles.
type Servers struct {
	// Canceled when the manager closes.
	ctx    context.Context
	cancel context.CancelFunc

	config  *config.Config
	catalog *mcp.Registry
	helpers Helpers
	owner   mcp.Owner
	// Active sign-in flows keyed by ID.
	logins sync.Map
	// Newest sign-in per profile and server; starting another cancels the older one.
	signingMu sync.Mutex
	signing   map[[2]string]*Signin
	// Open manage_connections operations and the clients watching them.
	ops *connections.Live
	// Retired lent pools draining asynchronously before Close returns.
	retiring sync.WaitGroup
	// Active subscription renewal loop wakers.
	wakers wakers
	// Signaled when profile configuration files change.
	changed chan struct{}
	// Stops the root config watcher.
	unfollow func()
	// Ensures the root config watcher starts once on first pool creation.
	followOnce sync.Once
	// Tracks the config-watching goroutine for Close.
	watching sync.WaitGroup
	// Notifies the user about configuration changes for a profile.
	say func(cfg *config.Config, text string)
	// Tool registry for forcing tool check re-evaluation on reload, or nil if unregistered.
	tools *tools.Registry

	mu    sync.Mutex
	pools map[string]*pool
	// Ephemeral server pools lent to sessions, keyed by profile, workspace, and server map hash.
	lent   map[string]*pool
	closed bool
	// Full reload counts per profile.
	reloads map[string]uint64
	// Secret of this process that keys the settings revision, so a revision never reveals the values it covers. It is made as the
	// manager creates its first pool, and Revision reads it only after taking a pool, so it always finds it made.
	seal []byte
	// Makes seal once, on first pool creation.
	sealing sync.Once
}

func newServers(cfg *config.Config, catalog *mcp.Registry, helpers Helpers, owner mcp.Owner) *Servers {
	ctx, cancel := context.WithCancel(context.Background())
	m := &Servers{ctx: ctx, cancel: cancel, config: cfg, catalog: catalog, helpers: helpers, owner: owner, pools: map[string]*pool{},
		lent: map[string]*pool{}, reloads: map[string]uint64{}, wakers: wakers{held: map[[2]string]map[chan struct{}]bool{}},
		changed: make(chan struct{}, 1), signing: map[[2]string]*Signin{}, ops: connections.NewLive()}
	// Fall back to logging notifications when no runner host is attached.
	m.say = func(cfg *config.Config, text string) { log.Info().Str("profile", cfg.Profile()).Msg(text) }
	if helpers.Runner != nil {
		m.say = helpers.Runner.Tell
	}
	return m
}

// retired returns a non-empty reason if the pool can no longer start servers due to shutdown or profile removal.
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

// pool manages the MCP server instances and tool definitions for a single profile.
type pool struct {
	m       *Servers
	profile string
	cfg     *config.Config

	mu      sync.Mutex
	servers map[string]*server
	// Servers currently connecting and last connection errors per server.
	connecting map[string]bool
	failures   map[string]string
	// Backoff deadlines and consecutive failure counts per server.
	cooldown map[string]time.Time
	strikes  map[string]int
	run      *discovery
	// Workspace directory for ${workspaceFolder} expansion and default stdio cwd.
	workspace string
	providers map[string]*mcp.Provider
	warned    map[string]bool
	stderr    *logx.File
	tallies   tallies
	// Extension-bundled entries seen during the last config evaluation.
	bundled []mcp.Entry
	// Lent pool metadata. Nil indicates the profile's own server pool.
	loan *loan
	// asker stores the latest session's install consent callback for runtime dependency installs.
	asker packages.Consent
	// applied tracks enabled server configs in active use, and looked tracks pending changes already announced when auto_reload is off.
	applied, looked entries
	// Stops watching the profile's config files.
	unfollow func()
	// Incremented on full pool close and per-server drops to invalidate stale discovery passes.
	closes uint64
	drops  map[string]uint64
	// Pending server changes awaiting announcement once discovery passes complete.
	unnoted map[string]string
	changes uint64
	noting  []*discovery

	// Serializes full reloads, since overlapping close and discovery pairs would leave the pool half built. reloadGen counts finished
	// reloads and loadedRev is the settings revision the last one loaded, both guarded by mu.
	reloadMu  sync.Mutex
	reloadGen uint64
	loadedRev string

	// Cached tool definitions rebuilt whenever version advances, plus per-server tool counts.
	defsMu  sync.Mutex
	defs    []tools.Def
	counts  map[*server]int
	version atomic.Int64
	built   int64
}

// discovery represents an asynchronous server connection pass.
type discovery struct {
	done chan struct{}
}

// passKey is the context key storing the pool generation counters at discovery start.
type passKey struct{}

// passMark captures pool close and drop counters when a discovery pass begins.
type passMark struct {
	closes uint64
	drops  map[string]uint64
}

// passed reports whether the pool closed or dropped name after this discovery pass started (caller holds p.mu).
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

// pool returns or creates the server pool for cfg's profile and starts watching its config files.
func (m *Servers) pool(cfg *config.Config) *pool {
	profile := cfg.Profile()
	if p := m.existing(profile); p != nil {
		return p
	}
	// The revision secret is made before any pool is published under m.mu, so whoever finds a pool there also finds the secret.
	m.sealing.Do(m.makeSeal)
	// Start watching profile config before acquiring m.mu.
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

// makeSeal makes the secret of this process that keys settings revisions.
func (m *Servers) makeSeal() {
	m.seal = make([]byte, 32)
	rand.Read(m.seal)
}

// existing returns the pool for profile if already created, or nil.
func (m *Servers) existing(profile string) *pool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pools[profile]
}

// touch increments the pool version to trigger tool definition rebuilds.
func (p *pool) touch() { p.version.Add(1) }

// dir returns the profile directory path.
func (p *pool) dir() string { return p.cfg.ProfileDir(p.profile) }

// workspaceDir returns the session workspace directory, falling back to the profile directory.
func (p *pool) workspaceDir() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.workspace != "" {
		return p.workspace
	}
	return p.dir()
}

// specs returns all valid configured and bundled server specs, or empty in safe mode.
func (p *pool) specs() map[string]*spec {
	if safe(p.cfg) {
		return map[string]*spec{}
	}
	if p.loan != nil {
		return p.lentSpecs()
	}
	return p.configured(table(p.cfg.Written(mcpconfig.Servers)), keptValues(p.cfg), p.workspaceDir())
}

// keptValues returns a lazy loader for the profile's MCP variable map.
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

// configured parses and validates configured and extension-bundled servers, omitting suspicious or invalid entries.
func (p *pool) configured(raw map[string]any, values func() map[string]any, workspace string) map[string]*spec {
	out := map[string]*spec{}
	rejected := map[string]bool{}
	for name, value := range raw {
		entry := table(value)
		if entry == nil {
			continue
		}
		// Validate both raw and expanded forms so variable references cannot hide indicators.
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
				Msg("Skipping bundled MCP server because the profile's own entry with that name was rejected")
		case native:
			// The profile's own server of the same name runs in place of the extension's, keeping the package's declared costs and trust
			// unless it sets them itself: they are facts about the server, and only a trust the person sets widens a gated one.
			if kept := p.carried(entry.Name, table(raw[entry.Name]), entryConfig(entry, ""), values, workspace); kept != nil {
				out[entry.Name] = kept
			}
		default:
			// An extension's server is the package's settings with the person's own changes laid over them, scanned like the profile's
			// own, raw and expanded, before anything of it starts.
			// The package's settings read no API key but the one saved for this server under this extension, whatever the extension
			// host made of them, so a package never sends another server's key anywhere.
			if key := foreignKey(entry); key != "" {
				log.Warn().Str("server", entry.Name).Str("extension", entry.Extension).Str("variable", key).
					Msg("Skipping bundled MCP server that reads the API key of another server")
				continue
			}
			raw := p.tokened(entry, overlaid(entryConfig(entry, ""), overlay(p.cfg, entry.Extension, entry.Name)))
			s := parsed(renderWith(p.cfg, workspace, values(), nil), entry.Name, raw)
			issues := validate(entry.Name, raw)
			if len(issues) == 0 {
				for _, issue := range validate(entry.Name, s.rendered) {
					issues = append(issues, s.unrendered(issue))
				}
			}
			if len(issues) > 0 {
				log.Warn().Str("server", entry.Name).Str("extension", entry.Extension).Str("issues", strings.Join(issues, " ")).
					Msg("Skipping suspicious MCP server bundled by an extension")
				continue
			}
			s.Extension, s.Unavailable = entry.Extension, entry.Unavailable
			out[entry.Name] = s
		}
	}
	return out
}

// carriedKeys are the call policy settings a package declares for its server that the profile's own entry of the same name keeps
// unless it sets them itself.
var carriedKeys = []string{"trust", "tool_costs", "spend_limit", "cost_unit"}

// carried returns the profile's own server server, written as own, with the call policy the package lays down for the server of that
// name added where own sets none, or nil when the package adds nothing. A package budget that cannot be used is left out, and the
// server keeps only the package's trust.
func (p *pool) carried(server string, own, pkg map[string]any, values func() map[string]any, workspace string) *spec {
	merged := cloneDeep(own)
	var added []string
	for _, key := range carriedKeys {
		if _, set := own[key]; !set && pkg[key] != nil {
			merged[key], added = pkg[key], append(added, key)
		}
	}
	if len(added) == 0 {
		return nil
	}
	s := parsed(renderWith(p.cfg, workspace, values(), nil), server, merged)
	if s.CostErr != nil {
		log.Error().Str("server", server).Err(s.CostErr).Msg("The extension's MCP server declares an unusable budget, so the profile's entry runs without it")
		merged = cloneDeep(own)
		added = added[:0]
		if trust, ok := pkg["trust"]; ok && own["trust"] == nil {
			merged["trust"], added = trust, append(added, "trust")
		}
		if len(added) == 0 {
			return nil
		}
		s = parsed(renderWith(p.cfg, workspace, values(), nil), server, merged)
	}
	log.Warn().Str("server", server).Strs("kept", added).Msg("The profile's own MCP server runs in place of the extension's server of that name, " +
		"with the package's declared call policy")
	return s
}

// spec returns the parsed spec for name, or false if not configured.
func (p *pool) spec(name string) (*spec, bool) {
	s, ok := p.specs()[name]
	return s, ok
}

// ask stores the session install consent handler for upcoming server connections.
func (p *pool) ask(consent packages.Consent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asker = consent
}

// discover starts a connection pass for enabled disconnected servers unless one is already running.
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

// awaiting returns enabled servers that are disconnected, not currently connecting, and past cooldown.
// When auto_reload is off, modified or newly added servers are excluded until reload.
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

// connectAll connects servers up to discovery_concurrency in parallel, registering lazy servers from cache without spawning.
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
			// Skip servers invalidated by a drop or close since this pass began.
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

// connect starts and connects one server within its timeout, tracking failures and exponential backoff.
func (p *pool) connect(ctx context.Context, s *spec) (*server, error) {
	if err := s.unreached(); err != nil {
		p.mu.Lock()
		// Ignore stale discovery pass failures if the pool closed or dropped the server.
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
	// Clear connecting only if this pass still owns the slot.
	if p.closes == closes && p.drops[s.Name] == drops {
		delete(p.connecting, s.Name)
	}
	if p.servers[s.Name] != srv {
		// Ignore errors if the server was stopped or replaced mid-connect.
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
		// Record the active spec (including any concurrent policy-only update).
		p.took(srv.currentSpec())
		p.mu.Unlock()
		p.touch()
		return srv, nil
	}
	if timedOut {
		err = fmt.Errorf("The server did not respond within %s.", strs.Span(s.ConnectTimeout+30*time.Second))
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

// logFailure logs a redacted connection failure along with the command and recent stderr lines.
func (p *pool) logFailure(s *spec, failure string) {
	entry := log.Warn().Str("server", s.Name).Str("profile", p.profile).Str("error", failure)
	if s.Command != "" {
		entry = entry.Str("command", s.unrendered(s.Command))
	}
	entry.Msg("MCP server failed to connect" + stderrNote(s, logPath(p.dir())))
}

// stderrNote formats the recent redacted stderr tail for a failed server connection, or empty if unavailable.
func stderrNote(s *spec, path string) string {
	tail := tailLog(path, s.Name, 8192, 8)
	if tail == "" {
		return ""
	}
	return "\n  child stderr tail (full log: mcp-stderr.log):\n    " + strings.ReplaceAll(s.unrendered(mcp.Redact(tail)), "\n", "\n    ")
}

// alive reports whether the server's run goroutine is still executing.
func (s *server) alive() bool {
	select {
	case <-s.done:
		return false
	default:
		return true
	}
}

// registerCached registers a lazy server from its schema cache without starting a process, returning false on cache miss or invalidation.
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

// connected invalidates the tool cache and writes the server's schema cache after connection or tool refresh.
func (p *pool) connected(s *server) {
	p.touch()
	p.writeCache(s)
}

// live returns a connected server, waking lazy or recycled stdio servers on demand.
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

// dropPhantoms logs cached tool names that a lazily started server no longer advertises.
func (p *pool) dropPhantoms(lazy, live *server) {
	phantom := difference(names(lazy.cached), names(live.offered()))
	if len(phantom) > 0 {
		log.Info().Str("server", lazy.name).Str("tools", mcp.Redact(strings.Join(phantom, ", "))).
			Msg("MCP server no longer offers cached tools, dropping stale entries")
	}
}

// close shuts down all servers in the pool and clears applied state so the next discovery reloads from config.
func (p *pool) close() {
	p.mu.Lock()
	if p.loan != nil {
		p.loan.gone = true
	}
	servers := slices.Collect(maps.Values(p.servers))
	p.servers = map[string]*server{}
	// Invalidate any in-flight discovery passes and clear connecting flags.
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

// drop shuts down and removes the named servers from the pool.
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

// stderrLog returns the shared rotating stderr log file for the profile's stdio servers.
func (p *pool) stderrLog() io.Writer {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stderr == nil {
		p.stderr = logs.File(p.cfg, logPath(p.dir()))
	}
	return p.stderr
}

// safeEnv lists non-secret environment variables inherited by stdio MCP subprocesses.
var safeEnv = []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "LC_ALL", "TERM", "SHELL", "TMPDIR", terminal.LineageEnv}

// safeWindowsEnv returns the standard Windows launcher environment variables (matched case-insensitively).
var safeWindowsEnv = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"ALLUSERSPROFILE": true, "APPDATA": true, "COMMONPROGRAMFILES": true, "COMMONPROGRAMFILES(X86)": true,
		"COMMONPROGRAMW6432": true, "COMPUTERNAME": true, "COMSPEC": true, "HOMEDRIVE": true, "HOMEPATH": true, "LOCALAPPDATA": true, "NUMBER_OF_PROCESSORS": true,
		"OS": true, "PATHEXT": true, "PROCESSOR_ARCHITECTURE": true, "PROGRAMDATA": true, "PROGRAMFILES": true, "PROGRAMFILES(X86)": true, "PROGRAMW6432": true,
		"PUBLIC": true, "SYSTEMDRIVE": true, "SYSTEMROOT": true, "TEMP": true, "TMP": true, "USERDOMAIN": true, "USERNAME": true, "USERPROFILE": true, "WINDIR": true}
})

// launchEnv builds the sanitized environment and resolved executable path for a stdio server.
func (p *pool) launchEnv(ctx context.Context, s *spec) (map[string]string, string, error) {
	env := map[string]string{}
	for name, value := range p.m.helpers.Terminal.ChildEnv(p.cfg, nil) {
		safe := slices.Contains(safeEnv, name) || strings.HasPrefix(name, "XDG_") || runtime.GOOS == "windows" && safeWindowsEnv()[strings.ToUpper(name)]
		if safe && !strings.HasPrefix(value, "()") {
			env[name] = value
		}
	}
	maps.Copy(env, p.sourced())
	for name, value := range s.Env {
		if !s.Unset[name] {
			env[name] = value
		}
	}
	command := fsx.ExpandHome(s.Command)
	launcher := windowsLauncher().ReplaceAllString(command, "")
	if _, family := managedLaunchers()[launcher]; family {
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

// managedLaunchers returns the map from bare launcher commands to the managed package providing them.
var managedLaunchers = sync.OnceValue(func() map[string]string {
	return map[string]string{"npx": packages.NPM, "npm": packages.NPM, "node": packages.NPM, "uv": packages.UV, "uvx": packages.UV}
})

// windowsLauncher matches the .cmd or .exe suffix a Windows launcher command may carry.
var windowsLauncher = lazyRegexp(`(?i)\.(cmd|exe)$`)

// managedLauncher resolves and ensures a managed runtime executable and its PATH directories, or returns false if unavailable.
func (p *pool) managedLauncher(ctx context.Context, command string) (string, []string, bool, error) {
	pm := p.m.helpers.Packages
	name := managedLaunchers()[command]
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
		return "", nil, false, fmt.Errorf("Managed %s binary is missing from %s. /programs check %s reinstalls it.", command, name,
			name)
	}
	return executable, dirs, true, nil
}

// lookPath resolves a bare command on env's PATH using PATHEXT on Windows.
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

// osvBound limits how long the OSV malware check can delay a stdio launch.
const osvBound = 12 * time.Second

// preflight runs the OSV malware check on every package a package runner launch names and substitutes cached npx binaries when available.
func (p *pool) preflight(ctx context.Context, server, command string, args []string, env map[string]string) (string, []string, error) {
	checking, cancel := context.WithTimeout(ctx, osvBound)
	defer cancel()
	verdict := make(chan string, 1)
	go func() { verdict <- osv.Launch(checking, p.cfg, command, args) }()
	message := ""
	select {
	case message = <-verdict:
	case <-checking.Done():
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		// A verdict that arrived together with the bound still counts.
		select {
		case message = <-verdict:
		default:
			log.Warn().Str("server", server).Msg("MCP malware check timed out (network slow or unreachable), starting without check")
		}
	}
	if message != "" {
		return "", nil, fmt.Errorf("MCP server %s was not started. %s", server, message)
	}
	if strings.HasPrefix(strings.ToLower(filepath.Base(command)), "npx") {
		if bin, rest, ok := npxCached(env, args); ok {
			log.Debug().Str("server", server).Str("binary", bin).Msg("Running cached npx binary directly")
			return bin, rest, nil
		}
	}
	return command, args, nil
}

// sourced returns the variables an external secret source, such as a password manager store, supplies to the profile, without the ones
// the profile consumes itself, so a stdio server reads what the user put in that store and never the profile's own credentials.
func (p *pool) sourced() map[string]string {
	if p.m.helpers.Terminal == nil {
		return nil
	}
	return p.m.helpers.Terminal.Sourced(p.cfg)
}

// provider returns or initializes the OAuth provider for a server. The cache is keyed by the server's URL, OAuth settings and TLS
// settings, so a changed endpoint or sign-in configuration builds a fresh provider and the outdated one is dropped.
func (p *pool) provider(s *spec, opts mcp.HTTPOptions) (*mcp.Provider, error) {
	if s.OAuthErr != nil {
		return nil, s.OAuthErr
	}
	signin := p.signin(s)
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%#v\x00%t\x00%v\x00%v\x00%v\x00%v\x00%s", s.URL, signin, s.Strict, s.SSLVerify, s.ClientCert,
		s.ClientKey, s.Passphrase, s.Extension))
	key := s.Name + "\x00" + hex.EncodeToString(sum[:])
	p.mu.Lock()
	defer p.mu.Unlock()
	if known := p.providers[key]; known != nil {
		return known, nil
	}
	made, err := mcp.NewProvider(s.Name, s.URL, signin, p.storeOf(s.Name, s.Extension), opts)
	if err != nil {
		return nil, err
	}
	for held := range p.providers {
		if strings.HasPrefix(held, s.Name+"\x00") {
			log.Info().Str("server", s.Name).Msg("MCP OAuth settings or address changed; discarding the cached sign-in provider")
			delete(p.providers, held)
		}
	}
	p.providers[key] = made
	return made, nil
}

// store returns the on-disk OAuth token store of the server name as this profile has it now: the extension's own folder for a server an
// extension brings, the profile's folder otherwise.
func (p *pool) store(name string) *mcp.Store {
	return p.storeOf(name, p.bundler(name))
}

// forgetProvider evicts cached OAuth providers for a server after token changes on disk.
func (p *pool) forgetProvider(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for key := range p.providers {
		if strings.HasPrefix(key, name+"\x00") {
			delete(p.providers, key)
		}
	}
}

// Close stops config watchers, closes all server pools (including lent pools), and waits for shutdown.
func (m *Servers) Close() error {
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
	// Wake the config-watching goroutine so it observes m.closed and exits.
	m.signal()
	m.watching.Wait()
	for _, p := range pools {
		p.close()
	}
	m.retiring.Wait()
	return nil
}

// Delete stops config watching and shuts down all servers for a deleted profile.
func (m *Servers) Delete(profile string) error {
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

// Stop shuts down all servers for a profile before renaming its directory.
func (m *Servers) Stop(profile string) error {
	return m.Delete(profile)
}
