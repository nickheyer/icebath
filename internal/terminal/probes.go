package terminal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// How long the answer of a slow probe is taken as it is, and how long a read that takes a recent answer is served it at once while one
// probe runs behind it for the next read. A later read waits for a probe, so a refresh a person asks for a moment after the last read
// still asks for real
const (
	probeFresh = time.Second
	probeKept  = 3 * time.Second
)

// Answers of a slow probe of what a place needs, such as whether a daemon answers or a host takes a connection, by what the probe asks.
// One probe of a key runs at a time and the calls that come meanwhile share its answer. It runs with the context that ends as icebath
// stops, so a caller that leaves does not cut it short for the others; an answer is let go once it is too old to be served
type Probes[T any] struct {
	host *Terminal
	mu   sync.Mutex
	by   map[string]*probed[T]
}

// The last answer of one probe and when it came, and what closes once the probe under way answered, nil while none is
type probed[T any] struct {
	answer  T
	at      time.Time
	running chan struct{}
}

// Answers of a probe the host runs until it closes
func NewProbes[T any](host *Terminal) *Probes[T] {
	return &Probes[T]{host: host, by: map[string]*probed[T]{}}
}

// Key of a probe that runs argv in the environment: the same only for the same program, arguments and variables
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

// The answer of the probe the key names. With recent an answer a few seconds old is taken at once, one probe started behind it once it is
// older than a moment; else, or with no such answer, the call waits for a probe, the one under way when there is one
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

// Starts the probe of the entry unless one is under way, answering what closes once it answered; the lock held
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
