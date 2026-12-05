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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// What a pool of lent servers is of: the servers by name, each as a server of the profile's settings is set up, with the secrets the
// program handed them, which are held here alone and never kept. The folder of the sessions they were lent, and the key the pool is kept
// under, which those sessions keep among their own settings
type loan struct {
	servers  map[string]any
	cwd, key string
	// How many programs hold the pool; m.mu held
	holders int
	// gone marks a released pool, which never connects a server again, regardless of any setting that still refers to it. It is read and
	// written with p.mu held
	gone bool
}

// Key a session of the profile that works in the folder keeps among its own settings under tools.mcp.lent to reach the servers a program
// lent it, which are held apart and never kept. Empty for no servers
func LentKey(profile, cwd string, servers map[string]any) string {
	if len(servers) == 0 {
		return ""
	}
	// Maps are written in the order of their keys, so equal servers give equal keys
	encoded, err := json.Marshal([]any{cwd, servers})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return profile + "\x00" + hex.EncodeToString(sum[:])
}

// Whether the pool holds the servers lent to the session of the settings, which works in the folder
func (p *pool) lends(cfg *config.Config, cwd string) bool {
	return cfg.GetString(mcpconfig.Lent) == p.loan.key && cwd == p.loan.cwd
}

// Pool of the servers lent to the session of the settings, which works in the folder. nil for a session lent none, or whose servers
// every program that lent them let go of
func (m *Manager) lentTo(cfg *config.Config, cwd string) *pool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.lent[cfg.GetString(mcpconfig.Lent)]; p != nil && p.lends(cfg, cwd) {
		return p
	}
	return nil
}

// Stops the servers of a pool of lent servers taken out of the manager, apart from what let go of them, which Close waits for; m.mu held
func (m *Manager) retire(p *pool) {
	m.retiring.Add(1)
	go func() {
		defer m.retiring.Done()
		p.close()
	}()
}

// Servers of a pool of lent servers, by name: one the profile sets up under the same name left to the profile, whose sign-ins and
// cached tools go by that name, suspicious ones and ones with broken cost tables left out, none once the pool was let go of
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
			p.refuse(name, "The profile already has its own server with this name, so this server is skipped.")
			continue
		}
		if issues := validate(name, entry); len(issues) > 0 {
			log.Warn().Str("server", name).Str("issues", strings.Join(issues, " ")).
				Msg("Skipping suspicious MCP server a program lent a session")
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

// Keeps why a lent server is not connected at all
func (p *pool) refuse(name, why string) {
	p.mu.Lock()
	p.failures[name] = why
	p.mu.Unlock()
}

// The check of a lent server's tool that also keeps it from a session where a server of the profile has a tool of the same name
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

// Servers lent to the sessions a program follows, for as long as the program holds them
type Loan struct {
	m    *Manager
	p    *pool
	once sync.Once
}

// Connects the servers for the sessions of the profile that work in the folder and keep their key among their own settings under
// tools.mcp.lent, and holds them connected until the loan is released: a pool lent the same servers for the folder already is held once
// more, in the same step that finds it so no release in between closes it. Nil for no servers and once icebath is closing
func (m *Manager) Lend(cfg *config.Config, cwd string, servers map[string]any) *Loan {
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

// Lets go of the servers: they stop once no program holds them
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

// Why each server that is not connected is not, by name in order, once the servers had the time given to connect: none while all of
// them serve. Servers let go of, such as with a profile that stopped, are each said to be until the program lends them again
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
			failures[name] = "It was released when its profile stopped. Resume the session in the editor to share it again."
		}
	}
	l.p.mu.Unlock()
	var out []string
	for _, name := range slices.Sorted(maps.Keys(failures)) {
		out = append(out, name+": "+failures[name])
	}
	return out
}
