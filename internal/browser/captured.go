package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ErrCaptureGone reports a captured DevTools connection that is no longer its supervisor's live one, because the supervisor reconnected,
// stopped or was replaced. A captured handle never moves to a newer connection, so the caller captures again.
var ErrCaptureGone = errors.New("The captured browser connection is gone. Capture it again.")

// Pinner owns captured connections and reports whether one is still its live connection.
type Pinner interface {
	Pins(conn *DevTools) bool
}

// Capturer is a registrant that can pin a task's running browser supervisor for trusted in-process plugins.
type Capturer interface {
	Capture(task string) (*Captured, error)
}

// Captured is a DevTools channel pinned to one supervisor connection and to the page session attached on it at capture time. A later
// tab focus on the supervisor does not change Page. It grants nothing new: in-process plugins can already reach the supervisor, and the
// handle runs no origin, consent or target ownership checks of its own.
type Captured struct {
	Task string
	CDP  string
	// Page is the default page session attached when the handle was captured.
	Page  string
	conn  *DevTools
	owner Pinner
}

// NewCaptured pins conn, owned by owner, for task.
func NewCaptured(owner Pinner, conn *DevTools, task, cdp, page string) *Captured {
	return &Captured{Task: task, CDP: cdp, Page: page, conn: conn, owner: owner}
}

// Valid reports whether the captured connection is still the supervisor's live one.
func (c *Captured) Valid() bool { return c.conn.Alive() && c.owner.Pins(c.conn) }

// Call sends method on the captured connection and returns the raw result. An empty session targets the browser endpoint; pass Page, or a
// session attached on this connection, for page domains. A positive timeout bounds the wait including admission; zero keeps a late reply
// until ctx ends or the connection closes, for a consumer that must not lose it. before, when set, runs immediately before the send and
// refuses it by returning an error. A reply lost to a dropped connection is ErrCaptureGone; a protocol error on a live one passes through.
func (c *Captured) Call(ctx context.Context, method string, params any, session string, timeout time.Duration,
	before func() error) (json.RawMessage, error) {
	if timeout < 0 {
		return nil, errors.New("A captured browser call needs a positive timeout, or zero to wait for the reply.")
	}
	if !c.Valid() {
		return nil, ErrCaptureGone
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if before != nil {
		if err := before(); err != nil {
			return nil, err
		}
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("The captured browser call %s expired before it was sent.", method)
	}
	if !c.Valid() {
		return nil, ErrCaptureGone
	}
	raw, err := c.conn.Call(ctx, method, params, session)
	if err == nil {
		return raw, nil
	}
	if !c.Valid() {
		return nil, ErrCaptureGone
	}
	if errors.Is(err, context.DeadlineExceeded) && timeout > 0 {
		return nil, fmt.Errorf("The browser did not answer %s within %s.", method, timeout)
	}
	return nil, err
}

// Capture pins the running browser supervisor for task, never starting, reconnecting or refocusing one.
func (b *Browser) Capture(task string) (*Captured, error) {
	for _, registrant := range b.registrants {
		if capturer, ok := registrant.(Capturer); ok {
			return capturer.Capture(task)
		}
	}
	return nil, fmt.Errorf("No browser supervisor is running for task %q. %w", task, ErrCaptureGone)
}
