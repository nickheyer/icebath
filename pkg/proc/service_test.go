package proc

import (
	"testing"
	"time"
)

// How long a test waits for attend to read a request, report a phase or return
const attendWait = 10 * time.Second

// attend running over channels the test holds: the requests it reads, the phases it reports, the stop channel it closes, the release
// that ends the program, and the channel closed once attend returned
type attended struct {
	requests chan string
	reports  chan phase
	stopped  chan struct{}
	release  chan struct{}
	returned chan struct{}
}

// The kind of a request of the tests: "interrogate" and "stop" are known, every other request is not. The empty request, which a read
// of a closed requests channel gives, is a stop, so such a read shows as a halt
func kindOf(request string) (control, bool) {
	switch request {
	case "interrogate":
		return interrogate, true
	case "stop", "":
		return halt, true
	}
	return 0, false
}

// Starts attend over a program that runs until the release closes, and that also ends on the stop when endsOnStop is set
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

// Hands attend the request, failing the test when attend does not read it
func (a *attended) ask(t *testing.T, request string) {
	t.Helper()
	select {
	case a.requests <- request:
	case <-time.After(attendWait):
		t.Fatalf("attend did not read the request %q", request)
	}
}

// The next phase attend reports, failing the test when it reports none
func (a *attended) next(t *testing.T) phase {
	t.Helper()
	select {
	case p := <-a.reports:
		return p
	case <-time.After(attendWait):
		t.Fatal("attend reported no phase")
	}
	return 0
}

// Reads the two phases attend reports as it starts the program, which come as starting and then serving
func (a *attended) started(t *testing.T) {
	t.Helper()
	if p := a.next(t); p != starting {
		t.Fatalf("attend reported phase %d first; want starting", p)
	}
	if p := a.next(t); p != serving {
		t.Fatalf("attend reported phase %d second; want serving", p)
	}
}

// Waits for attend to return, and checks it reported no phase beyond those the test read
func (a *attended) ended(t *testing.T) {
	t.Helper()
	select {
	case <-a.returned:
	case <-time.After(attendWait):
		t.Fatal("attend did not return once the program ended")
	}
	if len(a.reports) > 0 {
		t.Errorf("attend reported %d more phases, the first %d", len(a.reports), <-a.reports)
	}
}

// Whether attend closed the stop channel
func (a *attended) halted() bool {
	select {
	case <-a.stopped:
		return true
	default:
		return false
	}
}

// The phases come as starting and then serving, an interrogation before a stop is answered with serving, and attend returns once the
// program ended with no stop
func TestAttendReportsStartingThenServing(t *testing.T) {
	a := attending(false)
	a.started(t)
	a.ask(t, "interrogate")
	if p := a.next(t); p != serving {
		t.Errorf("an interrogation before a stop was answered with phase %d; want serving", p)
	}
	if a.halted() {
		t.Error("the stop channel closed with no stop asked for")
	}
	close(a.release)
	a.ended(t)
	if a.halted() {
		t.Error("the stop channel closed as the program ended with no stop asked for")
	}
}

// The first stop closes the stop channel and reports halting, an interrogation after it is answered with halting, and a second stop
// closes nothing and only reports halting again
func TestAHaltClosesTheStopChannelOnce(t *testing.T) {
	a := attending(false)
	a.started(t)
	a.ask(t, "stop")
	if p := a.next(t); p != halting {
		t.Errorf("a stop was answered with phase %d; want halting", p)
	}
	if !a.halted() {
		t.Error("the stop channel is still open after a stop")
	}
	a.ask(t, "interrogate")
	if p := a.next(t); p != halting {
		t.Errorf("an interrogation after a stop was answered with phase %d; want halting", p)
	}
	a.ask(t, "stop")
	if p := a.next(t); p != halting {
		t.Errorf("a second stop was answered with phase %d; want halting", p)
	}
	close(a.release)
	a.ended(t)
}

// A request that kind does not know gets no answer: the next phase attend reports answers the interrogation after it, and none is left
// once the program ended
func TestAnUnknownRequestIsAnsweredWithNothing(t *testing.T) {
	a := attending(false)
	a.started(t)
	a.ask(t, "pause")
	a.ask(t, "interrogate")
	if p := a.next(t); p != serving {
		t.Errorf("the interrogation after an unknown request was answered with phase %d; want serving", p)
	}
	close(a.release)
	a.ended(t)
}

// attend returns once a program that ends on the stop ended after a stop
func TestAttendReturnsOnceTheProgramEndedOnAStop(t *testing.T) {
	a := attending(true)
	a.started(t)
	a.ask(t, "stop")
	if p := a.next(t); p != halting {
		t.Errorf("a stop was answered with phase %d; want halting", p)
	}
	a.ended(t)
}

// attend reads a closed requests channel no more, so the empty request of a closed channel never halts the program, and attend returns
// once the program ended
func TestAttendReadsAClosedRequestsChannelNoMore(t *testing.T) {
	a := attending(false)
	a.started(t)
	close(a.requests)
	close(a.release)
	a.ended(t)
	if a.halted() {
		t.Error("attend read the closed requests channel and halted the program")
	}
}

// The stop is reported before the process ends only once the stop channel closed, and only while a report is set
func TestTheStopIsReportedOnlyOnceItWasAskedFor(t *testing.T) {
	said := 0
	tell := func() { said++ }
	leaving.Store(&tell)
	defer leaving.Store(nil)
	stopped := make(chan struct{})
	depart(stopped)
	if said != 0 {
		t.Errorf("the stop was reported %d times with no stop asked for; want none", said)
	}
	close(stopped)
	depart(stopped)
	if said != 1 {
		t.Errorf("the stop was reported %d times after a stop; want once", said)
	}
	leaving.Store(nil)
	depart(stopped)
	if said != 1 {
		t.Errorf("the stop was reported %d times in all with no report set the last time; want once", said)
	}
}
