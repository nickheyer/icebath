package transport

import (
	"fmt"
	"runtime/debug"

	"github.com/rs/zerolog/log"
)

// crashStack caps the stack trace one recovered panic writes to the log.
const crashStack = 64 << 10

// CrashError is the error a provider request ends with when icebath's own code reading the reply panicked. The panic is recovered and
// its stack written to the error log, so only that request fails and icebath and every other session keep running.
type CrashError struct {
	// Doing names the step that panicked, in words that complete "while ...".
	Doing string
	// Value is the recovered panic value. It goes to the log, never to the person.
	Value any
}

func (e *CrashError) Error() string {
	return "icebath hit an internal error while " + e.Doing + " and kept running. Type /logs --level error to see what failed."
}

// Crashed writes a recovered panic and its stack to the error log, where /logs reads it with secrets masked, and returns the error the
// request ends with.
func Crashed(doing string, p any) *CrashError {
	stack := debug.Stack()
	if len(stack) > crashStack {
		stack = stack[:crashStack]
	}
	log.Error().Str("doing", doing).Str("panic", fmt.Sprint(p)).Bytes("stack", stack).
		Msg("Recovered a panic in a provider request; only that request failed")
	return &CrashError{Doing: doing, Value: p}
}

// Recovered is deferred by a goroutine whose panic has no request to end, such as a watchdog timer, a cleanup sweep or a process
// reaper: the panic and its stack are written to the log instead of ending the process.
func Recovered(doing string) {
	if p := recover(); p != nil {
		Crashed(doing, p)
	}
}
