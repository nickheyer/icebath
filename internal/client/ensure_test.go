package client

import (
	"context"
	"errors"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/server"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// readOwn reads the processor time this process used. A reading can fail on a busy computer where the ps run that takes it outlasts its
// bound, so it is taken again until one succeeds within awaited.
func readOwn(t *testing.T) time.Duration {
	t.Helper()
	for deadline := time.Now().Add(awaited); time.Now().Before(deadline); {
		if used, ok := processorTime(os.Getpid()); ok {
			return used
		}
	}
	t.Fatalf("processorTime could not read this process within %s", awaited)
	return 0
}

// burn keeps this process working until it used at least spent more processor time, as a starting server that makes progress does.
func burn(t *testing.T, spent time.Duration) {
	t.Helper()
	start := readOwn(t)
	sum := 0
	for deadline := time.Now().Add(awaited); time.Now().Before(deadline); {
		for i := range 10_000_000 {
			sum += i
		}
		if used, ok := processorTime(os.Getpid()); ok && used-start >= spent {
			return
		}
	}
	t.Fatalf("this process did not use %s of processor time within %s (%d)", spent, awaited, sum)
}

func TestTheProcessorTimeOfAProcessIsRead(t *testing.T) {
	before := readOwn(t)
	burn(t, 50*time.Millisecond)
	if after := readOwn(t); after < before+50*time.Millisecond {
		t.Fatalf("processorTime after work = %s, want at least %s", after, before+50*time.Millisecond)
	}
	for _, pid := range []int{0, -1, 2147483646} {
		if used, ok := processorTime(pid); ok {
			t.Errorf("processorTime(%d) = %s, want it unreadable", pid, used)
		}
	}
}

// The runway's rules are checked on readings with explicit times and processor times, so no check depends on how fast this computer
// runs. Only the sampling, which decides whether a reading is taken at all, reads a real process: one that does not exist.
func TestTheRunwayMovesAheadOnlyForAServerThatMakesProgress(t *testing.T) {
	const pid, other = 4242, 4343
	t.Run("a new runway", func(t *testing.T) {
		now := time.Now()
		if r := newRunway(now, time.Second); !r.deadline.Equal(now.Add(time.Second)) || !r.limit.Equal(now.Add(LongestWait)) {
			t.Fatalf("newRunway(1s) = %v, %v", r.deadline.Sub(now), r.limit.Sub(now))
		}
		if r := newRunway(now, 2*LongestWait); !r.limit.Equal(now.Add(2 * LongestWait)) {
			t.Fatalf("newRunway past LongestWait has the limit %v", r.limit.Sub(now))
		}
	})
	t.Run("progress over a whole window moves the deadline ahead", func(t *testing.T) {
		now := time.Now()
		r := newRunway(now, time.Second)
		r.measure(now, pid, time.Second, true)
		if r.pid != pid || !r.opened.Equal(now) || r.used != time.Second || !r.deadline.Equal(now.Add(time.Second)) {
			t.Fatalf("the first reading claimed something: pid %d, opened %v, used %v, deadline %v", r.pid, r.opened.Sub(now), r.used,
				r.deadline.Sub(now))
		}
		later := now.Add(progressWindow + time.Second)
		r.measure(later, pid, time.Second+progressLeast, true)
		if !r.deadline.Equal(later.Add(progressLead)) || !r.opened.Equal(later) || r.used != time.Second+progressLeast {
			t.Fatalf("deadline after progress = %v, want %v, window opened %v", r.deadline.Sub(now), later.Add(progressLead).Sub(now),
				r.opened.Sub(now))
		}
	})
	t.Run("a server that does not use the processor earns nothing", func(t *testing.T) {
		now := time.Now()
		r := newRunway(now, time.Second)
		r.measure(now, pid, time.Second, true)
		later := now.Add(progressWindow + time.Second)
		r.measure(later, pid, time.Second+progressLeast-time.Millisecond, true)
		if !r.deadline.Equal(now.Add(time.Second)) || !r.opened.Equal(later) {
			t.Fatalf("deadline without progress = %v, window opened %v", r.deadline.Sub(now), r.opened.Sub(now))
		}
	})
	t.Run("progress within less than a window claims nothing yet", func(t *testing.T) {
		now := time.Now()
		r := newRunway(now, time.Minute)
		r.measure(now, pid, 0, true)
		r.measure(now.Add(progressWindow-time.Second), pid, 10*progressLeast, true)
		if !r.deadline.Equal(now.Add(time.Minute)) || !r.opened.Equal(now) || r.used != 0 {
			t.Fatalf("a part of a window moved the deadline to %v and the window to %v with %v", r.deadline.Sub(now), r.opened.Sub(now),
				r.used)
		}
	})
	t.Run("a new process opens a fresh window", func(t *testing.T) {
		now := time.Now()
		r := newRunway(now, time.Second)
		r.measure(now, pid, time.Second, true)
		later := now.Add(progressWindow + time.Second)
		r.measure(later, other, time.Hour, true)
		if r.pid != other || !r.opened.Equal(later) || r.used != time.Hour || !r.deadline.Equal(now.Add(time.Second)) {
			t.Fatalf("another process left pid %d, opened %v, used %v, deadline %v", r.pid, r.opened.Sub(now), r.used, r.deadline.Sub(now))
		}
	})
	t.Run("a reading that failed claims nothing and keeps the window", func(t *testing.T) {
		now := time.Now()
		r := newRunway(now, time.Second)
		r.measure(now, pid, 0, true)
		r.measure(now.Add(progressWindow+time.Second), pid, 0, false)
		if r.pid != pid || !r.opened.Equal(now) || !r.deadline.Equal(now.Add(time.Second)) {
			t.Fatalf("a failed reading left pid %d, opened %v and deadline %v", r.pid, r.opened.Sub(now), r.deadline.Sub(now))
		}
		// The next reading that succeeds measures the whole window from before the failure.
		later := now.Add(progressWindow + 2*time.Second)
		r.measure(later, pid, progressLeast, true)
		if !r.deadline.Equal(later.Add(progressLead)) {
			t.Fatalf("deadline after a failed reading and progress = %v, want %v", r.deadline.Sub(now), later.Add(progressLead).Sub(now))
		}
		// A process that cannot be read, other than the one measured, and no process at all leave nothing measured.
		r.measure(later.Add(sampleEvery), other, 0, false)
		if r.pid != 0 {
			t.Fatalf("another process that cannot be read left pid %d", r.pid)
		}
		r.measure(later.Add(2*sampleEvery), 0, time.Hour, true)
		if r.pid != 0 || !r.deadline.Equal(later.Add(progressLead)) {
			t.Fatalf("no process left pid %d and deadline %v", r.pid, r.deadline.Sub(now))
		}
	})
	t.Run("progress never passes the limit", func(t *testing.T) {
		now := time.Now()
		r := newRunway(now, time.Second)
		opened := now.Add(LongestWait - progressWindow)
		r.measure(opened, pid, 0, true)
		r.measure(opened.Add(progressWindow), pid, 2*progressLeast, true)
		if !r.deadline.Equal(r.limit) || !r.limit.Equal(now.Add(LongestWait)) {
			t.Fatalf("deadline after progress near the limit = %v, limit %v", r.deadline.Sub(now), r.limit.Sub(now))
		}
	})
	t.Run("readings closer than a second apart are one until the deadline passed", func(t *testing.T) {
		now := time.Now()
		r := newRunway(now, time.Minute)
		r.measure(now, pid, 0, true)
		// Within a second of the last reading nothing is read, so the process that cannot be read changes nothing.
		r.extend(now.Add(sampleEvery/2), 2147483646)
		if r.pid != pid || !r.sampled.Equal(now) {
			t.Fatalf("a reading within a second was taken: pid %d, sampled %v", r.pid, r.sampled.Sub(now))
		}
		r.extend(now.Add(sampleEvery), 2147483646)
		if r.pid != 0 || !r.sampled.Equal(now.Add(sampleEvery)) {
			t.Fatalf("a reading a second later was not taken: pid %d, sampled %v", r.pid, r.sampled.Sub(now))
		}
		// Past the deadline a reading is taken at once, since it may be the one that earns more.
		short := newRunway(now, sampleEvery/4)
		short.measure(now, pid, 0, true)
		short.extend(now.Add(sampleEvery/2), 2147483646)
		if short.pid != 0 || !short.sampled.Equal(now.Add(sampleEvery/2)) {
			t.Fatalf("a reading past the deadline was not taken: pid %d, sampled %v", short.pid, short.sampled.Sub(now))
		}
	})
	t.Run("renew starts the wait over and keeps what is later", func(t *testing.T) {
		now := time.Now()
		r := newRunway(now, 10*time.Second)
		r.renew(now.Add(30*time.Second), 10*time.Second)
		if !r.deadline.Equal(now.Add(40*time.Second)) || !r.limit.Equal(now.Add(30*time.Second+LongestWait)) {
			t.Fatalf("renew = %v, %v", r.deadline.Sub(now), r.limit.Sub(now))
		}
		r.renew(now.Add(time.Second), time.Second)
		if !r.deadline.Equal(now.Add(40*time.Second)) || !r.limit.Equal(now.Add(30*time.Second+LongestWait)) {
			t.Fatalf("an earlier renew moved the runway back: %v, %v", r.deadline.Sub(now), r.limit.Sub(now))
		}
	})
}

// waits counts the calls of a Waiting, and the calls that returned.
type waits struct {
	called, returned atomic.Int32
}

// waiting is a Waiting that counts its calls.
func (w *waits) waiting() {
	w.called.Add(1)
	w.returned.Add(1)
}

// once reports whether Waiting was called exactly once and that call returned, as for an Ensure that paused.
func (w *waits) once() bool {
	return w.called.Load() == 1 && w.returned.Load() == 1
}

// settled reports whether Waiting was called at most once and every call returned, as for an Ensure that never paused. A look that
// takes longer than a pause between looks is a wait as well, which a busy computer makes of any look, so whether that one call came
// depends on how fast the computer runs, and only this much is certain once Ensure returned.
func (w *waits) settled() bool {
	called := w.called.Load()
	return called <= 1 && w.returned.Load() == called
}

func TestEnsureRefusesAProfileThatRunsElsewhere(t *testing.T) {
	dir := lone(t)
	var w waits
	const said = "A plugin runs the profile default on another computer."
	verdict := Ensure(t.Context(), dir, Ensuring{Wait: time.Second, Elsewhere: said, Waiting: w.waiting})
	// Nothing is looked at for a profile that runs elsewhere, so nothing waits.
	if verdict.Action != ActRejectAccess || verdict.State != StateInaccessible || verdict.Reason != ReasonElsewhere ||
		verdict.Said != said || verdict.Why == nil || verdict.Why.Error() != said || w.called.Load() != 0 {
		t.Fatalf("Ensure for a profile elsewhere = %+v, waited %d", verdict, w.called.Load())
	}
}

func TestEnsureServesHereWhenNothingServesTheFolder(t *testing.T) {
	dir := lone(t)
	var w waits
	verdict := Ensure(t.Context(), dir, Ensuring{Wait: time.Minute, Start: true, Waiting: w.waiting})
	if verdict.Action != ActServeHere || verdict.State != StateAbsent || verdict.Said != "" || !w.settled() {
		t.Fatalf("Ensure on an empty folder = %+v, waited %d, returned %d", verdict, w.called.Load(), w.returned.Load())
	}
}

func TestEnsureWaitsForAStartingServerUntilItsDeadline(t *testing.T) {
	dir := lone(t)
	registered(t, dir, os.Getppid())
	var w waits
	began := time.Now()
	verdict := Ensure(t.Context(), dir, Ensuring{Wait: 600 * time.Millisecond, Waiting: w.waiting})
	if took := time.Since(began); took < 600*time.Millisecond {
		t.Errorf("Ensure gave up after %s, before its wait", took)
	}
	if verdict.Action != ActServeHere || verdict.State != StateStarting || verdict.Reason != ReasonDeadline ||
		verdict.Said != "The icebath server on this computer did not become ready in time." || !w.once() {
		t.Fatalf("Ensure for a server that never publishes = %+v, waited %d", verdict, w.called.Load())
	}
}

func TestEnsureGivesUpOnAnUpdateThatDoesNotFinish(t *testing.T) {
	dir := lone(t)
	updateHeld(t)
	var w waits
	verdict := Ensure(t.Context(), dir, Ensuring{Wait: 600 * time.Millisecond, Waiting: w.waiting})
	if verdict.Action != ActServeHere || !verdict.UpdatePaused || verdict.Reason != ReasonUpdate || !w.once() ||
		verdict.Said != "An icebath update is in progress on this computer and did not finish in time, so its server was not used." {
		t.Fatalf("Ensure during an update = %+v, waited %d", verdict, w.called.Load())
	}
}

func TestEnsureGoesOnOnceAnUpdateFinishes(t *testing.T) {
	dir := lone(t)
	release := updateHeld(t)
	// The update finishes as Ensure starts to wait for it, which it does once a look found it in progress.
	var w waits
	verdict := Ensure(t.Context(), dir, Ensuring{Wait: time.Minute, Waiting: func() {
		w.waiting()
		release()
	}})
	if verdict.Action != ActServeHere || verdict.UpdatePaused || verdict.State != StateAbsent || verdict.Said != "" || !w.once() {
		t.Fatalf("Ensure after an update finished = %+v, waited %d", verdict, w.called.Load())
	}
}

func TestEnsureAttachesToAProgramHostingTheFolder(t *testing.T) {
	dir := lone(t)
	srv, host := hosting(t, dir)
	var w waits
	verdict := Ensure(t.Context(), dir, Ensuring{Wait: time.Minute, Start: true, Retire: func(context.Context, int) error {
		t.Error("Retire was called for a current host")
		return nil
	}, Waiting: w.waiting})
	if verdict.Action != ActAttach || verdict.State != StateHosted || !verdict.Identity.Embedded || verdict.Said != "" ||
		verdict.Identity.Instance != srv.Instance() || verdict.Identity.Address != host.Address() || !w.settled() {
		t.Fatalf("Ensure with a hosting program = %+v, waited %d", verdict, w.called.Load())
	}
}

func TestEnsureWaitsForAProgramThatClosesItsEmbeddedServer(t *testing.T) {
	for _, leaving := range []bool{false, true} {
		t.Run("leaving "+strconv.FormatBool(leaving), func(t *testing.T) {
			dir := lone(t)
			_, host := hosting(t, dir)
			host.Leave()
			// The wait for a ready server is shorter than the host takes to close: a closing host is waited for all the same, for a
			// minute at least, which is far longer than it takes to close. The wait still leaves the first look two seconds to find the
			// host closing.
			const wait = 2 * time.Second
			const holds = wait + 2*ensurePoll
			began := time.Now()
			time.AfterFunc(holds, host.Close)
			var w waits
			verdict := Ensure(t.Context(), dir, Ensuring{Wait: wait, Leaving: leaving, Waiting: w.waiting})
			if took := time.Since(began); took < holds {
				t.Errorf("Ensure ended after %s, before the host closed", took)
			}
			if verdict.Action != ActServeHere || verdict.State != StateAbsent || verdict.Said != "" || !w.once() {
				t.Fatalf("Ensure while the host closes = %+v, waited %d", verdict, w.called.Load())
			}
		})
	}
}

// The minute a program that closes its embedded server gets is the runway's rule, checked on looks with explicit times: a closing
// host gets the minute once, from the first look that finds it closing, past a shorter wait for a ready server, and the look at the
// end of the minute, which the deadline cuts short before the host answers, says nothing new, so the verdict is about the closing host
// whether or not the client follows a host that left.
func TestEnsureGivesAClosingHostAMinuteAtLeast(t *testing.T) {
	closing := Observation{State: StateDraining, Identity: server.Identity{Protocol: server.ControlProtocol, Instance: "instance-a", PID: 7,
		State: server.StateDraining, Address: "127.0.0.1:7781", Embedded: true}}
	cut := Observation{State: StateStarting, Reason: ReasonControlTimeout, Why: errors.New("The icebath server for this settings " +
		"folder did not answer in time.")}
	for _, leaving := range []bool{false, true} {
		t.Run("leaving "+strconv.FormatBool(leaving), func(t *testing.T) {
			began := time.Now()
			e := newEnsure(lone(t), Ensuring{Wait: time.Second, Leaving: leaving}, began)
			if verdict, done, pause := e.judge(t.Context(), began, closing); done || pause != ensurePoll ||
				!e.track.deadline.Equal(began.Add(hostLeaving)) {
				t.Fatalf("the first look at a closing host = %+v, done %t, pause %s, deadline %s", verdict, done, pause,
					e.track.deadline.Sub(began))
			}
			// A later look while the host still closes keeps the minute from the first look, and the last pause ends at the deadline.
			last := began.Add(hostLeaving - time.Millisecond)
			if verdict, done, pause := e.judge(t.Context(), last, closing); done || pause != time.Millisecond ||
				!e.track.deadline.Equal(began.Add(hostLeaving)) {
				t.Fatalf("a look a moment before the minute ends = %+v, done %t, pause %s, deadline %s", verdict, done, pause,
					e.track.deadline.Sub(began))
			}
			verdict, done, _ := e.judge(t.Context(), began.Add(hostLeaving), cut)
			if !done || verdict.Action != ActServeHere || verdict.Reason != ReasonDeadline || verdict.State != StateDraining ||
				!verdict.Identity.Embedded || verdict.Identity.Instance != closing.Identity.Instance ||
				verdict.Said != "The program that hosted this settings folder did not finish closing in time." {
				t.Fatalf("Ensure with a host that never closes = %+v, done %t", verdict, done)
			}
		})
	}
}

// A look the deadline cuts short says nothing new only when the server answered an earlier one. A channel that never answered within the
// whole wait is a channel that does not answer: a client following a host that left serves the folder itself, and any other gives up on
// the deadline.
func TestALookTheDeadlineCutShortIsTheServersLastAnswer(t *testing.T) {
	cut := Observation{State: StateStarting, Reason: ReasonControlTimeout, Why: errors.New("The icebath server for this settings " +
		"folder did not answer in time.")}
	began := time.Now()
	following := newEnsure(lone(t), Ensuring{Wait: time.Second, Leaving: true}, began)
	if verdict, done, _ := following.judge(t.Context(), began.Add(time.Second), cut); !done || verdict.Action != ActServeHere ||
		verdict.Reason != ReasonControlTimeout || verdict.Said != "" {
		t.Fatalf("a channel that never answered, following a host that left = %+v, done %t", verdict, done)
	}
	waiting := newEnsure(lone(t), Ensuring{Wait: time.Second}, began)
	if verdict, done, _ := waiting.judge(t.Context(), began.Add(time.Second), cut); !done || verdict.Action != ActServeHere ||
		verdict.Reason != ReasonDeadline || verdict.State != StateStarting ||
		verdict.Said != "The icebath server on this computer did not become ready in time." {
		t.Fatalf("a channel that never answered = %+v, done %t", verdict, done)
	}
	// A stopping server that answered before the cut look is the one the verdict about the deadline is about.
	stopping := Observation{State: StateDraining, Identity: server.Identity{Protocol: server.ControlProtocol, Instance: "instance-s",
		PID: 7, State: server.StateDraining}}
	drained := newEnsure(lone(t), Ensuring{Wait: time.Second}, began)
	if _, done, pause := drained.judge(t.Context(), began, stopping); done || pause != ensurePoll {
		t.Fatalf("the first look at a stopping server is done %t with a pause of %s", done, pause)
	}
	if verdict, done, _ := drained.judge(t.Context(), began.Add(time.Second), cut); !done || verdict.Action != ActServeHere ||
		verdict.Reason != ReasonDeadline || verdict.State != StateDraining || verdict.Identity.Instance != "instance-s" ||
		verdict.Said != "The icebath server on this computer did not become ready in time." {
		t.Fatalf("a cut look after a stopping server answered = %+v, done %t", verdict, done)
	}
	// A server that answered starting before the cut look is the one the verdict is about, with the cut look's reading of an update.
	coming := Observation{State: StateStarting, Identity: server.Identity{Protocol: server.ControlProtocol, Instance: "instance-a",
		PID: 7, State: server.StateStarting}}
	heard := newEnsure(lone(t), Ensuring{Wait: time.Second}, began)
	if _, done, _ := heard.judge(t.Context(), began, coming); done {
		t.Fatal("Ensure gave up on a starting server at its first look")
	}
	updating := cut
	updating.UpdatePaused = true
	if verdict, done, _ := heard.judge(t.Context(), began.Add(time.Second), updating); !done || verdict.Action != ActServeHere ||
		verdict.Reason != ReasonUpdate || !verdict.UpdatePaused || verdict.Identity.Instance != "instance-a" {
		t.Fatalf("a cut look after a starting server answered = %+v, done %t", verdict, done)
	}
}

func TestEnsureEndsWithItsContext(t *testing.T) {
	t.Run("ended before", func(t *testing.T) {
		dir := lone(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if verdict := Ensure(ctx, dir, Ensuring{Wait: time.Minute}); verdict.Action != "" || verdict.Said != "" {
			t.Fatalf("Ensure with an ended context = %+v, want an empty action", verdict)
		}
	})
	t.Run("ended while it waits", func(t *testing.T) {
		dir := lone(t)
		registered(t, dir, os.Getppid())
		ctx, cancel := context.WithCancel(t.Context())
		var cancelled atomic.Int64
		// The context ends as Ensure starts to wait. The wait is far longer than the bound on how late Ensure may end after its
		// context, so an Ensure that waited it out fails.
		verdict := Ensure(ctx, dir, Ensuring{Wait: 2 * time.Minute, Waiting: func() {
			cancelled.Store(time.Now().UnixNano())
			cancel()
		}})
		late := time.Since(time.Unix(0, cancelled.Load()))
		if verdict.Action != "" || verdict.Said != "" || verdict.State != StateStarting || cancelled.Load() == 0 || late > 30*time.Second {
			t.Fatalf("Ensure cancelled while it waits = %+v, %s after its context ended", verdict, late)
		}
	})
}

func TestAttachConnectsToAReadyHost(t *testing.T) {
	dir := lone(t)
	_, host := hosting(t, dir)
	conn, verdict, release := Attach(t.Context(), dir, NewIdentity(""), Ensuring{Wait: time.Minute})
	if conn == nil || release == nil || verdict.Action != ActAttach || verdict.Identity.Address != host.Address() {
		t.Fatalf("Attach = %v, %+v, release set %t, want a connection to %s", conn, verdict, release != nil, host.Address())
	}
	defer release()
	pong, err := serverv1connect.NewServerServiceClient(conn).Ping(limited(t), &serverv1.PingRequest{})
	if err != nil || !pong.GetPong() {
		t.Fatalf("Ping through the attached connection = %v, %v", pong, err)
	}
}

func TestAttachConnectsNothingWhenThereIsNoServer(t *testing.T) {
	dir := lone(t)
	conn, verdict, release := Attach(t.Context(), dir, NewIdentity(""), Ensuring{Wait: time.Minute})
	if conn != nil || release != nil || verdict.Action != ActServeHere {
		t.Fatalf("Attach on an empty folder = %v, %+v, release set %t", conn, verdict, release != nil)
	}
	conn, verdict, release = Attach(t.Context(), dir, NewIdentity(""), Ensuring{Wait: time.Second, Elsewhere: "It runs elsewhere."})
	if conn != nil || release != nil || verdict.Action != ActRejectAccess || verdict.Said != "It runs elsewhere." {
		t.Fatalf("Attach for a profile elsewhere = %v, %+v, release set %t", conn, verdict, release != nil)
	}
}

func TestAVerdictSaysWhatHappened(t *testing.T) {
	for _, c := range []struct {
		verdict Verdict
		want    string
	}{
		{Verdict{Observation: Observation{State: StateConflict, Why: errors.New("Why it is.")}, Said: "What to do."}, "What to do."},
		{Verdict{Observation: Observation{State: StateConflict, Why: errors.New("Why it is.")}}, "Why it is."},
		{Verdict{Observation: Observation{State: StateStarting, Reason: ReasonControlTimeout}},
			"This settings folder's icebath server is starting (control_timeout)."},
		{Verdict{Observation: Observation{State: StateAbsent}}, "This settings folder's icebath server is absent."},
	} {
		if got := c.verdict.Message(); got != c.want {
			t.Errorf("Message() = %q, want %q", got, c.want)
		}
	}
}
