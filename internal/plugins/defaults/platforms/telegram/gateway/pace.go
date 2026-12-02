package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Least time between two posts in one chat, as Telegram lets a bot post about once a second there, the longest Telegram may have the bot
// leave a chat alone that is kept to, and how long a chat whose typing failed in a way that passes is shown no typing
const (
	paceGap    = time.Second
	quietMost  = 5 * time.Minute
	typingRest = 30 * time.Second
)

// One chat's turn at being posted to: whether a post holds it, the posts waiting for it in the order they came, when the next post may
// go, and until when Telegram asked the bot to leave the chat alone
type turn struct {
	held    bool
	waiting []chan struct{}
	next    time.Time
	quiet   time.Time
}

// Why nothing was posted in a chat Telegram asked the bot to leave alone for a while, which the host tries again after
type hush struct {
	left time.Duration
}

func (h *hush) Error() string {
	return fmt.Sprintf("Telegram asked the bot to wait %s before it writes in this chat again.", strs.Span(h.left))
}

// Posts in the chat in its turn: after the posts asked for before it, first come first served, and a second after the last one went. A
// chat Telegram asked the bot to leave alone is not posted to until then, and a flood wait Telegram asks for that the call did not sit
// out keeps the chat so for as long. Either is a failure the host tries again only once that wait is over, so what it changes often, such
// as the lines of tool progress, waits for the next change rather than taking the chat for one that takes no change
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
			// The turn came as the wait ended, so it goes to the next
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

// Hands the chat's turn to the post that waited longest, and lets go of the turns of chats nothing waits for that may be posted to at once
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

// Whether the chat is shown no typing now, as showing it failed lately in a way that passes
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

// Notes how showing typing in the chat went: a failure that passes, such as Telegram asking for a wait or being out of reach, leaves the
// chat without typing for a while, as long as Telegram asked; anything else shows it again from the next time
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
