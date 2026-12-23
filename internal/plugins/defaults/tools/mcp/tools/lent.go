package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// loan tracks ephemeral MCP servers lent to sessions in a workspace directory.
type loan struct {
	servers  map[string]any
	cwd, key string
	// Active holder count, protected by m.mu.
	holders int
	// gone indicates a released pool that must not reconnect, protected by p.mu.
	gone bool
}

// LentKey returns the lookup key stored under tools.mcp.lent for a workspace's lent servers, or empty if servers is empty.
func LentKey(profile, cwd string, servers map[string]any) string {
	if len(servers) == 0 {
		return ""
	}
	// JSON marshals maps with sorted keys, producing a deterministic key.
	encoded, err := json.Marshal([]any{cwd, servers})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return profile + "\x00" + hex.EncodeToString(sum[:])
}

// lends reports whether p matches cfg's lent key and workspace cwd.
func (p *pool) lends(cfg *config.Config, cwd string) bool {
	return cfg.GetString(mcpconfig.Lent) == p.loan.key && cwd == p.loan.cwd
}

// lentTo returns the active lent pool for cfg and cwd, or nil if none exists.
func (m *Servers) lentTo(cfg *config.Config, cwd string) *pool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.lent[cfg.GetString(mcpconfig.Lent)]; p != nil && p.lends(cfg, cwd) {
		return p
	}
	return nil
}

// retire closes a removed lent pool asynchronously while Close waits for completion (caller holds m.mu).
func (m *Servers) retire(p *pool) {
	m.retiring.Add(1)
	go func() {
		defer m.retiring.Done()
		p.close()
	}()
}

// lentSpecs returns validated specs for lent servers, skipping entries shadowed by profile servers or failing validation.
func (p *pool) lentSpecs() map[string]*spec {
	out := map[string]*spec{}
	p.mu.Lock()
	gone := p.loan.gone
	p.mu.Unlock()
	if gone {
		return out
	}
	own := p.m.pool(p.cfg).specs()
	for name, value := range p.loan.servers {
		entry := table(value)
		if entry == nil {
			continue
		}
		if _, taken := own[name]; taken {
			p.refuse(name, "Skipped because the profile already configures a server with this name.")
			continue
		}
		if issues := validate(name, entry); len(issues) > 0 {
			log.Warn().Str("server", name).Str("issues", strings.Join(issues, " ")).
				Msg("Skipping suspicious lent MCP server")
			p.refuse(name, strings.Join(issues, " "))
			continue
		}
		s := parseLent(p.cfg, name, entry, p.workspaceDir())
		if s.CostErr != nil {
			p.refuse(name, s.CostErr.Error())
			continue
		}
		out[name] = s
	}
	return out
}

// refuse records a startup refusal reason for a lent server.
func (p *pool) refuse(name, why string) {
	p.mu.Lock()
	p.failures[name] = why
	p.mu.Unlock()
}

// unshadowed wraps check to hide a lent tool when the profile's own servers already expose the same tool name.
func (p *pool) unshadowed(name string, check func(env *tools.Env) bool) func(env *tools.Env) bool {
	return func(env *tools.Env) bool {
		if check != nil && !check(env) {
			return false
		}
		own := p.m.existing(p.profile)
		if own == nil {
			return true
		}
		for _, def := range own.definitions() {
			if def.Name == name && (def.Check == nil || def.Check(env)) {
				return false
			}
		}
		return true
	}
}

// Loan represents a reference-counted handle to ephemeral lent MCP servers.
type Loan struct {
	m    *Servers
	p    *pool
	once sync.Once
}

// Lend starts or increments a reference-counted pool of ephemeral servers for cfg and cwd, returning nil if empty or closing.
func (m *Servers) Lend(cfg *config.Config, cwd string, servers map[string]any) *Loan {
	key := LentKey(cfg.Profile(), cwd, servers)
	if key == "" || safe(cfg) {
		return nil
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	p := m.lent[key]
	if p == nil {
		p = &pool{m: m, profile: cfg.Profile(), cfg: m.config.In(cfg.Profile()), servers: map[string]*server{}, connecting: map[string]bool{},
			failures: map[string]string{}, cooldown: map[string]time.Time{}, strikes: map[string]int{}, providers: map[string]*mcp.Provider{},
			warned: map[string]bool{}, tallies: tallies{spent: map[[2]string]float64{}, asks: map[[2]string]*sync.Mutex{}}, workspace: cwd,
			loan: &loan{servers: servers, cwd: cwd, key: key}}
		m.lent[key] = p
	}
	p.loan.holders++
	m.mu.Unlock()
	p.discover(cwd)
	return &Loan{m: m, p: p}
}

// Release decrements the loan reference count and retires the pool when no holders remain.
func (l *Loan) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		l.m.mu.Lock()
		defer l.m.mu.Unlock()
		l.p.loan.holders--
		if l.p.loan.holders <= 0 && l.m.lent[l.p.loan.key] == l.p {
			delete(l.m.lent, l.p.loan.key)
			l.m.retire(l.p)
		}
	})
}

// Problems waits up to wait for lent servers to connect and returns sorted error descriptions for any that failed or were released.
func (l *Loan) Problems(wait time.Duration) []string {
	if l == nil {
		return nil
	}
	run := l.p.discover("")
	select {
	case <-run.done:
	case <-time.After(wait):
	}
	l.p.mu.Lock()
	failures := maps.Clone(l.p.failures)
	if l.p.loan.gone {
		failures = map[string]string{}
		for name := range l.p.loan.servers {
			failures[name] = "Released when its profile stopped. Resume the session in the editor to share it again."
		}
	}
	l.p.mu.Unlock()
	var out []string
	for _, name := range slices.Sorted(maps.Keys(failures)) {
		out = append(out, name+": "+failures[name])
	}
	return out
}
