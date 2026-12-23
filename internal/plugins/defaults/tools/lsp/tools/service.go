package tools

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Timeouts and shutdown budgets for service.
const (
	// Maximum extra time for an edit check to install and start a server.
	spawnCeiling = 60 * time.Second
	// Maximum time release waits for in-flight spawns.
	releaseWait = 10 * time.Second
	// Maximum time for bulk client shutdown.
	shutdownWait = 10 * time.Second
	// Maximum time to shut down a broken client.
	brokenShutdown = time.Second
)

// key identifies a server and workspace root (empty root for shared multi-root servers).
type key struct{ server, root string }

// failure records a server/root backoff window.
type failure struct {
	until   time.Time
	forever bool
}

// spawning tracks an in-progress client startup so concurrent checks can wait on it.
type spawning struct {
	done   chan struct{}
	client *client
}

// decline caches a native checker's fallback decision and the file stamps it inspected.
type decline struct {
	answer bool
	seen   []stamp
}

// holds reports whether all inspected file stamps are still valid.
func (d decline) holds() bool {
	for _, s := range d.seen {
		if !s.holds() {
			return false
		}
	}
	return true
}

// service manages active LSP clients and diagnostic checks for a single profile.
type service struct {
	m        *Servers
	cfg      *config.Config
	settings settings
	customs  []*server
	ctx      context.Context
	stop     context.CancelFunc
	// Tracks background service goroutines.
	work sync.WaitGroup

	mu sync.Mutex
	// True while the idle reaper goroutine is active.
	reaping   bool
	clients   map[key]*client
	broken    map[key]failure
	spawns    map[key]*spawning
	used      map[key]time.Time
	untrusted map[key]bool
	// Git worktrees active in profile sessions (implicitly trusted).
	working map[string]bool
	checks  *checks
	// Cached fallback verdicts from native checkers keyed by server and root.
	verdicts map[key]decline
}

func newService(m *Servers, cfg *config.Config, s settings) *service {
	ctx, stop := context.WithCancel(m.ctx)
	sv := &service{m: m, cfg: cfg, settings: s, customs: m.customs(s.entries), ctx: ctx, stop: stop, clients: map[key]*client{},
		broken: map[key]failure{}, spawns: map[key]*spawning{}, used: map[key]time.Time{}, untrusted: map[key]bool{}, working: map[string]bool{},
		checks: newChecks(), verdicts: map[key]decline{}}
	if _, ok := tools.TrustedFolders(cfg); !ok {
		m.logf(zerolog.WarnLevel, "Trusted in /tools must be a list of folders (for example ~/code/my-app). Falling back to active session workspaces only.")
	}
	if s.excludeInvalid {
		m.logf(zerolog.WarnLevel, "Skipped in /lsp must be a list of folder patterns (for example ~/big-monorepo or /srv/*/vendor). LSP checking is disabled until fixed.")
	}
	return sv
}

// pinned reports whether the server has an explicit command configured.
func (s *service) pinned(srv *server) bool { return len(s.settings.commands[srv.id]) > 0 }

// candidates returns enabled servers for path ordered by preference (custom, pinned built-in, then other built-in).
func (s *service) candidates(path string) []*server {
	builtin := matching(path, builtins())
	slices.SortStableFunc(builtin, func(a, b *server) int {
		switch pa, pb := s.pinned(a), s.pinned(b); {
		case pa && !pb:
			return -1
		case pb && !pa:
			return 1
		}
		return 0
	})
	return slices.DeleteFunc(append(matching(path, s.customs), builtin...), func(srv *server) bool {
		return s.settings.disabled[srv.id] || srv.defersTo != "" && s.settings.disabled[srv.defersTo]
	})
}

// declined reports whether a native checker defers path's project to its fallback server.
func (s *service) declined(srv *server, path string) bool {
	if srv.declines == nil || s.pinned(srv) {
		return false
	}
	ws, ok := s.workspace(path)
	if !ok {
		return false
	}
	root := srv.root(path, ws)
	if root == "" {
		root = ws
	}
	return s.judged(srv, root)
}

// judged evaluates and caches a native checker's fallback decision for root.
func (s *service) judged(srv *server, root string) bool {
	k := key{srv.id, root}
	s.mu.Lock()
	kept, ok := s.verdicts[k]
	s.mu.Unlock()
	if ok && kept.holds() {
		return kept.answer
	}
	answer, seen := srv.declines(root)
	s.mu.Lock()
	s.verdicts[k] = decline{answer: answer, seen: seen}
	s.mu.Unlock()
	return answer
}

// serverFor picks the first non-declining, non-broken candidate server for path, or the last candidate if all are broken.
func (s *service) serverFor(path string) *server {
	candidates := slices.DeleteFunc(s.candidates(path), func(srv *server) bool { return s.declined(srv, path) })
	if len(candidates) == 0 {
		return nil
	}
	for _, srv := range candidates[:len(candidates)-1] {
		if k, ok := s.brokenKey(srv, path); !ok || !s.isBroken(k) {
			return srv
		}
	}
	return candidates[len(candidates)-1]
}

// handles reports whether any custom or built-in server handles extension.
func (s *service) handles(extension string) bool {
	extension = strings.ToLower(extension)
	for _, srv := range s.customs {
		if slices.Contains(srv.extensions, extension) {
			return true
		}
	}
	return builtinHandles(extension)
}

// workspace returns the enclosing worktree root for path, preferring active session worktrees.
func (s *service) workspace(path string) (string, bool) {
	s.mu.Lock()
	working := slices.Sorted(maps.Keys(s.working))
	s.mu.Unlock()
	slices.SortStableFunc(working, func(a, b string) int { return len(a) - len(b) })
	for _, root := range working {
		if tools.Inside(path, root) {
			return root, true
		}
	}
	if root := tools.Worktree(path); root != "" {
		return root, true
	}
	return "", false
}

// brokenKey returns the failure-tracking key for srv and path.
func (s *service) brokenKey(srv *server, path string) (key, bool) {
	ws, ok := s.workspace(path)
	if !ok {
		return key{}, false
	}
	root := ws
	if r := srv.root(path, ws); r != "" {
		root = r
	}
	return key{srv.id, root}, true
}

// note records dir's Git worktree as trusted for active profile sessions.
func (s *service) note(dir string) {
	if dir == "" {
		return
	}
	root := tools.Worktree(dir)
	if root == "" {
		return
	}
	s.mu.Lock()
	s.working[root] = true
	s.mu.Unlock()
}

// trusted reports whether root is trusted via config or an active session worktree.
func (s *service) trusted(root string) bool {
	s.mu.Lock()
	working := slices.Collect(maps.Keys(s.working))
	s.mu.Unlock()
	return tools.Trusted(s.cfg, root, working...)
}

// enabledFor reports whether LSP diagnostics are active and permitted for path.
func (s *service) enabledFor(path string) bool {
	if !s.settings.enabled {
		return false
	}
	srv := s.serverFor(path)
	if srv == nil || s.settings.disabled[srv.id] {
		return false
	}
	k, ok := s.brokenKey(srv, path)
	if !ok {
		return false
	}
	if s.excluded(k.root) {
		s.m.logExcluded(srv.id, k.root, path, s.settings.excludeInvalid)
		return false
	}
	if s.untrustedDenied(srv, k.root, path, s.trusted(k.root)) {
		return false
	}
	if s.isBroken(k) {
		retryIn, retries := s.retryIn(k)
		s.m.logSkippedBroken(srv.id, k.root, path, retryIn, retries)
		return false
	}
	return true
}

// liveKey returns the client map key for srv and root. Caller must hold s.mu.
func (s *service) liveKey(srv *server, root string, trusted bool) key {
	own := key{srv.id, root}
	if _, ok := s.clients[own]; ok {
		return own
	}
	if _, ok := s.spawns[own]; ok {
		return own
	}
	if srv.multiRoot && trusted {
		return key{srv.id, ""}
	}
	return own
}

// untrustedDenied blocks untrusted-unsafe servers in untrusted roots and logs once.
func (s *service) untrustedDenied(srv *server, root, path string, trusted bool) bool {
	if trusted || slices.Contains(untrustedSafe, srv.id) {
		return false
	}
	s.mu.Lock()
	s.untrusted[key{srv.id, root}] = true
	s.mu.Unlock()
	s.m.logUntrusted(srv.id, root, path)
	return true
}

// excluded reports whether root matches an exclude pattern or the exclude config is invalid.
func (s *service) excluded(root string) bool {
	if s.settings.excludeInvalid {
		return true
	}
	sep := string(filepath.Separator)
	for _, pattern := range s.settings.excludes {
		if tools.Glob(root, pattern) || tools.Glob(root, strings.TrimRight(pattern, sep)+sep+"*") {
			return true
		}
	}
	return false
}

// isBroken reports whether key is in backoff, clearing expired backoff entries.
func (s *service) isBroken(k key) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.broken[k]
	if !ok {
		return false
	}
	if !f.forever && !time.Now().Before(f.until) {
		delete(s.broken, k)
		return false
	}
	return true
}

func (s *service) retryIn(k key) (float64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.broken[k]
	if !ok || f.forever {
		return 0, false
	}
	return max(0, time.Until(f.until).Seconds()), true
}

func (s *service) markBroken(k key) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settings.retry > 0 {
		s.broken[k] = failure{until: time.Now().Add(s.settings.retry)}
	} else {
		s.broken[k] = failure{forever: true}
	}
}

// budget returns the wait timeout for path, using warmup if the server is not yet running.
func (s *service) budget(path string) time.Duration {
	wait := s.settings.wait
	if s.settings.warmup <= wait {
		return wait
	}
	srv := s.serverFor(path)
	if srv == nil {
		return wait
	}
	k, ok := s.brokenKey(srv, path)
	if !ok {
		return wait
	}
	trusted := s.trusted(k.root)
	s.mu.Lock()
	c := s.clients[s.liveKey(srv, k.root, trusted)]
	s.mu.Unlock()
	if c != nil && c.running() {
		return wait
	}
	return s.settings.warmup
}

// breakFor marks srv and path's root as broken and shuts down its client.
func (s *service) breakFor(path string, srv *server, cause error) {
	if srv == nil {
		srv = s.serverFor(path)
	}
	if srv == nil {
		return
	}
	k, ok := s.brokenKey(srv, path)
	if !ok {
		return
	}
	already := s.isBroken(k)
	s.markBroken(k)
	trusted := s.trusted(k.root)
	s.mu.Lock()
	live := s.liveKey(srv, k.root, trusted)
	c := s.clients[live]
	delete(s.clients, live)
	delete(s.used, live)
	s.mu.Unlock()
	if !already {
		s.m.logSpawnFailed(k.server, k.root, cause)
	}
	if c != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), brokenShutdown)
		defer cancel()
		if err := c.shutdown(ctx); err != nil {
			s.m.logf(zerolog.DebugLevel, "shutdown of broken LSP client failed")
		}
	}
}

// client returns a running client for path, trying fallback candidates if earlier servers fail.
func (s *service) client(ctx context.Context, path string, srv *server) (*client, *server, error) {
	tried := map[*server]bool{}
	for {
		tried[srv] = true
		c, err := s.spawnFor(ctx, path, srv)
		if err != nil || c != nil {
			return c, srv, err
		}
		next := s.serverFor(path)
		if next == nil || tried[next] {
			return nil, srv, nil
		}
		srv = next
	}
}

// spawnFor returns or starts a client for srv and path's root, coalescing concurrent spawns.
func (s *service) spawnFor(ctx context.Context, path string, srv *server) (*client, error) {
	if srv == nil {
		return nil, nil
	}
	if s.settings.disabled[srv.id] {
		s.m.logDisabled(srv.id, path, "disabled in config")
		return nil, nil
	}
	ws, ok := s.workspace(path)
	if !ok {
		s.m.logNoRoot(srv.id, path)
		return nil, nil
	}
	root := srv.root(path, ws)
	if root == "" {
		s.m.logDisabled(srv.id, path, "exclude marker hit (server gated off)")
		return nil, nil
	}
	// Re-check exclusions against the server-resolved root.
	if s.excluded(root) {
		s.m.logExcluded(srv.id, root, path, s.settings.excludeInvalid)
		return nil, nil
	}
	trusted := s.trusted(root)
	if s.untrustedDenied(srv, root, path, trusted) || s.isBroken(key{srv.id, root}) {
		return nil, nil
	}
	s.mu.Lock()
	k := s.liveKey(srv, root, trusted)
	c := s.clients[k]
	var spawn *spawning
	owner := false
	if c != nil && c.running() {
		s.used[k] = time.Now()
	} else {
		c = nil
		if spawn = s.spawns[k]; spawn == nil {
			spawn, owner = &spawning{done: make(chan struct{})}, true
			s.spawns[k] = spawn
		}
	}
	s.mu.Unlock()
	if c != nil {
		s.m.logActive(srv.id, root)
		return s.attach(ctx, srv, c, root)
	}
	if !owner {
		select {
		case <-spawn.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if spawn.client == nil {
			return nil, nil
		}
		return s.attach(ctx, srv, spawn.client, root)
	}
	defer func() {
		s.mu.Lock()
		delete(s.spawns, k)
		s.mu.Unlock()
		close(spawn.done)
	}()
	c, err := s.start(ctx, srv, root, k.root == "" || trusted)
	if err != nil {
		return nil, err
	}
	if c == nil {
		s.markBroken(key{srv.id, root})
		return nil, nil
	}
	s.mu.Lock()
	s.clients[k] = c
	s.used[k] = time.Now()
	// Start the idle reaper when the first client is registered.
	if !s.reaping && s.settings.enabled && s.settings.idle > 0 && s.ctx.Err() == nil {
		s.reaping = true
		s.work.Add(1)
		go s.reaper()
	}
	s.mu.Unlock()
	s.m.logActive(srv.id, root)
	spawn.client = c
	return c, nil
}

// attach adds root as a workspace folder on a multi-root client.
func (s *service) attach(ctx context.Context, srv *server, c *client, root string) (*client, error) {
	if srv.multiRoot {
		if err := c.addFolder(ctx, root); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// start builds the spawn spec, starts a client, and logs on unavailability or spawn failure.
func (s *service) start(ctx context.Context, srv *server, root string, trusted bool) (*client, error) {
	sp, err := srv.spawn(&build{s: s, root: root, trusted: trusted})
	if err != nil {
		return nil, err
	}
	if sp == nil {
		s.m.logUnavailable(srv.id)
		return nil, nil
	}
	c := newClient(s.m, s.cfg, launch{server: srv.id, root: root, command: sp.command, env: sp.env, node: sp.node, init: sp.init,
		seeds: sp.seeds || srv.seeds})
	if err := c.start(ctx); err != nil {
		if cancelled(err) {
			return nil, err
		}
		s.m.logSpawnFailed(srv.id, root, err)
		return nil, nil
	}
	return c, nil
}

// touch updates the last-used timestamp for client c.
func (s *service) touch(c *client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, live := range s.clients {
		if live == c {
			s.used[k] = time.Now()
		}
	}
}

// reaper periodically shuts down idle clients until none remain.
func (s *service) reaper() {
	defer s.work.Done()
	interval := min(time.Minute, s.settings.idle)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		if err := s.reap(); err != nil && !cancelled(err) {
			s.m.logf(zerolog.DebugLevel, "LSP idle reaper sweep error: %s", err)
		}
		s.mu.Lock()
		if len(s.clients) == 0 {
			s.reaping = false
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
	}
}

// reap shuts down clients that exceeded the idle timeout or lost all workspace directories.
func (s *service) reap() error {
	cutoff := time.Now().Add(-s.settings.idle)
	s.mu.Lock()
	var idle []*client
	for k, c := range s.clients {
		if last, ok := s.used[k]; !ok || last.Before(cutoff) {
			idle = append(idle, c)
			delete(s.clients, k)
			delete(s.used, k)
		}
	}
	s.mu.Unlock()
	if len(idle) > 0 {
		s.m.logReaped(idle, s.settings.idle)
		s.shutdownAll(idle)
	}
	_, err := s.detach(func(dir string) bool { return !fsx.IsDir(dir) }, "workspace root deleted")
	return err
}

// shutdownAll concurrently shuts down all clients in the slice.
func (s *service) shutdownAll(clients []*client) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), shutdownWait)
	defer cancel()
	var wg sync.WaitGroup
	for _, c := range clients {
		wg.Go(func() { c.shutdown(ctx) })
	}
	wg.Wait()
}

// release shuts down or detaches clients under dir and returns how many stopped.
func (s *service) release(dir string) int {
	root, err := filepath.Abs(dir)
	if err != nil {
		return 0
	}
	under := func(path string) bool { return fsx.Within(path, root) }
	s.mu.Lock()
	var pending []chan struct{}
	for _, spawn := range s.spawns {
		pending = append(pending, spawn.done)
	}
	for k := range s.broken {
		if under(k.root) {
			delete(s.broken, k)
		}
	}
	s.mu.Unlock()
	deadline := time.Now().Add(releaseWait)
	for _, done := range pending {
		if !wait(done, max(0, time.Until(deadline))) {
			break
		}
	}
	n, err := s.detach(under, "workspace released")
	if err != nil {
		s.m.logf(zerolog.DebugLevel, "LSP failed to release %s: %s", root, err)
		return 0
	}
	return n
}

// detach shuts down clients if all their folders match gone and removes matching folders from multi-root clients.
func (s *service) detach(gone func(dir string) bool, reason string) (int, error) {
	s.mu.Lock()
	var dead []*client
	var trims []*client
	for k, c := range s.clients {
		_, folders, _ := c.snapshot()
		if all := !slices.ContainsFunc(folders, func(f string) bool { return !gone(f) }); all {
			dead = append(dead, c)
			delete(s.clients, k)
			delete(s.used, k)
			continue
		}
		trims = append(trims, c)
	}
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), shutdownWait)
	defer cancel()
	for _, c := range trims {
		_, folders, _ := c.snapshot()
		for _, f := range folders {
			if !gone(f) {
				continue
			}
			if err := c.removeFolder(ctx, f); err != nil {
				if cancelled(err) {
					return 0, err
				}
				s.m.logf(zerolog.DebugLevel, "LSP folder removal for %s failed: %s", f, err)
			}
		}
	}
	if len(dead) > 0 {
		s.m.logReleased(dead, reason)
		s.shutdownAll(dead)
	}
	return len(dead), nil
}

// shutdown cancels background work and shuts down all clients.
func (s *service) shutdown() {
	s.stop()
	s.mu.Lock()
	clients := slices.Collect(maps.Values(s.clients))
	s.clients, s.broken, s.used = map[key]*client{}, map[key]failure{}, map[key]time.Time{}
	s.mu.Unlock()
	s.shutdownAll(clients)
	done := make(chan struct{})
	go func() {
		s.work.Wait()
		close(done)
	}()
	if !wait(done, 2*time.Second) {
		s.m.logf(zerolog.DebugLevel, "LSP shutdown left checks running")
	}
}
