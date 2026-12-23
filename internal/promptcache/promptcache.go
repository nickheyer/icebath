// Package promptcache tracks each session's provider prompt cache clock, per-route cache behavior, and expiry actions.
// Before a cache expires, it warms the prefix (replaying the request with minimal output up to Budget idle refreshes per user message or
// while tools/generation run within rewrite cost), compacts idle user sessions past CompactShare of the threshold, or offloads old tool
// output once the cache is cold. Scheduled actions fire via a single timer queue without polling.
package promptcache

import (
	"container/list"
	"context"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// remembered is the LRU capacity for tracking missed routes and upgraded tiers per session.
const remembered = 1000

// Owner is the host interface for replaying keep-alives, recording usage, inspecting session state, and running edge actions.
// Host methods release chat locks before calling Owner.
type Owner interface {
	Replay(ctx context.Context, session string, sent *provider.Sent, cap int) (*provider.Response, provider.Route, error)
	Account(session string, route provider.Route, usage provider.Usage, tier string, event *Event) (float64, bool)
	Witness(session string) Witness
	Act(session, action string)
	Changed(session string)
}

// Host manages prompt cache lifecycles for an agent's sessions using a single scheduler goroutine.
type Host struct {
	cfg    *config.Config
	knower transport.Knower
	models *models.Models
	owner  Owner
	routes *Routes
	ctx    context.Context
	cancel context.CancelFunc
	// wg counts the scheduler goroutine and every action goroutine it starts
	wg sync.WaitGroup

	mu    sync.Mutex
	chats map[string]*Chat
	// missed tracks routes where keep-alives missed per session, and upgraded tracks sessions using the 1h tier
	missed   *lru[RouteKey]
	upgraded *lru[struct{}]

	// timers guards the scheduled action queue and the scheduler start, and wake signals when an earlier entry is added
	timers sync.Mutex
	queue  queue
	wake   chan struct{}
	// started is set once the first scheduled action starts the scheduler goroutine
	started bool
}

// New creates a Host whose scheduler runs under ctx from the first scheduled action until Close. Creating it starts nothing.
func New(ctx context.Context, cfg *config.Config, knower transport.Knower, models *models.Models, owner Owner) *Host {
	ctx, cancel := context.WithCancel(ctx)
	h := &Host{owner: owner, routes: newRoutes(cfg), cfg: cfg, knower: knower, models: models, ctx: ctx, cancel: cancel,
		chats: map[string]*Chat{}, missed: newLRU[RouteKey](remembered), upgraded: newLRU[struct{}](remembered), wake: make(chan struct{}, 1)}
	h.routes.knower = knower
	return h
}

// Close stops the scheduler, waits for running keep-alive and edge tasks, and cancels all active chats.
// Callers must not hold locks required by Owner methods, because awaited tasks may invoke Owner.
func (h *Host) Close() {
	// The cancel happens under timers, so a concurrent at either sees the host closed or has counted the scheduler it started before
	// the wait begins.
	h.timers.Lock()
	h.cancel()
	h.timers.Unlock()
	h.wg.Wait()
	h.mu.Lock()
	chats := h.chats
	h.chats = map[string]*Chat{}
	h.mu.Unlock()
	for _, c := range chats {
		c.mu.Lock()
		c.dropped = true
		c.stop("agent closed", true)
		c.mu.Unlock()
	}
}

// Chat returns the Chat for session, creating it on first use and preserving any prior miss record.
func (h *Host) Chat(session string) *Chat {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c, ok := h.chats[session]; ok {
		return c
	}
	c := &Chat{session: session, host: h, marked: true, inactive: "waiting for first request"}
	if route, ok := h.missed.get(session); ok {
		c.missed = &route
	}
	h.chats[session] = c
	return c
}

// Drop removes the session's Chat and cancels its keep-alives; any in-flight replay still records usage without updating state.
func (h *Host) Drop(session string) {
	h.mu.Lock()
	c := h.chats[session]
	delete(h.chats, session)
	h.mu.Unlock()
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropped = true
	c.stop("chat released", true)
}

// Routes returns the per-profile store of observed route caching behavior.
func (h *Host) Routes() *Routes {
	return h.routes
}

// Carry transfers a session's Chat, missed route, and upgraded tier state to the continuation session after compaction.
func (h *Host) Carry(old, next string) {
	if old == "" || next == "" || old == next {
		return
	}
	if route, ok := h.missed.get(old); ok {
		h.missed.put(next, route)
	}
	if _, ok := h.upgraded.get(old); ok {
		h.upgraded.put(next, struct{}{})
	}
	h.mu.Lock()
	c, moved := h.chats[old]
	replaced := h.chats[next]
	if moved {
		delete(h.chats, old)
		h.chats[next] = c
	}
	h.mu.Unlock()
	if !moved {
		return
	}
	if replaced != nil && replaced != c {
		replaced.mu.Lock()
		replaced.dropped = true
		replaced.stop("chat replaced by compacted session", true)
		replaced.mu.Unlock()
	}
	c.mu.Lock()
	c.session = next
	c.mu.Unlock()
}

// Chat tracks prompt cache state, keep-alives, adaptive tier, and edge actions for one session.
type Chat struct {
	mu      sync.Mutex
	session string
	host    *Host
	clock   clock
	// cfg overrides the host config when set via Use
	cfg *config.Config

	// run is the active keep-alive state, or nil if inactive
	run *run
	// inactive is the current stop reason, logged is the last logged reason, and decision is the latest cost check
	inactive, logged string
	decision         *Decision
	// inFlight is the send timestamp of an awaiting keep-alive, or zero if none
	inFlight time.Time
	// budget tracks idle keep-alives for the current user message
	budget *budget
	// spent records when the idle budget ended; compacted and offloaded latch each edge action once per idle stretch
	spent                *spent
	compacted, offloaded bool
	// marked indicates whether the last armed request used cache markers
	marked bool
	// missed is the route where keep-alives missed; streak tracks [real, total] consecutive misses
	missed *RouteKey
	streak [2]int
	// calls and resets count turn requests and session resets to invalidate stale keep-alive runs
	calls, resets int
	// tools indicates whether a tool-call batch is running
	tools bool
	// pace is the latest session pace metadata
	pace Pace
	// auto enables adaptive tiers, adaptive starts at 5m before upgrading to 1h, and tier is the active tier
	auto, adaptive bool
	tier           string
	// edge is the scheduled edge action; tried and triedCold prevent re-triggering the same edge timestamp
	edge      *ticket
	tried     *spent
	triedCold time.Time
	// moved indicates the live route differs from the clock's last cached route; triedMoved latches the offload trigger
	moved, triedMoved bool
	// dropped indicates the chat has been released
	dropped bool
}

// id returns the current session ID.
func (c *Chat) id() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.session
}

// lru is a bounded map that evicts the least recently inserted key.
type lru[V any] struct {
	mu    sync.Mutex
	limit int
	order *list.List
	items map[string]*list.Element
}

type lruItem[V any] struct {
	key   string
	value V
}

func newLRU[V any](limit int) *lru[V] {
	return &lru[V]{limit: limit, order: list.New(), items: map[string]*list.Element{}}
}

func (l *lru[V]) get(key string) (V, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if element, ok := l.items[key]; ok {
		return element.Value.(lruItem[V]).value, true
	}
	var zero V
	return zero, false
}

func (l *lru[V]) put(key string, value V) {
	if key == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if element, ok := l.items[key]; ok {
		element.Value = lruItem[V]{key: key, value: value}
		l.order.MoveToBack(element)
		return
	}
	l.items[key] = l.order.PushBack(lruItem[V]{key: key, value: value})
	for l.order.Len() > l.limit {
		oldest := l.order.Front()
		l.order.Remove(oldest)
		delete(l.items, oldest.Value.(lruItem[V]).key)
	}
}

func (l *lru[V]) forget(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if element, ok := l.items[key]; ok {
		l.order.Remove(element)
		delete(l.items, key)
	}
}
