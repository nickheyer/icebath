package hooks

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	hooksconfig "github.com/lotekrelay/icebath/v2/internal/hooks/config"
)

// Maximum queued events per stream observer before dropping the oldest event.
const streamQueue = 1024

// streams manages per-callback worker goroutines so slow stream observers do not block replies.
type streams struct {
	mu      sync.Mutex
	workers map[slot]*worker
}

type worker struct {
	events chan queued
	done   chan struct{}
}

// queued pairs a stream event with its turn context for asynchronous delivery.
type queued struct {
	ctx   context.Context
	hook  Hook
	event Event
	stop  bool
}

// Stream enqueues event for each callback registered on its point in arrival order, returning true if at least one accepted it.
func (h *Hooks) Stream(ctx context.Context, cfg *config.Config, event Event) bool {
	if h == nil {
		return false
	}
	hooks := h.set(cfg, event.Point())
	live := map[slot]bool{}
	for _, hook := range hooks {
		live[slot{point: event.Point(), name: hook.Name}] = true
	}
	h.streams.mu.Lock()
	var stale []*worker
	for key, w := range h.streams.workers {
		if key.point == event.Point() && !live[key] {
			stale = append(stale, w)
			delete(h.streams.workers, key)
		}
	}
	taken := false
	for _, hook := range hooks {
		key := slot{point: event.Point(), name: hook.Name}
		w := h.streams.workers[key]
		if w == nil || w.exited() {
			w = &worker{events: make(chan queued, streamQueue), done: make(chan struct{})}
			h.streams.workers[key] = w
			go h.observe(key, w)
		}
		if w.put(queued{ctx: context.WithoutCancel(ctx), hook: hook, event: event}) {
			taken = true
		} else {
			log.Debug().Msg("plugin stream hook queue full after drop-oldest: " + event.Point() + " callback=" + hook.Name)
		}
	}
	h.streams.mu.Unlock()
	for _, w := range stale {
		w.put(queued{stop: true})
		select {
		case <-w.done:
		case <-time.After(200 * time.Millisecond):
		}
	}
	return taken
}

// Maximum time Close waits for stream observers to drain queued events.
const streamDrain = 2 * time.Second

// Close cancels session callbacks still running in the background, drains stream observer queues up to streamDrain and closes registered
// closers on shutdown.
func (h *Hooks) Close() error {
	h.end()
	h.streams.mu.Lock()
	workers := slices.Collect(maps.Values(h.streams.workers))
	h.streams.workers = map[slot]*worker{}
	h.streams.mu.Unlock()
	until := time.Now().Add(streamDrain)
	for _, w := range workers {
		select {
		case w.events <- queued{stop: true}:
		case <-w.done:
		case <-time.After(time.Until(until)):
		}
	}
	for _, w := range workers {
		select {
		case <-w.done:
		case <-time.After(time.Until(until)):
		}
	}
	return h.Registry.Close()
}

// StreamsReasoning reports whether hooks.stream_reasoning is enabled and a StreamDelta hook is registered.
func (h *Hooks) StreamsReasoning(cfg *config.Config) bool {
	return cfg.GetBool(hooksconfig.StreamReasoning) && h.Has(cfg, StreamDelta)
}

// observe processes queued events for a single stream callback until stopped.
func (h *Hooks) observe(key slot, w *worker) {
	defer close(w.done)
	for item := range w.events {
		if item.stop {
			return
		}
		if _, err := run(item.ctx, item.hook, item.event); err != nil {
			h.report(key.point, key.name, item.event, err)
		}
	}
}

func (w *worker) exited() bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

// put enqueues item, dropping the oldest queued item once if the channel is full.
func (w *worker) put(item queued) bool {
	select {
	case w.events <- item:
		return true
	default:
	}
	select {
	case <-w.events:
	default:
	}
	select {
	case w.events <- item:
		return true
	default:
		return false
	}
}
