package speech

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Bytes of PCM the pieces hold before a voice waits, and the waits of a reader when a voice gives none: for the first piece, and for each
// piece after it
const (
	piecesHeld  = 2 << 20
	piecesFirst = 30 * time.Second
	piecesStall = 10 * time.Second
)

// Speech a voice hands over in numbered pieces as it makes them, played in their order whatever order they come in. The voice waits while
// the pieces held come to the limit of bytes, so a fast voice never fills memory; a piece played or held already is dropped, as is every
// piece once the pieces were stopped, such as when the person cut the speech; a voice that sends nothing for the stall ends the speech with
// what was said
type Pieces struct {
	rate  int
	limit int
	// Longest the reader waits for the first piece, and for each piece after it
	first, stall time.Duration
	mu           sync.Mutex
	// Number of the piece played next, the pieces that came before their turn by number, and the bytes they hold
	next  int
	held  map[int][]byte
	bytes int
	// Pieces the voice made in all once it ended, -1 before, and why it failed
	count  int
	failed error
	// Stopped before every piece was played, and whether a stall of the voice stopped them
	stopped, stalled bool
	// Closed and made again at each change, waking whoever waits on it
	changed chan struct{}
	// Closed once the pieces are over: every one played, or stopped
	done chan struct{}
	over sync.Once
}

// Numbered pieces of PCM at the rate, holding at most limit bytes before the voice waits, the reader waiting at most first for the first
// piece and stall for each piece after it; a limit or a wait of zero takes the host's own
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

// Wakes whoever waits on a change; the lock held
func (p *Pieces) wake() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// Marks the pieces over; the lock held
func (p *Pieces) finish() {
	p.over.Do(func() { close(p.done) })
}

// Whether the pieces are over, played or stopped; the lock held
func (p *Pieces) ended() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// Hands over the piece of the number, from 0, waiting while the pieces held come to the limit unless it is the one played next, which is
// always taken so the speech goes on. A piece played or held already is dropped and the voice goes on; false once the pieces are over, a
// piece past the count the voice ended with, or the context ended, the piece dropped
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

// Says the voice made count pieces in all, and why it failed when it did: those before the count are still played, then the failure is
// the reader's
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

// Stops the pieces before the end, what is held dropped and every piece put after it too; nothing once they are over
func (p *Pieces) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.halt(false)
}

// Stops the pieces, and says whether a stall did; the lock held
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

// Closed once the pieces are over: every one played, or stopped
func (p *Pieces) Done() <-chan struct{} { return p.done }

// Whether the pieces were stopped before every one was played, and whether the voice stalled
func (p *Pieces) Stopped() (stopped, stalled bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stopped, p.stalled
}

// Rate of the PCM
func (p *Pieces) Rate() int { return p.rate }

// The piece played next once it came, waiting at most the wait: false when the pieces are over, with the voice's failure when it failed,
// or with why the first piece never came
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
				return nil, false, fmt.Errorf("the voice said nothing within %s", strs.Span(wait))
			}
			return nil, false, nil
		}
	}
}

// The pieces as PCM at their rate, played in their order as they come; the speech ends at the last piece, at the failure of the voice, at a
// stall with what was said, or once the reader stops, which stops the pieces as letting go of the PCM does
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
