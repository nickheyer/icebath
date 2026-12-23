// Package tools manages language server lifecycles and post-edit diagnostics.
package tools

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
)

// Servers coordinates language server processes, installations, and session notes across profiles.
type Servers struct {
	ctx      context.Context
	stop     context.CancelFunc
	terminal *terminal.Terminal
	packages *packages.Packages
	announce announcer
	installs installs
	notes    *notes

	mu       sync.Mutex
	services map[string]*service

	// Cached binary lookups and LSP bin directories keyed by profile.
	looksMu sync.Mutex
	looks   map[string]*look
	bins    map[string]string
}

// Register wires the LSP manager into tool, profile, worktree, config, and session registries.
func Register(cfg *config.Config, registry *tools.Registry, profiles *profile.Registry, stores *sessions.Registry, trees *worktrees.Registry,
	host *terminal.Terminal, pm *packages.Packages) *Servers {
	m := newServers(host, pm)
	registry.Register(m)
	profiles.Register(m)
	trees.Register(m)
	cfg.Register(sections{})
	guard(cfg, m)
	stores.OnRelease(func(_ context.Context, session string) { m.notes.drop(session) })
	return m
}

// newServers constructs an initialized Servers.
func newServers(host *terminal.Terminal, pm *packages.Packages) *Servers {
	ctx, stop := context.WithCancel(context.Background())
	m := &Servers{ctx: ctx, stop: stop, terminal: host, packages: pm, notes: newNotes(), services: map[string]*service{},
		announce: announcer{warned: map[string]bool{}}, installs: installs{locks: map[string]*sync.Mutex{}, results: map[string]string{}},
		looks: map[string]*look{}, bins: map[string]string{}}
	for i := range m.announce.said {
		m.announce.said[i] = map[[2]string]bool{}
	}
	return m
}

// Tools returns nil because LSP integration runs as edit hooks rather than agent tools.
func (m *Servers) Tools() []tools.Def { return nil }

// service returns the active service for cfg's profile, recreating it if settings changed.
func (m *Servers) service(cfg *config.Config) *service {
	cfg = cfg.In(cfg.Profile())
	s := m.read(cfg)
	m.mu.Lock()
	current := m.services[cfg.Profile()]
	if current != nil && current.settings.same(s) {
		m.mu.Unlock()
		return current
	}
	fresh := newService(m, cfg, s)
	m.services[cfg.Profile()] = fresh
	m.mu.Unlock()
	if current != nil {
		go current.shutdown()
	}
	return fresh
}

// active returns the profile's service if LSP checking is enabled, or nil.
func (m *Servers) active(cfg *config.Config) *service {
	if s := m.service(cfg); s.settings.enabled {
		return s
	}
	return nil
}

// Handles reports whether any active server handles extension, falling back to built-in servers when disabled.
func (m *Servers) Handles(cfg *config.Config, extension string) bool {
	if s := m.active(cfg); s != nil {
		return s.handles(extension)
	}
	return builtinHandles(strings.ToLower(extension))
}

// Checks reports whether LSP diagnostics are active for path.
func (m *Servers) Checks(cfg *config.Config, path string) bool {
	s := m.active(cfg)
	return s != nil && s.enabledFor(path)
}

// Check runs diagnostics for an edit within the write budget, queuing late results as session notes.
func (m *Servers) Check(_ context.Context, cfg *config.Config, path string, before, after *string, owner string, started time.Time) string {
	s := m.active(cfg)
	if s == nil || !s.enabledFor(path) {
		return ""
	}
	offer := m.offer(s, path, owner)
	abs, err := filepath.Abs(path)
	if err != nil {
		return offer
	}
	var carry []carried
	if older := m.notes.take(owner, abs); older != nil {
		carry = []carried{*older}
	}
	f := s.startCheck(abs, before, after, owner, carry)
	if f == nil {
		m.notes.restore(owner, abs, carry)
		return offer
	}
	res, ready, err := f.wait(inlineWait(started))
	if err != nil {
		m.notes.restore(owner, abs, carry)
		return offer
	}
	if !ready {
		if owner != "" {
			settle := m.notes.track(owner)
			f.then(func(res *result, cancelled bool, err error) {
				defer settle()
				m.late(owner, abs, res, cancelled, err, carry)
			})
		}
		return offer
	}
	if res.superseded {
		return offer
	}
	if !res.verdict {
		m.notes.restore(owner, abs, res.carry)
		return offer
	}
	found := note(path, res.diags, "LSP diagnostics introduced by this edit:\n")
	return strings.Join(slices.DeleteFunc([]string{found, offer}, func(text string) bool { return text == "" }), "\n")
}

// offer returns a one-time hint that /lsp can install the file's missing server.
func (m *Servers) offer(s *service, path, owner string) string {
	srv := s.serverFor(path)
	if owner == "" || srv == nil || s.installs() || !automatic(srv) {
		return ""
	}
	if found, err := m.recent(s.cfg).locate(s, srv); err != nil || found != "" {
		return ""
	}
	if !m.once(announceOffer, [2]string{owner, srv.id}) {
		return ""
	}
	return "File not checked because " + srv.id + " is not installed. You can offer to install it in /lsp."
}

// late stores delayed diagnostic results as session notes, or restores carried notes on failure.
func (m *Servers) late(owner, abs string, res *result, cancelled bool, err error, carry []carried) {
	if err != nil || cancelled || res == nil {
		m.notes.restore(owner, abs, carry)
		return
	}
	if res.superseded {
		return
	}
	if !res.verdict {
		m.notes.restore(owner, abs, res.carry)
		return
	}
	text := note(abs, res.diags, "LSP diagnostics from earlier edit to "+abs+" (received after tool result returned):\n")
	if text != "" {
		m.notes.post(owner, abs, text, res.before)
	}
}

// Notes waits until deadline for pending checks for session and returns any queued diagnostic notes.
func (m *Servers) Notes(ctx context.Context, session string, deadline time.Time) []string {
	return m.notes.settle(ctx, session, deadline)
}

// Dispatched trusts the active working directory when the platform vouches for its workspace.
func (m *Servers) Dispatched(_ context.Context, call *tools.Call) {
	env := call.Env
	if env == nil || env.Config == nil || env.Cwd == "" || !tools.Vouches(env.Platform) {
		return
	}
	if s := m.active(env.Config); s != nil {
		s.note(env.Cwd)
	}
}

// Delete shuts down services and clears cached lookups for a deleted profile.
func (m *Servers) Delete(name string) error {
	m.mu.Lock()
	s := m.services[name]
	delete(m.services, name)
	m.mu.Unlock()
	m.looksMu.Lock()
	delete(m.looks, name)
	delete(m.bins, name)
	m.looksMu.Unlock()
	if s != nil {
		s.shutdown()
	}
	return nil
}

// Stop shuts down services for a profile before it is renamed.
func (m *Servers) Stop(name string) error {
	return m.Delete(name)
}

// Hooks returns worktree lifecycle hooks that release LSP clients before worktree removal.
func (m *Servers) Hooks() worktrees.Hooks {
	return worktrees.Hooks{Release: func(tree string) { m.Release(tree) }}
}

// Release stops all LSP clients under tree across every profile and returns the stopped count.
func (m *Servers) Release(tree string) int {
	released := 0
	for _, s := range m.all() {
		released += s.release(tree)
	}
	return released
}

func (m *Servers) all() []*service {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Collect(maps.Values(m.services))
}

// Restart stops all running LSP services across all profiles.
func (m *Servers) Restart() {
	m.mu.Lock()
	services := m.services
	m.services = map[string]*service{}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, s := range services {
		wg.Go(s.shutdown)
	}
	wg.Wait()
}

// Close shuts down all running LSP services and cancels background work.
func (m *Servers) Close() error {
	m.Restart()
	m.stop()
	return nil
}
