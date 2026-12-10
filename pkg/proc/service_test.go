package proc

import (
	"testing"
	"time"
)

// Timeout for attend channel operations in tests.
const attendWait = 10 * time.Second

// attended captures the channels used to drive and observe attend in tests.
type attended struct {
	requests chan string
	reports  chan phase
	stopped  chan struct{}
	release  chan struct{}
	returned chan struct{}
}

// kindOf maps test request strings to control actions; "" maps to halt to catch accidental reads from a closed channel.
func kindOf(request string) (control, bool) {
	switch request {
	case "interrogate":
		return interrogate, true
	case "stop", "":
		return halt, true
	}
	return 0, false
}

// attending starts attend with a controllable test program.
func attending(endsOnStop bool) *attended {
	a := &attended{
		requests: make(chan string),
		reports:  make(chan phase, 16),
		stopped:  make(chan struct{}),
		release:  make(chan struct{}),
		returned: make(chan struct{}),
	}
	var stop <-chan struct{}
	if endsOnStop {
		stop = a.stopped
	}
	program := func() {
		select {
		case <-a.release:
		case <-stop:
		}
	}
	go func() {
		defer close(a.returned)
		attend(program, a.requests, kindOf, func(p phase) { a.reports <- p }, a.stopped)
	}()
	return a
}

// ask sends a control request to attend or fails on timeout.
func (a *attended) ask(t *testing.T, request string) {
	t.Helper()
	select {
	case a.requests <- request:
	case <-time.After(attendWait):
		t.Fatalf("timed out sending request %q", request)
	}
}

// next reads the next reported phase or fails on timeout.
func (a *attended) next(t *testing.T) phase {
	t.Helper()
	select {
	case p := <-a.reports:
		return p
	case <-time.After(attendWait):
		t.Fatal("timed out waiting for phase")
	}
	return 0
}

// started asserts the initial starting and serving phase reports.
func (a *attended) started(t *testing.T) {
	t.Helper()
	if p := a.next(t); p != starting {
		t.Fatalf("first phase = %d; want starting", p)
	}
	if p := a.next(t); p != serving {
		t.Fatalf("second phase = %d; want serving", p)
	}
}

// ended waits for attend to return and asserts no extra phases remain.
func (a *attended) ended(t *testing.T) {
	t.Helper()
	select {
	case <-a.returned:
	case <-time.After(attendWait):
		t.Fatal("attend did not return after program exit")
	}
	if len(a.reports) > 0 {
		t.Errorf("unexpected extra phases (%d remaining, next=%d)", len(a.reports), <-a.reports)
	}
}

// halted reports whether a.stopped is closed.
func (a *attended) halted() bool {
	select {
	case <-a.stopped:
		return true
	default:
		return false
	}
}

// Verify startup phases and interrogation response before any stop request.
func TestAttendReportsStartingThenServing(t *testing.T) {
	a := attending(false)
	a.started(t)
	a.ask(t, "interrogate")
	if p := a.next(t); p != serving {
		t.Errorf("interrogate phase = %d; want serving", p)
	}
	if a.halted() {
		t.Error("stopped channel closed unexpectedly")
	}
	close(a.release)
	a.ended(t)
	if a.halted() {
		t.Error("stopped channel closed on normal exit")
	}
}

// Verify stop closes stopped once and switches reported phase to halting.
func TestAHaltClosesTheStopChannelOnce(t *testing.T) {
	a := attending(false)
	a.started(t)
	a.ask(t, "stop")
	if p := a.next(t); p != halting {
		t.Errorf("stop phase = %d; want halting", p)
	}
	if !a.halted() {
		t.Error("stopped channel remained open after stop")
	}
	a.ask(t, "interrogate")
	if p := a.next(t); p != halting {
		t.Errorf("interrogate after stop = %d; want halting", p)
	}
	a.ask(t, "stop")
	if p := a.next(t); p != halting {
		t.Errorf("second stop phase = %d; want halting", p)
	}
	close(a.release)
	a.ended(t)
}

// Verify unsupported control requests produce no phase report.
func TestAnUnknownRequestIsAnsweredWithNothing(t *testing.T) {
	a := attending(false)
	a.started(t)
	a.ask(t, "pause")
	a.ask(t, "interrogate")
	if p := a.next(t); p != serving {
		t.Errorf("interrogate after unknown request = %d; want serving", p)
	}
	close(a.release)
	a.ended(t)
}

// Verify attend returns once a program exits in response to stop.
func TestAttendReturnsOnceTheProgramEndedOnAStop(t *testing.T) {
	a := attending(true)
	a.started(t)
	a.ask(t, "stop")
	if p := a.next(t); p != halting {
		t.Errorf("stop phase = %d; want halting", p)
	}
	a.ended(t)
}

// Verify closing the requests channel does not trigger a spurious halt.
func TestAttendReadsAClosedRequestsChannelNoMore(t *testing.T) {
	a := attending(false)
	a.started(t)
	close(a.requests)
	close(a.release)
	a.ended(t)
	if a.halted() {
		t.Error("attend treated closed requests channel as a halt")
	}
}

// Verify depart invokes the leaving callback only when stopped is closed and a callback is set.
func TestTheStopIsReportedOnlyOnceItWasAskedFor(t *testing.T) {
	said := 0
	tell := func() { said++ }
	leaving.Store(&tell)
	defer leaving.Store(nil)
	stopped := make(chan struct{})
	depart(stopped)
	if said != 0 {
		t.Errorf("depart called callback %d times before stop; want 0", said)
	}
	close(stopped)
	depart(stopped)
	if said != 1 {
		t.Errorf("depart called callback %d times after stop; want 1", said)
	}
	leaving.Store(nil)
	depart(stopped)
	if said != 1 {
		t.Errorf("depart called callback %d times after clearing leaving; want 1", said)
	}
}
