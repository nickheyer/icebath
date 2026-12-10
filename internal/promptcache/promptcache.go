// Package promptcache keeps each chat's provider prompt cache: its clock, what each route was seen to do, and one decision when the cache
// is about to expire, in this order. Warm: send the request that wrote the cache again with the smallest output cap at 5/6 of its
// lifetime, while a tool runs or a reply generates as long as the keep-alives together cost less than the rewrite they prevent, and while
// a person's chat is idle up to Budget times per message; misses in a row end keep-alives on the route for the session. Compact: once the
// keep-alives are over, an idle person's chat whose window is proven or declared, whose context is at least CompactShare of the compaction
// threshold and which grew since its last compaction is compacted, once per idle stretch. Offload: otherwise the cache dies, and the chat's
// old tool output is offloaded once its cache is certainly cold. An unknown or assumed clock never acts, and nothing polls: each keep-alive
// and each edge is one entry of the host's scheduler at the moment it is due.
package promptcache

import (
	"container/list"
	"context"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// remembered is how many sessions the host remembers a missed route and an upgraded tier for, the least recently touched dropped first
const remembered = 1000

// Owner is the agent that holds the chats: it sends a keep-alive on the session's live route, books its usage, names the session's prompt
// and route now, runs an edge action and publishes the session's state. The host never holds a chat's lock while it calls the owner
type Owner interface {
	Replay(ctx context.Context, session string, sent *provider.Sent, cap int) (*provider.Response, provider.Route, error)
	Account(session string, route provider.Route, usage provider.Usage, tier string, event *Event) (float64, bool)
	Witness(session string) Witness
	Act(session, action string)
	Changed(session string)
}

// Host is the prompt cache lifecycle of one agent's chats, with the one scheduler goroutine that fires their keep-alives and edges
type Host struct {
	cfg    *config.Config
	knower transport.Knower
	models *models.Models
	owner  Owner
	routes *Routes
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu    sync.Mutex
	chats map[string]*Chat
	// missed holds the route each session's keep-alives missed on, and upgraded the sessions whose adaptive tier moved to 1h
	missed   *lru[RouteKey]
	upgraded *lru[struct{}]

	// timers guards the queue of due actions the scheduler goroutine sleeps on, and wake tells it a new earliest one was queued
	timers sync.Mutex
	queue  queue
	wake   chan struct{}
}

// New starts the host's scheduler under ctx. Close stops it
func New(ctx context.Context, cfg *config.Config, knower transport.Knower, models *models.Models, owner Owner) *Host {
	ctx, cancel := context.WithCancel(ctx)
	h := &Host{owner: owner, routes: newRoutes(cfg), cfg: cfg, knower: knower, models: models, ctx: ctx, cancel: cancel,
		chats: map[string]*Chat{}, missed: newLRU[RouteKey](remembered), upgraded: newLRU[struct{}](remembered), wake: make(chan struct{}, 1)}
	h.routes.knower = knower
	h.wg.Add(1)
	go h.loop()
	return h
}

// Close stops the scheduler, waits for every keep-alive and edge action it started, and ends every chat's keep-alives. The caller holds
// nothing an Owner method takes, since the actions it waits for call the owner
func (h *Host) Close() {
	h.cancel()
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

// Chat returns the session's chat, made on first use. A session whose keep-alives missed before keeps that miss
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

// Drop releases the session's chat: its keep-alives end, and one still on the wire is booked but changes nothing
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

// Routes returns the profile's store of how each route really caches, whose learned rule the context line names
func (h *Host) Routes() *Routes {
	return h.routes
}

// Carry moves the chat of a session to the session a compaction continued it in, with its missed route and its upgraded tier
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
		replaced.stop("chat replaced by a compacted one", true)
		replaced.mu.Unlock()
	}
	c.mu.Lock()
	c.session = next
	c.mu.Unlock()
}

// Chat is the prompt cache of one session: its clock, its keep-alives, its adaptive tier and its cache edge
type Chat struct {
	mu      sync.Mutex
	session string
	host    *Host
	clock   clock
	// cfg is the session's settings the owner gave with Use, nil for the host's
	cfg *config.Config

	// run is the keep-alive armed now, nil when none is
	run *run
	// inactive is why no keep-alive is armed, logged the reason last logged, and decision the last keep-alive decision
	inactive, logged string
	decision         *Decision
	// inFlight is when the keep-alive still waiting for its reply went out, zero when none is
	inFlight time.Time
	// budget is the current user message's budget of idle keep-alives
	budget *budget
	// spent is the moment the compaction edge decides at once a budget ended, kept until a new user message or a claim; compacted and
	// offloaded latch each edge action once per idle stretch
	spent                *spent
	compacted, offloaded bool
	// marked reports cache markers on the request armed last
	marked bool
	// missed is the route this session's keep-alives missed on, and streak the misses in a row: real ones and any
	missed *RouteKey
	streak [2]int
	// calls counts the requests the turn loop sent and resets the session resets, which a keep-alive armed before either is not current for
	calls, resets int
	// tools reports a batch of tool calls running
	tools bool
	// pace is the pace the owner last told
	pace Pace
	// auto reports the automatic cache duration, adaptive a chat that starts on 5m and moves to 1h, and tier the tier it asks now
	auto, adaptive bool
	tier           string
	// edge is the scheduled edge entry, and tried and triedCold the compaction moment and cold moment an edge entry already offered
	edge      *ticket
	tried     *spent
	triedCold time.Time
	// moved reports the session's live route left the route of the clock's newest reply, as last seen, and triedMoved that an edge entry
	// already offered the offload that makes due
	moved, triedMoved bool
	// dropped reports a chat the owner released
	dropped bool
}

// id returns the session the chat is of now
func (c *Chat) id() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.session
}

// lru is a bounded map of sessions to values, the least recently put dropped first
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
