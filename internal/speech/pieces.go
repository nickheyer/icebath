package speech

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Buffer byte cap and reader timeouts for streamed PCM piece queues.
const (
	piecesHeld  = 2 << 20
	piecesFirst = 30 * time.Second
	piecesStall = 10 * time.Second
)

// Pieces coordinates ordered playback of numbered PCM audio chunks produced concurrently.
// Producers block when buffered bytes reach limit; duplicate or out-of-range chunks and writes after Stop are dropped.
type Pieces struct {
	rate  int
	limit int
	// Maximum wait for the initial piece and between subsequent pieces.
	first, stall time.Duration
	mu           sync.Mutex
	// Next expected sequence index, out-of-order buffered pieces, and total buffered bytes.
	next  int
	held  map[int][]byte
	bytes int
	// Total piece count set on End (-1 while open) and any producer error.
	count  int
	failed error
	// Whether playback was stopped early and whether a producer timeout caused the stop.
	stopped, stalled bool
	// Closed and replaced on state changes to wake waiting producers or readers.
	changed chan struct{}
	// Closed once all pieces are played or playback stops.
	done chan struct{}
	over sync.Once
}

// NewPieces creates an ordered PCM chunk queue at rate, applying default buffer limit and timeouts when zero.
func NewPieces(rate, limit int, first, stall time.Duration) *Pieces {
	if limit <= 0 {
		limit = piecesHeld
	}
	if first <= 0 {
		first = piecesFirst
	}
	if stall <= 0 {
		stall = piecesStall
	}
	return &Pieces{rate: rate, limit: limit, first: first, stall: stall, held: map[int][]byte{}, count: -1, changed: make(chan struct{}),
		done: make(chan struct{})}
}

// wake broadcasts state changes to waiting goroutines. Caller must hold p.mu.
func (p *Pieces) wake() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// finish closes p.done once. Caller must hold p.mu.
func (p *Pieces) finish() {
	p.over.Do(func() { close(p.done) })
}

// ended reports whether p.done is closed. Caller must hold p.mu.
func (p *Pieces) ended() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// Put inserts zero-based chunk number, blocking if buffered bytes exceed limit (unless number is next).
// Returns false if playback ended, number is invalid/past End count, or ctx is cancelled.
func (p *Pieces) Put(ctx context.Context, number int, pcm []byte) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		switch {
		case p.ended() || p.count >= 0 && number >= p.count || number < 0:
			return false
		case number < p.next || p.held[number] != nil:
			return true
		case number == p.next || p.bytes+len(pcm) <= p.limit:
			p.held[number] = append([]byte(nil), pcm...)
			p.bytes += len(pcm)
			p.wake()
			return true
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			p.mu.Lock()
			return false
		}
		p.mu.Lock()
	}
}

// End marks the total piece count and optional producer error; buffered pieces below count still play before err is returned.
func (p *Pieces) End(count int, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.count >= 0 || p.ended() {
		return
	}
	p.count, p.failed = max(count, 0), err
	for number, piece := range p.held {
		if number >= p.count {
			p.bytes -= len(piece)
			delete(p.held, number)
		}
	}
	p.wake()
}

// Stop cancels playback immediately and discards any buffered or subsequent pieces.
func (p *Pieces) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.halt(false)
}

// halt stops playback, recording whether a timeout caused it. Caller must hold p.mu.
func (p *Pieces) halt(stalled bool) {
	if p.ended() {
		return
	}
	p.stopped, p.stalled = true, stalled
	clear(p.held)
	p.bytes = 0
	p.finish()
	p.wake()
}

// Done returns a channel closed when playback completes or stops.
func (p *Pieces) Done() <-chan struct{} { return p.done }

// Stopped reports whether playback stopped early and whether a producer timeout caused the stop.
func (p *Pieces) Stopped() (stopped, stalled bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stopped, p.stalled
}

// Rate returns the PCM sample rate in Hz.
func (p *Pieces) Rate() int { return p.rate }

// take waits up to wait for the next sequential piece, returning (nil, false, err) on completion, error, or timeout.
func (p *Pieces) take(wait time.Duration, first bool) ([]byte, bool, error) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		if piece, ok := p.held[p.next]; ok && !p.ended() {
			delete(p.held, p.next)
			p.bytes -= len(piece)
			p.next++
			p.wake()
			return piece, true, nil
		}
		switch {
		case p.ended():
			return nil, false, nil
		case p.count >= 0 && p.next >= p.count:
			p.finish()
			p.wake()
			return nil, false, p.failed
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
			p.mu.Lock()
		case <-timer.C:
			p.mu.Lock()
			p.halt(true)
			if first {
				return nil, false, fmt.Errorf("voice produced no audio within %s", strs.Span(wait))
			}
			return nil, false, nil
		}
	}
}

// PCM returns an ordered PCM stream that stops the queue when exhausted, failed, stalled, or closed by the reader.
func (p *Pieces) PCM() *PCM {
	return &PCM{Rate: p.rate, Stop: p.Stop, Chunks: func(yield func([]byte, error) bool) {
		defer p.Stop()
		for first := true; ; first = false {
			wait := p.stall
			if first {
				wait = p.first
			}
			piece, more, err := p.take(wait, first)
			if err != nil {
				yield(nil, err)
				return
			}
			if !more || !yield(piece, nil) {
				return
			}
		}
	}}
}
