package gateway

import (
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/memlock"
)

// The chat app service runs every profile's chats in one process, beside every other session icebath serves. A panic while one
// message, one session event or one timer is handled, in icebath's own code or in a chat app plugin it calls, is therefore recovered
// where that one piece of work began: it is written to the error log with its stack, that message or event alone is given up, and
// every other chat keeps running.

// crashStack caps the stack trace one recovered panic writes to the log.
const crashStack = 64 << 10

// errCrashed is reported through Message.Taken for a message whose handling panicked, so a transport that redelivers keeps it.
var errCrashed = errors.New("icebath hit an internal error while handling the message and kept running.")

// crashed writes a recovered panic and its stack to the error log, where /logs reads it with secrets masked. Locks of the chat app
// service the panicking step left held are released, so the chats that share them do not stop with it, and r is the route the step
// worked on, nil when it had none.
func (g *Gateway) crashed(link *Link, r *route, doing string, p any) {
	stack := debug.Stack()
	if len(stack) > crashStack {
		stack = stack[:crashStack]
	}
	event := log.Error()
	if link != nil {
		event = event.Str("app", link.Platform.Name).Str("profile", link.Profile())
	}
	event.Str("doing", doing).Str("panic", fmt.Sprint(p)).Bytes("stack", stack).
		Msg("Recovered a panic in the chat app service; only the step that hit it failed")
	g.unwound(r)
}

// Releases any gateway or route locks still held by the calling goroutine after a recovered panic without touching locks held by
// other goroutines, logging any remaining locks that could not be cleared.
func (g *Gateway) unwound(r *route) {
	if len(memlock.Held()) == 0 {
		return
	}
	if r != nil && r.mu != nil {
		r.mu.UnlockIfHeld()
	}
	if g.mu != nil {
		g.mu.UnlockIfHeld()
	}
	held := memlock.Held()
	if len(held) > 0 && g.mu != nil && slices.ContainsFunc(held, func(s string) bool { return strings.HasPrefix(s, "route ") }) {
		g.mu.Lock()
		routes := make([]*route, 0, len(g.routes))
		for _, other := range g.routes {
			routes = append(routes, other)
		}
		g.mu.Unlock()
		for _, other := range routes {
			if other != nil && other.mu != nil {
				other.mu.UnlockIfHeld()
			}
		}
		held = memlock.Held()
	}
	if len(held) > 0 {
		log.Error().Strs("held", held).Msg("A recovered panic left locks held that icebath could not release, so a chat may stop responding")
	}
}

// spared is deferred by a goroutine of the chat app service that works for no single message. A panic there is written to the log
// instead of ending the process.
func (g *Gateway) spared(link *Link, doing string) {
	if p := recover(); p != nil {
		g.crashed(link, nil, doing, p)
	}
}

// sparedOn is deferred by a step that works on r's chat. A panic there releases the route's lock if the step left it held and is
// written to the log instead of ending the process.
func (g *Gateway) sparedOn(link *Link, r *route, doing string) {
	if p := recover(); p != nil {
		g.crashed(link, r, doing, p)
	}
}
