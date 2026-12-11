package gateway

import (
	"errors"
	"fmt"
	"runtime/debug"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/memlock"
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

// unwound releases the locks the calling goroutine still holds after a recovered panic: the gateway's own, and r's when the step
// worked on a route. A lock of the same name another goroutine holds is given back to it. Whatever else stays held is logged, since
// the chat that shares it may stop responding.
func (g *Gateway) unwound(r *route) {
	held := memlock.Held()
	if len(held) == 0 {
		return
	}
	type owned struct {
		name string
		lock *memlock.Lock
	}
	locks := []owned{{"gateway", g.mu}}
	if r != nil {
		locks = append(locks, owned{"route", r.mu})
	}
	var restore []*memlock.Lock
	for _, own := range locks {
		before := sectionsNamed(held, own.name)
		if before == 0 || !own.lock.Locked() {
			continue
		}
		own.lock.Unlock()
		held = memlock.Held()
		// The lock this goroutine holds is another one of the same name when the count did not drop: the released one belongs to a
		// step running elsewhere, which gets it back below.
		if sectionsNamed(held, own.name) == before {
			restore = append(restore, own.lock)
		}
	}
	for _, lock := range restore {
		lock.Lock()
	}
	if len(held) > 0 {
		log.Error().Strs("held", held).Msg("A recovered panic left locks held that icebath could not release, so a chat may stop responding")
	}
}

// sectionsNamed counts the lock sections in held that belong to a lock called name.
func sectionsNamed(held []string, name string) int {
	count := 0
	for _, section := range held {
		if strings.HasPrefix(section, name+" ") {
			count++
		}
	}
	return count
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
