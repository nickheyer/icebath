package prompt

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Inventory cache limits: the entries kept, the reuse window for a fresh open, the longer one for a reconnecting client, and the longest a
// build may run.
const (
	inventoryKept      = 32
	inventoryFresh     = 30 * time.Second
	inventoryReconnect = 5 * time.Minute
	inventoryBuild     = time.Minute
)

// Inventory is what a session banner and status bar show: the tools a session runs with, its skills and servers, the release, the update
// notice, the folder's branch and project, and the model route.
type Inventory struct {
	// Tools groups tool names by toolset, and Skills groups skill names by category.
	Tools, Skills []InventoryGroup
	Servers       []InventoryServer
	// Enabled lists the toolsets the session's tools come from, and Unknown the configured toolset names nothing provides.
	Enabled, Unknown []string
	// Warnings lists startup warnings, such as tools that cannot run in this setup.
	Warnings          []string
	Version, Released string
	// Behind counts releases this install is behind, or nil until an update check answers.
	Behind        *int
	UpdateCommand string
	Branch        string
	Project       *InventoryProject
	Provider      string
	Model         string
	ContextLength int64
	ToolCount     int
	SystemPrompt  string
	Platform      string
	Directory     string
	// Cached reports that the stable part came from the cache. Volatile parts are always rebuilt.
	Cached bool
}

// InventoryGroup is a named group of items, such as the tools of one toolset.
type InventoryGroup struct {
	Name  string
	Items []string
}

// InventoryServer is an MCP server as a banner shows it.
type InventoryServer struct {
	Name, Status, Error string
	Tools               int
}

// InventoryProject is the project owning a session folder.
type InventoryProject struct {
	ID, Name, Path string
}

// Inventoried is a prompt registrant capability that adds the part of an inventory which moves only with configuration, tool, or session
// changes, such as skills by category or MCP servers. Its part is cached with the rest.
type Inventoried interface {
	Inventory(ctx context.Context, env *Env, into *Inventory) error
}

// Volatile is a prompt registrant capability that adds a part which moves on its own, such as the update notice or the folder's project.
// It runs on every request, whether the stable part came from the cache or not.
type Volatile interface {
	Volatile(ctx context.Context, env *Env, into *Inventory) error
}

// InventoryAsk describes the session an inventory is built for.
type InventoryAsk struct {
	// Config is the session's effective configuration.
	Config          *config.Config
	Session         string
	Directory       string
	Platform        string
	Provider, Model string
	// Stamp changes whenever the session's own settings change, so a cached inventory is not reused across them.
	Stamp string
	// Generation is the tool registry generation, which moves when tools or their availability change.
	Generation uint64
	// Reconnect allows reuse within the longer reconnect window.
	Reconnect bool
	// Extra adds the caller's own part of the stable inventory, such as availability warnings it can judge.
	Extra func(ctx context.Context, env *Env, into *Inventory)
	// Fresh adds the caller's own volatile part, such as the release and the folder's branch.
	Fresh func(ctx context.Context, env *Env, into *Inventory)
}

// inventories caches built inventories and joins concurrent builds of the same key.
type inventories struct {
	mu       sync.Mutex
	entries  map[[sha256.Size]byte]*inventoryEntry
	inflight map[[sha256.Size]byte]*inventoryFlight
}

type inventoryEntry struct {
	at    time.Time
	used  time.Time
	value Inventory
}

// inventoryFlight is one running build. Its done channel closes when value and err are set.
type inventoryFlight struct {
	done  chan struct{}
	value Inventory
	err   error
}

// Inventory returns the inventory for ask, reusing a cached stable part built within the reuse window and joining a build already running
// for the same key. Volatile parts are rebuilt on every call.
func (p *Prompt) Inventory(ctx context.Context, ask InventoryAsk) (Inventory, error) {
	key := inventoryKey(ask)
	window := inventoryFresh
	if ask.Reconnect {
		window = inventoryReconnect
	}
	stable, cached, err := p.inventories.stable(ctx, key, window, func(ctx context.Context) (Inventory, error) {
		return p.buildInventory(ctx, ask)
	})
	if err != nil {
		return Inventory{}, err
	}
	stable.Cached = cached
	env := &Env{Config: ask.Config, SessionID: ask.Session, Cwd: ask.Directory, Platform: ask.Platform, Provider: stable.Provider,
		Model: stable.Model, ContextLength: int(stable.ContextLength), Scans: p.Scanner()}
	p.volatile(ctx, env, &stable, ask)
	return stable, nil
}

// stable returns the cached value for key when younger than window, else runs build once for all concurrent callers of key.
func (c *inventories) stable(ctx context.Context, key [sha256.Size]byte, window time.Duration,
	build func(ctx context.Context) (Inventory, error)) (Inventory, bool, error) {
	c.mu.Lock()
	if c.entries == nil {
		c.entries, c.inflight = map[[sha256.Size]byte]*inventoryEntry{}, map[[sha256.Size]byte]*inventoryFlight{}
	}
	now := time.Now()
	if entry := c.entries[key]; entry != nil && now.Sub(entry.at) < window {
		entry.used = now
		value := entry.value.clone()
		c.mu.Unlock()
		return value, true, nil
	}
	flight := c.inflight[key]
	if flight == nil {
		flight = &inventoryFlight{done: make(chan struct{})}
		c.inflight[key] = flight
		c.mu.Unlock()
		// The build runs detached from the first caller's cancellation so a joined caller still gets its result, and stops at
		// inventoryBuild however long its sources take.
		built, stop := context.WithTimeout(context.WithoutCancel(ctx), inventoryBuild)
		go func() {
			defer stop()
			c.run(built, key, flight, build)
		}()
	} else {
		c.mu.Unlock()
	}
	select {
	case <-flight.done:
	case <-ctx.Done():
		return Inventory{}, false, ctx.Err()
	}
	if flight.err != nil {
		return Inventory{}, false, flight.err
	}
	return flight.value.clone(), false, nil
}

// run builds the value for flight, caches it, and evicts the least recently used entries past inventoryKept.
func (c *inventories) run(ctx context.Context, key [sha256.Size]byte, flight *inventoryFlight, build func(ctx context.Context) (Inventory, error)) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Error().Interface("panic", recovered).Msg("Session inventory build panicked")
			flight.err = errors.New("The session inventory could not be built. Try again, and check the logs if it keeps failing.")
		}
		c.mu.Lock()
		if flight.err == nil {
			c.entries[key] = &inventoryEntry{at: time.Now(), used: time.Now(), value: flight.value.clone()}
			for len(c.entries) > inventoryKept {
				oldest := slices.MinFunc(slices.Collect(maps.Keys(c.entries)), func(a, b [sha256.Size]byte) int {
					return c.entries[a].used.Compare(c.entries[b].used)
				})
				delete(c.entries, oldest)
			}
		}
		delete(c.inflight, key)
		c.mu.Unlock()
		close(flight.done)
	}()
	flight.value, flight.err = build(ctx)
}

// buildInventory builds the stable part: the session's tool snapshot, system prompt and route from the prompt keeper, and the parts added
// by Inventoried registrants and ask.Extra. Each part degrades on its own, so one failing source never blanks the others.
func (p *Prompt) buildInventory(ctx context.Context, ask InventoryAsk) (Inventory, error) {
	out := Inventory{Platform: ask.Platform, Directory: ask.Directory, Provider: ask.Provider, Model: ask.Model}
	env, toolsets, err := p.Preview(ctx, ask.Config, ask.Directory, ask.Platform)
	if err != nil {
		return Inventory{}, err
	}
	env.SessionID = ask.Session
	p.stamp(env)
	out.Provider, out.Model = cmp.Or(env.Provider, out.Provider), cmp.Or(env.Model, out.Model)
	out.ContextLength = int64(env.ContextLength)
	groups := map[string][]string{}
	for _, definition := range env.Definitions {
		function, _ := definition["function"].(map[string]any)
		name, _ := function["name"].(string)
		if name == "" {
			continue
		}
		toolset := cmp.Or(toolsets[name], "other")
		groups[toolset] = append(groups[toolset], name)
	}
	out.Tools = grouped(groups)
	for _, group := range out.Tools {
		out.Enabled = append(out.Enabled, group.Name)
		out.ToolCount += len(group.Items)
	}
	if sections, err := p.Sections(ctx, env); err != nil {
		log.Debug().Err(err).Msg("Session inventory left out the system prompt because it could not be built")
	} else {
		// The inventory shows the prompt as the session's provider receives it.
		out.SystemPrompt = Join(Sent(sections, env.Unsent))
	}
	for _, registrant := range p.all() {
		if part, ok := registrant.(Inventoried); ok {
			if err := part.Inventory(ctx, env, &out); err != nil {
				log.Debug().Err(err).Msg("Session inventory left out a part that could not be read")
			}
		}
	}
	if ask.Extra != nil {
		ask.Extra(ctx, env, &out)
	}
	return out, nil
}

// volatile adds the parts that move on their own: Volatile registrants and ask.Fresh.
func (p *Prompt) volatile(ctx context.Context, env *Env, into *Inventory, ask InventoryAsk) {
	for _, registrant := range p.all() {
		if part, ok := registrant.(Volatile); ok {
			if err := part.Volatile(ctx, env, into); err != nil {
				log.Debug().Err(err).Msg("Session inventory left out a fresh part that could not be read")
			}
		}
	}
	if ask.Fresh != nil {
		ask.Fresh(ctx, env, into)
	}
}

// all returns every registrant, descending into nested registries.
func (r *Registry) all() []Registrant {
	var out []Registrant
	for _, registrant := range r.registrants.All() {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, nested.all()...)
			continue
		}
		out = append(out, registrant)
	}
	return out
}

// grouped turns a name-to-items map into groups sorted by name, each with sorted items.
func grouped(groups map[string][]string) []InventoryGroup {
	out := make([]InventoryGroup, 0, len(groups))
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		items := slices.Clone(groups[name])
		slices.Sort(items)
		out = append(out, InventoryGroup{Name: name, Items: items})
	}
	return out
}

// Grouped turns a name-to-items map into groups sorted by name, for registrants adding grouped parts such as skills by category.
func Grouped(groups map[string][]string) []InventoryGroup {
	return grouped(groups)
}

// clone copies the slices of i so a cached value is never shared with a caller.
func (i Inventory) clone() Inventory {
	out := i
	out.Tools = cloneGroups(i.Tools)
	out.Skills = cloneGroups(i.Skills)
	out.Servers = slices.Clone(i.Servers)
	out.Enabled, out.Unknown, out.Warnings = slices.Clone(i.Enabled), slices.Clone(i.Unknown), slices.Clone(i.Warnings)
	if i.Behind != nil {
		behind := *i.Behind
		out.Behind = &behind
	}
	if i.Project != nil {
		project := *i.Project
		out.Project = &project
	}
	return out
}

func cloneGroups(groups []InventoryGroup) []InventoryGroup {
	if groups == nil {
		return nil
	}
	out := make([]InventoryGroup, len(groups))
	for i, group := range groups {
		out[i] = InventoryGroup{Name: group.Name, Items: slices.Clone(group.Items)}
	}
	return out
}

// inventoryKey fingerprints everything the stable part depends on: the session, its folder, surface, route and settings stamp, the tool
// registry generation, and the shared and profile configuration files.
func inventoryKey(ask InventoryAsk) [sha256.Size]byte {
	h := sha256.New()
	for _, part := range []string{ask.Session, ask.Directory, ask.Platform, ask.Provider, ask.Model, ask.Stamp} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	var number [8]byte
	binary.BigEndian.PutUint64(number[:], ask.Generation)
	h.Write(number[:])
	if ask.Config != nil {
		h.Write([]byte(ask.Config.Profile()))
		for _, file := range []string{filepath.Join(ask.Config.Dir(), "config.yaml"),
			filepath.Join(ask.Config.ProfileDir(ask.Config.Profile()), "config.yaml")} {
			if info, err := os.Stat(file); err == nil {
				binary.BigEndian.PutUint64(number[:], uint64(info.ModTime().UnixNano()))
				h.Write(number[:])
				binary.BigEndian.PutUint64(number[:], uint64(info.Size()))
				h.Write(number[:])
			}
		}
	}
	var key [sha256.Size]byte
	copy(key[:], h.Sum(nil))
	return key
}
