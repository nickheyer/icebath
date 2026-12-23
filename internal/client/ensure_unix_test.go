//go:build unix

package client

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/server"
)

// olderAt is the identity a ready server answers for the settings folder dir when an older icebath left it running, listening at
// address.
func olderAt(dir, address string) server.Identity {
	identity := readyAt(dir, address)
	identity.Protocol = server.ControlProtocol - 1
	return identity
}

// looked answers every control request with identity, counting the requests into looks.
func looked(t *testing.T, identity server.Identity, looks *atomic.Int32) func(server.ControlRequest) []byte {
	t.Helper()
	line := answered(t, identity)
	return func(server.ControlRequest) []byte {
		looks.Add(1)
		return line
	}
}

// The waits in these tests are for answers that come at once, so each is far longer than any look takes on a busy computer: a verdict
// that comes only once a wait ran out says so, and none of them depends on how fast the computer runs.

func TestEnsureRetiresAServerAnOlderIcebathLeftRunning(t *testing.T) {
	t.Run("the current server takes the folder over", func(t *testing.T) {
		dir := lone(t)
		older := olderAt(dir, "127.0.0.1:7781")
		current := readyAt(dir, "127.0.0.1:7782")
		current.Instance = "instance-b"
		oldLine, newLine := answered(t, older), answered(t, current)
		var retired atomic.Bool
		channel(t, dir, func(server.ControlRequest) []byte {
			if retired.Load() {
				return newLine
			}
			return oldLine
		})
		var w waits
		var retires atomic.Int32
		verdict := Ensure(t.Context(), dir, Ensuring{Wait: time.Minute, Waiting: w.waiting,
			Retire: func(ctx context.Context, pid int) error {
				retires.Add(1)
				if pid != older.PID {
					t.Errorf("Retire was asked to stop process %d, want %d", pid, older.PID)
				}
				if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > RetireBudget {
					t.Errorf("Retire was given no deadline within %s", RetireBudget)
				}
				retired.Store(true)
				return nil
			}})
		// Waiting is called before the retire, which is a wait, and never again.
		if verdict.Action != ActAttach || verdict.Identity.Instance != current.Instance || retires.Load() != 1 || !w.once() {
			t.Fatalf("Ensure after retiring = %+v, retired %d, waited %d", verdict, retires.Load(), w.called.Load())
		}
	})
	t.Run("a server that stays is refused", func(t *testing.T) {
		dir := lone(t)
		channel(t, dir, identifies(t, olderAt(dir, "127.0.0.1:7781")))
		var retires atomic.Int32
		verdict := Ensure(t.Context(), dir, Ensuring{Wait: time.Minute, Retire: func(context.Context, int) error {
			retires.Add(1)
			return nil
		}})
		if verdict.Action != ActRejectVersion || retires.Load() != 1 || verdict.Said != "A server that an older icebath left running "+
			"still serves this settings folder after it was asked to stop. Stop it where it was started." {
			t.Fatalf("Ensure with an older server that stays = %+v, retired %d", verdict, retires.Load())
		}
	})
	t.Run("a stop that is refused is said", func(t *testing.T) {
		dir := lone(t)
		channel(t, dir, identifies(t, olderAt(dir, "127.0.0.1:7781")))
		refusal := errors.New("Another icebath installation runs the server for this settings folder. Stop it there.")
		verdict := Ensure(t.Context(), dir, Ensuring{Wait: time.Minute, Retire: func(context.Context, int) error { return refusal }})
		if verdict.Action != ActRejectVersion || verdict.Said != refusal.Error() {
			t.Fatalf("Ensure with a refused stop = %+v", verdict)
		}
	})
	t.Run("nothing stops it without Retire", func(t *testing.T) {
		dir := lone(t)
		channel(t, dir, identifies(t, olderAt(dir, "127.0.0.1:7781")))
		verdict := Ensure(t.Context(), dir, Ensuring{Wait: time.Minute})
		if verdict.Action != ActRejectVersion || verdict.Reason != ReasonProtocol || !strings.Contains(verdict.Said, "control protocol") {
			t.Fatalf("Ensure with an older server and no Retire = %+v", verdict)
		}
	})
	t.Run("a program hosting the folder is never stopped", func(t *testing.T) {
		dir := lone(t)
		older := olderAt(dir, "127.0.0.1:7781")
		older.Embedded = true
		channel(t, dir, identifies(t, older))
		verdict := Ensure(t.Context(), dir, Ensuring{Wait: time.Minute, Retire: func(context.Context, int) error {
			t.Error("Retire was called for a program hosting the folder")
			return nil
		}})
		if verdict.Action != ActRejectVersion || !strings.Contains(verdict.Said, "control protocol") {
			t.Fatalf("Ensure with an older hosting program = %+v", verdict)
		}
	})
	t.Run("nothing is stopped during an update", func(t *testing.T) {
		dir := lone(t)
		updateHeld(t)
		channel(t, dir, identifies(t, olderAt(dir, "127.0.0.1:7781")))
		verdict := Ensure(t.Context(), dir, Ensuring{Wait: 600 * time.Millisecond, Retire: func(context.Context, int) error {
			t.Error("Retire was called during an update")
			return nil
		}})
		if verdict.Action != ActServeHere || verdict.Reason != ReasonUpdate {
			t.Fatalf("Ensure with an older server during an update = %+v", verdict)
		}
	})
}

func TestEnsureRefusesWhatItMayNotUse(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(*server.Identity)
		action string
		said   string
	}{
		{"a newer server", func(i *server.Identity) { i.Protocol = server.ControlProtocol + 1 }, ActRejectVersion, "control protocol"},
		{"a server for another folder", func(i *server.Identity) { i.Folder = "0123456789abcdef" }, ActRejectConflict, "another folder"},
		{"a server in an unknown state", func(i *server.Identity) { i.State = "paused" }, ActRejectAccess, `"paused"`},
		{"a server on another computer", func(i *server.Identity) { i.Address = "192.0.2.1:7781" }, ActRejectAccess, "192.0.2.1:7781"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := lone(t)
			sent := readyAt(dir, "127.0.0.1:7781")
			c.change(&sent)
			var looks atomic.Int32
			channel(t, dir, looked(t, sent, &looks))
			var w waits
			verdict := Ensure(t.Context(), dir, Ensuring{Wait: time.Minute, Retire: func(context.Context, int) error {
				t.Error("Retire was called for a server that is not older")
				return nil
			}, Waiting: w.waiting})
			// The refusal comes from the first look, with no pause before it.
			if verdict.Action != c.action || !strings.Contains(verdict.Said, c.said) || looks.Load() != 1 || !w.settled() {
				t.Fatalf("Ensure = %+v, looked %d, waited %d, want %q saying %q", verdict, looks.Load(), w.called.Load(), c.action, c.said)
			}
		})
	}
	t.Run("a peer that is not a server", func(t *testing.T) {
		dir := lone(t)
		channel(t, dir, func(server.ControlRequest) []byte { return []byte("hello") })
		verdict := Ensure(t.Context(), dir, Ensuring{Wait: time.Minute})
		if verdict.Action != ActRejectConflict || !strings.Contains(verdict.Said, "Something other than an icebath server") {
			t.Fatalf("Ensure with a foreign peer = %+v", verdict)
		}
	})
}

func TestEnsureWaitsForAStartingServerToBecomeReady(t *testing.T) {
	dir := lone(t)
	starting := readyAt(dir, "")
	starting.State = server.StateStarting
	startLine, readyLine := answered(t, starting), answered(t, readyAt(dir, "127.0.0.1:7781"))
	var looks atomic.Int32
	channel(t, dir, func(server.ControlRequest) []byte {
		if looks.Add(1) <= 3 {
			return startLine
		}
		return readyLine
	})
	var w waits
	verdict := Ensure(t.Context(), dir, Ensuring{Wait: time.Minute, Waiting: w.waiting})
	if verdict.Action != ActAttach || verdict.State != StateReady || verdict.Said != "" || !w.once() || looks.Load() != 4 {
		t.Fatalf("Ensure for a server that becomes ready = %+v, waited %d, looked %d", verdict, w.called.Load(), looks.Load())
	}
}

func TestAServerThatStopsIsWaitedForUnlessItsHostLeft(t *testing.T) {
	t.Run("following a host that left", func(t *testing.T) {
		dir := lone(t)
		draining := readyAt(dir, "127.0.0.1:7781")
		draining.State = server.StateDraining
		var looks atomic.Int32
		channel(t, dir, looked(t, draining, &looks))
		// One look decides, with no pause after it, which a wait for the server to stop would take.
		verdict := Ensure(t.Context(), dir, Ensuring{Wait: time.Minute, Leaving: true})
		if verdict.Action != ActServeHere || verdict.State != StateDraining || verdict.Said != "" || looks.Load() != 1 {
			t.Fatalf("Ensure after the host left = %+v after %d looks, want to serve here at once", verdict, looks.Load())
		}
	})
	t.Run("not following", func(t *testing.T) {
		dir := lone(t)
		draining := readyAt(dir, "127.0.0.1:7781")
		draining.State = server.StateDraining
		channel(t, dir, identifies(t, draining))
		// The wait leaves the first look two seconds to be answered, which a look at a channel that answers at once always is.
		const wait = 2 * time.Second
		began := time.Now()
		verdict := Ensure(t.Context(), dir, Ensuring{Wait: wait})
		// The last look comes at the deadline, which cuts it short before the server answers: the verdict is about the stopping server
		// that answered the looks before it.
		if time.Since(began) < wait || verdict.Action != ActServeHere || verdict.Reason != ReasonDeadline ||
			verdict.State != StateDraining || verdict.Identity.Instance != draining.Instance ||
			verdict.Said != "The icebath server on this computer did not become ready in time." {
			t.Fatalf("Ensure for a server that keeps stopping = %+v after %s", verdict, time.Since(began))
		}
	})
}

// The one look at a silent channel lasts the whole wait and ends the wait, so Ensure never pauses: Waiting is called only by the look
// being slow, which TestASlowLookIsAWait checks where it does not depend on a timer firing in time.
func TestASilentChannelIsWaitedForUnlessItsHostLeft(t *testing.T) {
	t.Run("following a host that left", func(t *testing.T) {
		dir := lone(t)
		channel(t, dir, func(server.ControlRequest) []byte { return nil })
		var w waits
		verdict := Ensure(t.Context(), dir, Ensuring{Wait: 600 * time.Millisecond, Leaving: true, Waiting: w.waiting})
		if verdict.Action != ActServeHere || verdict.Reason != ReasonControlTimeout || verdict.Said != "" || !w.settled() {
			t.Fatalf("Ensure after the host left = %+v, waited %d", verdict, w.called.Load())
		}
	})
	t.Run("not following", func(t *testing.T) {
		dir := lone(t)
		channel(t, dir, func(server.ControlRequest) []byte { return nil })
		var w waits
		verdict := Ensure(t.Context(), dir, Ensuring{Wait: 600 * time.Millisecond, Waiting: w.waiting})
		if verdict.Action != ActServeHere || verdict.Reason != ReasonDeadline || !w.settled() ||
			verdict.Said != "The icebath server on this computer did not become ready in time." {
			t.Fatalf("Ensure with a silent channel = %+v, waited %d", verdict, w.called.Load())
		}
	})
}

// A look that takes longer than a pause between looks is a wait: Waiting is called while the look lasts, and observe returns only once
// Waiting returned. The channel answers only once Waiting was called, so the look lasts until then however fast this computer runs.
func TestASlowLookIsAWait(t *testing.T) {
	dir := lone(t)
	called := make(chan struct{})
	line := answered(t, readyAt(dir, "127.0.0.1:7781"))
	channel(t, dir, func(server.ControlRequest) []byte {
		select {
		case <-called:
			return line
		case <-time.After(time.Minute):
			return nil
		}
	})
	var w waits
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	observed, waited := observe(ctx, dir, func() {
		w.waiting()
		close(called)
	})
	if !waited || !w.once() || observed.State != StateReady {
		t.Fatalf("a slow look = %+v, waited %t, Waiting called %d", observed, waited, w.called.Load())
	}
}

// An Ensure whose context ended before the channel answered says nothing about what answers the channel: its verdict has no action, and
// the look it made is not taken for something other than an icebath server.
func TestEnsureWithAnEndedContextJudgesNothing(t *testing.T) {
	dir := lone(t)
	channel(t, dir, identifies(t, readyAt(dir, "127.0.0.1:7781")))
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if seen := Observe(ended, dir); seen.State != StateStarting || seen.Reason != ReasonControlTimeout || seen.Why == nil {
		t.Fatalf("Observe with an ended context = %+v, want a look that was not answered", seen)
	}
	if verdict := Ensure(ended, dir, Ensuring{Wait: time.Minute}); verdict.Action != "" || verdict.Said != "" ||
		verdict.State == StateConflict {
		t.Fatalf("Ensure with an ended context = %+v, want no action", verdict)
	}
}

func TestEnsureAttachesToAProgramItReachesThroughTheChannel(t *testing.T) {
	dir := lone(t)
	hosted := readyAt(dir, "127.0.0.1:7781")
	hosted.Embedded = true
	channel(t, dir, identifies(t, hosted))
	verdict := Ensure(t.Context(), dir, Ensuring{Wait: time.Minute})
	if verdict.Action != ActAttach || verdict.State != StateHosted || verdict.Said != "" || verdict.Why == nil {
		t.Fatalf("Ensure with a hosting program = %+v", verdict)
	}
}

func TestAttachSaysWhenTheReadyServerCannotBeReached(t *testing.T) {
	dir := lone(t)
	ready := readyAt(dir, "127.0.0.1:7781")
	stopping := ready
	stopping.State = server.StateDraining
	readyLine, stoppingLine := answered(t, ready), answered(t, stopping)
	var looks atomic.Int32
	// The server is ready when Ensure looks, and stopping by the time the connection is made.
	channel(t, dir, func(server.ControlRequest) []byte {
		if looks.Add(1) == 1 {
			return readyLine
		}
		return stoppingLine
	})
	conn, verdict, release := Attach(t.Context(), dir, NewIdentity(""), Ensuring{Wait: time.Minute})
	if conn != nil || release != nil || verdict.Action != ActServeHere || verdict.Reason != ReasonTicket || verdict.Why == nil ||
		!strings.HasPrefix(verdict.Said, "The icebath server running on this computer could not be reached: ") {
		t.Fatalf("Attach to a server that went away = %v, %+v, release set %t", conn, verdict, release != nil)
	}
}
