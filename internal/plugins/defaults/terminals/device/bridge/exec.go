package bridge

import (
	"context"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	devicev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/device/v1"
)

// NotRunPrefix opens the output of an exec the user's computer never ran (refused, no grant, nothing answered). A process's own output
// never comes back with it.
const NotRunPrefix = "[the user's computer did not run this"

// NotRunCode is the exit code of an exec the client refused or could not start.
const NotRunCode = 126

// Command is one shell script for the user's computer.
type Command struct {
	// Names the exec for Cancel.
	ID     string
	Script string
	Login  bool
	// Zero means the longest an exec may ask for.
	Timeout time.Duration
	Stdin   *string
}

// Grant returns the grant an exec made under ctx starts with, and how to ask again when the client refused it as unknown: inside a
// device="user" call the call's own grant, asked again by the call; outside one the route's standing grant, else a fresh one asked for
// now, before the command's timer starts, because a poll allows seconds while a consent prompt waits for the user.
func (r *Route) Grant(ctx context.Context) (string, func(ctx context.Context) string) {
	if b := bindingOf(ctx); b != nil && b.route == r {
		if current := b.call.current(); current != "" {
			return current, b.call.reauthorize
		}
	}
	if standing := r.grants.standing(); standing != "" {
		return standing, r.renewStanding
	}
	return r.renewStanding(ctx), r.renewStanding
}

// Exec runs c on the user's computer under grant and returns its combined output and exit code. A grant the client refused as unknown,
// as after a client restart, is asked for once more through renew; that question is withdrawn when the command stops meanwhile. A
// command stopped before it was sent never starts late. An exec the client did not run returns NotRunCode with output that begins with
// NotRunPrefix.
func (r *Route) Exec(ctx context.Context, c Command, grant string, renew func(ctx context.Context) string, stopped <-chan struct{}) (string, int) {
	seconds := int64(execMost)
	if c.Timeout > 0 {
		seconds = max(1, min(int64((c.Timeout+time.Second-1)/time.Second), execMost))
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-stopped:
			cancel()
		case <-ctx.Done():
		}
	}()
	for attempt := range 2 {
		select {
		case <-stopped:
			return NotRunPrefix + ": it was stopped before it started]", NotRunCode
		default:
		}
		if grant == "" {
			return NotRunPrefix + ": it has not allowed this action]", NotRunCode
		}
		exec := &devicev1.ExecRequest{ExecId: c.ID, Grant: grant, Command: c.Script, Login: c.Login, TimeoutSeconds: int32(seconds),
			Stdin: c.Stdin}
		answer, err := r.ask(ctx, &devicev1.Ask{Request: &devicev1.Ask_Exec{Exec: exec}}, time.Duration(seconds)*time.Second+execGrace)
		if err != nil {
			if err.Code == codeDenied {
				// The client forgot it (a restart, a setting change).
				r.grants.drop(grant)
				if attempt == 0 {
					grant = renew(ctx)
					continue
				}
			}
			return NotRunPrefix + ": " + err.Message + "]", NotRunCode
		}
		result := answer.GetExec()
		if result == nil {
			return NotRunPrefix + ": its app gave no result]", NotRunCode
		}
		output, cut := tailOf(result.GetOutput(), outputMost)
		if cut || result.GetTruncated() {
			output = "[earlier output was cut by the user's app]\n" + output
		}
		return output, int(result.GetExitCode())
	}
	return NotRunPrefix + "]", NotRunCode
}

// Most output one exec answer may carry, in bytes: a client keeps the last 1 MiB, and an answer past it keeps only its tail here too.
const outputMost = 1 << 20

// tailOf returns the last limit bytes of text, starting on a whole character, and whether anything was cut.
func tailOf(text string, limit int) (string, bool) {
	if len(text) <= limit {
		return text, false
	}
	text = text[len(text)-limit:]
	for i := 0; i < utf8.UTFMax && i < len(text); i++ {
		if utf8.RuneStart(text[i]) {
			return text[i:], true
		}
	}
	return text, true
}

// Cancel kills exec id and its process tree on the user's computer. Nothing answering means it is gone with its window or already done.
func (r *Route) Cancel(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), cancelWait)
	defer cancel()
	ask := &devicev1.Ask{Request: &devicev1.Ask_Cancel{Cancel: &devicev1.CancelRequest{ExecId: id}}}
	if _, err := r.ask(ctx, ask, cancelWait); err != nil {
		log.Debug().Str("reason", err.Message).Msg("Cancelling a command on the user's computer got no answer")
	}
}

// Unasked reports whether a command run under ctx would start on the user's computer without asking the user: the device is connected,
// and ctx belongs to a device="user" call that still holds its grant or the route holds a standing one.
func (r *Route) Unasked(ctx context.Context) bool {
	if !r.Connected() {
		return false
	}
	if b := bindingOf(ctx); b != nil && b.route == r && b.call.current() != "" {
		return true
	}
	return r.grants.standing() != ""
}

// Unreached reports whether a command's output and exit code are the client's refusal or silence, not the command's own output: a
// background poll that got it never reached the process.
func Unreached(output string, code int) bool {
	return code == NotRunCode && strings.HasPrefix(strings.TrimLeftFunc(output, unicode.IsSpace), NotRunPrefix)
}
