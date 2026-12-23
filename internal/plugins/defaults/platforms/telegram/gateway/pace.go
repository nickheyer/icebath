package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Per-chat pacing interval, maximum stored flood cooldown, and typing indicator cooldown.
const (
	paceGap    = time.Second
	quietMost  = 5 * time.Minute
	typingRest = 30 * time.Second
)

// turn serializes outbound API calls for one chat and tracks its flood-wait cooldown.
type turn struct {
	held    bool
	waiting []chan struct{}
	next    time.Time
	quiet   time.Time
}

// hush indicates a chat is temporarily rate-limited by Telegram.
type hush struct {
	left time.Duration
}

func (h *hush) Error() string {
	return fmt.Sprintf("Telegram rate-limited this chat; retry in %s.", strs.Span(h.left))
}

// paced serializes post per chat with at least paceGap between calls and enforces any active flood-wait cooldown.
func (b *bot) paced(ctx context.Context, chat string, post func() error) error {
	b.mu.Lock()
	t := b.turns[chat]
	if t == nil {
		t = &turn{}
		b.turns[chat] = t
	}
	if left := time.Until(t.quiet); left > 0 {
		b.mu.Unlock()
		return &gateway.Later{Err: &hush{left: left}, Until: time.Now().Add(left)}
	}
	if t.held {
		ticket := make(chan struct{})
		t.waiting = append(t.waiting, ticket)
		b.mu.Unlock()
		select {
		case <-ticket:
		case <-ctx.Done():
			b.mu.Lock()
			at := slices.Index(t.waiting, ticket)
			if at >= 0 {
				t.waiting = slices.Delete(t.waiting, at, at+1)
			}
			b.mu.Unlock()
			// If our turn arrived concurrently with context cancellation, pass it to the next waiter.
			if at < 0 {
				b.pass(chat, t)
			}
			return ctx.Err()
		}
	} else {
		t.held = true
		b.mu.Unlock()
	}
	defer b.pass(chat, t)
	b.mu.Lock()
	wait := time.Until(t.next)
	b.mu.Unlock()
	if wait > 0 && !wire.Sleep(ctx, wait) {
		return ctx.Err()
	}
	b.mu.Lock()
	left := time.Until(t.quiet)
	t.next = time.Now().Add(paceGap)
	b.mu.Unlock()
	if left > 0 {
		return &gateway.Later{Err: &hush{left: left}, Until: time.Now().Add(left)}
	}
	err := post()
	if refused, ok := errors.AsType[*failure](err); ok && refused.Code == http.StatusTooManyRequests {
		until := time.Now().Add(min(max(time.Duration(refused.RetryAfter)*time.Second, time.Second), quietMost))
		b.mu.Lock()
		t.quiet = until
		b.mu.Unlock()
		return &gateway.Later{Err: err, Until: until}
	}
	return err
}

// pass wakes the next queued caller for chat or releases the turn and prunes idle entries.
func (b *bot) pass(chat string, t *turn) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(t.waiting) > 0 {
		next := t.waiting[0]
		t.waiting = t.waiting[1:]
		close(next)
		return
	}
	t.held = false
	now := time.Now()
	for key, each := range b.turns {
		if !each.held && len(each.waiting) == 0 && !now.Before(each.next) && !now.Before(each.quiet) {
			delete(b.turns, key)
		}
	}
}

// resting reports whether typing indicators are temporarily suppressed for chat due to a recent transient error.
func (b *bot) resting(chat string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	until, ok := b.rests[chat]
	if ok && !time.Now().Before(until) {
		delete(b.rests, chat)
		return false
	}
	return ok
}

// typed updates the typing indicator cooldown for chat based on the sendChatAction result.
func (b *bot) typed(chat string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	refused, ok := errors.AsType[*failure](err)
	switch {
	case err == nil, ok && refused.Code != http.StatusTooManyRequests && refused.Code < 500:
		delete(b.rests, chat)
	case ok && refused.RetryAfter > 0:
		b.rests[chat] = time.Now().Add(min(max(time.Duration(refused.RetryAfter)*time.Second, time.Second), quietMost))
	default:
		b.rests[chat] = time.Now().Add(typingRest)
	}
}
