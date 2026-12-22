package icebath

import (
	"context"
	"errors"
	"slices"
	"sync"
	"unicode/utf8"
)

// PresenceIDMost is the longest session ID an activity report names, in characters: the server takes a longer one as no evidence, so
// Presence leaves it out.
const PresenceIDMost = 256

// Presence sends a window's activity reports to the server the client reaches (ServerService.Activity) in order, from one goroutine: one
// report at a time, and once a report went out, the newest of those that waited meanwhile, so an older report never lands after a newer
// one. A report equal to the one under way, or to the last one sent when none is under way, replaces the one that waits with nothing:
// the server holds it already, or once the report under way lands. After the client reached another server, which knows nothing of the
// window yet, the newest report goes out again there. Each report names at most PresenceSessionsMost sessions, and no session ID longer
// than PresenceIDMost.
type Presence struct {
	c      *Client
	failed func(error)
	mu     sync.Mutex
	// waiting is the newest report not sent yet, nil when none waits, going the report under way, nil when none is, sent the last
	// report the server took, and asked the newest report the program asked for, which the next server the client reaches gets
	waiting, going, sent, asked *Activity
	// again is set when the newest report asked for is the one under way, which then goes out again should it fail
	again bool
	wake  chan struct{}
	done  chan struct{}
}

// Presence starts the window's activity reporter, which runs until ctx ends or the client closes. failed, when not nil, is called on
// the reporter's goroutine with the error of each report the server refused or that did not reach it, which the next report or the next
// server the client reaches makes good.
func (c *Client) Presence(ctx context.Context, failed func(error)) *Presence {
	p := &Presence{c: c, failed: failed, wake: make(chan struct{}, 1), done: make(chan struct{})}
	go p.run(ctx)
	return p
}

// Report queues activity to be sent: it returns at once, and the reporter sends it after the report under way, unless a newer one
// replaces it first.
func (p *Presence) Report(activity Activity) {
	kept := presenceOf(activity)
	p.mu.Lock()
	// The server holds the report under way once it lands, and the last one sent while none is under way.
	held := p.sent
	if p.going != nil {
		held = p.going
	}
	p.waiting, p.again, p.asked = &kept, false, &kept
	if held != nil && sameActivity(*held, kept) {
		p.waiting, p.again = nil, p.going != nil
	}
	p.mu.Unlock()
	p.poke()
}

// Done is closed once the reporter ended.
func (p *Presence) Done() <-chan struct{} {
	return p.done
}

// Wait waits until the reporter ended.
func (p *Presence) Wait() {
	<-p.done
}

// poke wakes the reporter without waiting for it.
func (p *Presence) poke() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// run sends the waiting reports one at a time until ctx ends or the client closes, and the last report again each time the client
// reaches another server.
func (p *Presence) run(ctx context.Context) {
	defer close(p.done)
	// entered is taken once and again only after it closed, so a move while a report goes out is not missed.
	entered := p.c.enteredNext()
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.c.life.Done():
			return
		case <-p.wake:
		case <-entered:
			entered = p.c.enteredNext()
			// The server the client reaches now knows nothing of the window, so the newest report goes out again there.
			p.mu.Lock()
			if p.waiting == nil && p.asked != nil {
				newest := *p.asked
				p.waiting = &newest
			}
			p.sent = nil
			p.mu.Unlock()
		}
		for {
			p.mu.Lock()
			next := p.waiting
			p.waiting, p.going, p.again = nil, next, false
			p.mu.Unlock()
			if next == nil {
				break
			}
			err := p.c.Report(ctx, *next)
			p.mu.Lock()
			if err == nil {
				p.sent = next
			} else if p.again {
				// The report that failed is the newest one asked for, so it goes out again.
				p.waiting = next
			}
			p.going, p.again = nil, false
			p.mu.Unlock()
			switch {
			case ctx.Err() != nil, errors.Is(err, ErrClosed):
				return
			case err != nil && p.failed != nil:
				p.failed(err)
			}
		}
	}
}

// presenceOf returns activity as a report sends it: the first PresenceSessionsMost session IDs that the server takes, and the window's
// own idle measure when it names none.
func presenceOf(activity Activity) Activity {
	kept := activity
	kept.Sessions = nil
	for _, id := range activity.Sessions {
		if id == "" || utf8.RuneCountInString(id) > PresenceIDMost {
			continue
		}
		if kept.Sessions = append(kept.Sessions, id); len(kept.Sessions) == PresenceSessionsMost {
			break
		}
	}
	if kept.Basis == "" {
		kept.Basis = BasisWindow
	}
	kept.Idle = max(kept.Idle, 0)
	return kept
}

// sameActivity reports whether two reports say the same.
func sameActivity(a, b Activity) bool {
	return slices.Equal(a.Sessions, b.Sessions) && a.Idle == b.Idle && a.Basis == b.Basis && a.Silent == b.Silent && a.Away == b.Away
}

// enteredNext returns what is closed the next time the client reaches another server.
func (c *Client) enteredNext() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.entered
}

// enteredAnother tells whatever follows the server the client reaches that it reaches another one now.
func (c *Client) enteredAnother() {
	c.mu.Lock()
	defer c.mu.Unlock()
	close(c.entered)
	c.entered = make(chan struct{})
}
