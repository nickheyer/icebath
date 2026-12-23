package terminal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Cache durations for slow backend probes: fresh results are returned immediately;
// stale results within probeKept trigger a background refresh.
const (
	probeFresh = time.Second
	probeKept  = 3 * time.Second
)

// Probes deduplicates and caches concurrent backend prerequisite probes using the terminal's lifetime context.
type Probes[T any] struct {
	host *Terminal
	mu   sync.Mutex
	by   map[string]*probed[T]
}

// probed stores the cached result and in-flight completion channel for one probe key.
type probed[T any] struct {
	answer  T
	at      time.Time
	running chan struct{}
}

// NewProbes creates a probe cache bound to host's lifetime context.
func NewProbes[T any](host *Terminal) *Probes[T] {
	return &Probes[T]{host: host, by: map[string]*probed[T]{}}
}

// ProbeKey hashes argv and env into a cache key.
func ProbeKey(argv []string, env map[string]string) string {
	hash := sha256.New()
	for _, part := range argv {
		hash.Write([]byte(part))
		hash.Write([]byte{0})
	}
	hash.Write([]byte{1})
	for _, entry := range proc.Environ(env) {
		hash.Write([]byte(entry))
		hash.Write([]byte{0})
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// Ask returns a cached result when recent is true and age < probeKept (refreshing asynchronously after probeFresh),
// or runs and awaits the probe.
func (p *Probes[T]) Ask(key string, recent bool, run func(ctx context.Context) T) T {
	p.mu.Lock()
	now := time.Now()
	for other, entry := range p.by {
		if entry.running == nil && now.Sub(entry.at) >= probeKept {
			delete(p.by, other)
		}
	}
	entry := p.by[key]
	if entry == nil {
		entry = &probed[T]{}
		p.by[key] = entry
	}
	if age := now.Sub(entry.at); recent && !entry.at.IsZero() && age < probeKept {
		if age >= probeFresh {
			p.start(entry, run)
		}
		answer := entry.answer
		p.mu.Unlock()
		return answer
	}
	done := p.start(entry, run)
	p.mu.Unlock()
	<-done
	p.mu.Lock()
	defer p.mu.Unlock()
	return entry.answer
}

// start launches the probe goroutine under p.mu unless one is already running.
func (p *Probes[T]) start(entry *probed[T], run func(ctx context.Context) T) chan struct{} {
	if entry.running != nil {
		return entry.running
	}
	done := make(chan struct{})
	entry.running = done
	ctx := context.Background()
	if p.host != nil {
		ctx = p.host.ctx
	}
	go func() {
		answer := run(ctx)
		p.mu.Lock()
		entry.answer, entry.at, entry.running = answer, time.Now(), nil
		p.mu.Unlock()
		close(done)
	}()
	return done
}
