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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Budgets of a service
const (
	// Longest an edit check may take beyond twice its wait, for a server to install and start
	spawnCeiling = 60 * time.Second
	// Longest a release waits for the spawns under way
	releaseWait = 10 * time.Second
	// Longest the shutdown of every client takes
	shutdownWait = 10 * time.Second
	// Longest a shutdown of one broken client takes
	brokenShutdown = time.Second
)

// Server and root a client or a failure is kept by, the root empty for a server shared by every trusted root
type key struct{ server, root string }

// When a failed server and root are tried again, never when forever
type failure struct {
	until   time.Time
	forever bool
}

// A spawn under way that other checks of the root wait on
type spawning struct {
	done   chan struct{}
	client *client
}

// Whether a native checker hands a root's project back to the server it stands in for, with every path the answer looked at as it stood
type decline struct {
	answer bool
	seen   []stamp
}

// Whether every path the answer looked at still stands as it did
func (d decline) holds() bool {
	for _, s := range d.seen {
		if !s.holds() {
			return false
		}
	}
	return true
}

// The language server clients of one profile and the checks that use them
type service struct {
	m        *Manager
	cfg      *config.Config
	settings settings
	customs  []*server
	ctx      context.Context
	stop     context.CancelFunc
	// Goroutines of the service that end with it
	work sync.WaitGroup

	mu sync.Mutex
	// reaping is true while the reaper runs, which it does only while a client lives
	reaping   bool
	clients   map[key]*client
	broken    map[key]failure
	spawns    map[key]*spawning
	used      map[key]time.Time
	untrusted map[key]bool
	// Git worktrees of the folders sessions of the profile work in, which trust spans
	working map[string]bool
	checks  *checks
	// Whether each native checker hands the project of a root back, by server and root, held while nothing it read changed
	verdicts map[key]decline
}

func newService(m *Manager, cfg *config.Config, s settings) *service {
	ctx, stop := context.WithCancel(m.ctx)
	sv := &service{m: m, cfg: cfg, settings: s, customs: m.customs(s.entries), ctx: ctx, stop: stop, clients: map[key]*client{},
		broken: map[key]failure{}, spawns: map[key]*spawning{}, used: map[key]time.Time{}, untrusted: map[key]bool{}, working: map[string]bool{},
		checks: newChecks(), verdicts: map[key]decline{}}
	if _, ok := tools.TrustedFolders(cfg); !ok {
		m.logf(zerolog.WarnLevel, "Trusted in /tools must be a list of folders, such as ~/code/my-app. Until it is, only the workspaces "+
			"your sessions work in are trusted.")
	}
	if s.excludeInvalid {
		m.logf(zerolog.WarnLevel, "Skipped in /lsp must be a list of folder patterns, such as ~/big-monorepo or /srv/*/vendor. Until it is fixed, "+
			"LSP does not check any workspace.")
	}
	return sv
}

// Whether the settings give the server's command, which makes it the user's choice
func (s *service) pinned(srv *server) bool { return len(s.settings.commands[srv.id]) > 0 }

// Servers that may check the file, the most preferred first: those the settings declare, then the built in ones with those whose command
// the settings give ahead, each in its order. A server that is off is left out, and so is a native checker whose server it stands in for
// is off
func (s *service) candidates(path string) []*server {
	builtin := matching(path, builtins)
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

// Whether a native checker hands the project of the file's root to the server it stands in for. One whose command the settings give
// never does, as that is a choice, nor does one for a file outside any worktree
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

// Whether a native checker hands the project at the root back: the answer kept for it while every path it looked at stands as it did,
// otherwise a fresh one, kept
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

// Server of a file: the first candidate that does not hand the project back and did not fail in the file's root lately. When every one
// failed, the last, so the reason the file is not checked is still told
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

// Whether a declared or a built in server takes the extension
func (s *service) handles(extension string) bool {
	extension = strings.ToLower(extension)
	for _, srv := range s.customs {
		if slices.Contains(srv.extensions, extension) {
			return true
		}
	}
	return builtinHandles(extension)
}

// Git worktree a file is checked in: the outermost worktree a session of the profile works in that holds the file, otherwise the file's
// own; false outside any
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

// Key a file's failures are kept by, false for a file outside any worktree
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

// Notes the folder a session of the profile works in, so its worktree is trusted for every session of the process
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

// Whether the root is trusted to run its own code, by the setting or where a session works
func (s *service) trusted(root string) bool {
	s.mu.Lock()
	working := slices.Collect(maps.Keys(s.working))
	s.mu.Unlock()
	return tools.Trusted(s.cfg, root, working...)
}

// Whether LSP checks the file: a server takes it, it lies in a worktree that is neither excluded nor untrusted for the server, and its
// server did not fail there lately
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

// Client key of a root with the lock held: its own while a client of its own runs or starts, the shared one of a server that takes
// several trusted roots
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

// Whether a server that may run the project's code is kept out of a root that is not trusted
func (s *service) untrustedDenied(srv *server, root, path string, trusted bool) bool {
	if trusted || untrustedSafe[srv.id] {
		return false
	}
	s.mu.Lock()
	s.untrusted[key{srv.id, root}] = true
	s.mu.Unlock()
	s.m.logUntrusted(srv.id, root, path)
	return true
}

// Whether the root matches an exclude glob, or the setting is no list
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

// Whether the server failed in the root, a failure past its retry dropped for one more try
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

// Wait a check of the file gets: the warm up budget while its server has not started, when that is longer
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

// Marks the server and the file's root failed after an error, takes its client out and says so once. The server is the one the failed
// work used, nil for the file's server now. The client is shut down within a second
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

// Running client of the file from the server, or, when it can't start and so failed in the root, from the next candidate, within the
// same request. With the server whose client it is, or the last one tried. nil when none can run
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

// Running client of the server for a file's root, started once while other checks of the root wait on that start. nil when none can run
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
	// A fallback resolves a root of its own, which the exclude globs are held against too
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
	// The first client starts the reaper, which ends with the last one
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

// Announces another root to a server that takes several, rather than starting another
func (s *service) attach(ctx context.Context, srv *server, c *client, root string) (*client, error) {
	if srv.multiRoot {
		if err := c.addFolder(ctx, root); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// Finds the binary and starts a client, nil after saying why when either fails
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

// Keeps the client counted as just used, while it is still one of the service's
func (s *service) touch(c *client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, live := range s.clients {
		if live == c {
			s.used[k] = time.Now()
		}
	}
}

// Stops idle clients every so often, a failed sweep never ending it, until no client is left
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

// Stops the clients idle past the idle time and those whose every root is gone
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

// Shuts clients down at once, their own failures let go
func (s *service) shutdownAll(clients []*client) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), shutdownWait)
	defer cancel()
	var wg sync.WaitGroup
	for _, c := range clients {
		wg.Go(func() { c.shutdown(ctx) })
	}
	wg.Wait()
}

// Stops the clients of a worktree about to be removed, and of every root under it. How many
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
		s.m.logf(zerolog.DebugLevel, "LSP release of %s failed: %s", root, err)
		return 0
	}
	return n
}

// Stops the clients whose every folder is gone and takes the gone folders off the others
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

// Stops the reaper and every check, then shuts every client down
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
