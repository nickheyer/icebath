package client

import (
	"context"
	"errors"
	"os"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/install"
)

const (
	// LongestWait bounds how long a client waits for a starting server that keeps making progress.
	LongestWait = 5 * time.Minute
	// ensurePoll is the pause between looks at a server that is starting, stopping, updating, or being started by its service manager.
	// The server is another process with no change feed to wait on, so the client looks again on this timer. A look asks the service
	// manager about the folder's service while nothing answers, so the pause is not shorter.
	ensurePoll = 250 * time.Millisecond
	// progressWindow is the stretch over which a starting server must use progressLeast of processor time to count as making progress.
	progressWindow = 15 * time.Second
	progressLeast  = 100 * time.Millisecond
	// progressLead is how far ahead of now a server that makes progress keeps the deadline, so it lasts until the next verdict.
	progressLead = progressWindow + 5*time.Second
	// sampleEvery is the shortest time between two readings that measure a server's processor time.
	sampleEvery = time.Second
	// RetireBudget bounds how long stopping a server that an older icebath left running may take, however long the wait for a ready
	// server still has to run.
	RetireBudget = 30 * time.Second
	// hostLeaving is the wait a client gives a program that stops hosting the folder with its embedded server to finish closing, when
	// its own wait for a ready server ends sooner. The program closes the folder's sessions before it closes the control channel, so the
	// next host finds every session free.
	hostLeaving = time.Minute
)

// runway is the deadline for one wait until a server becomes ready. A server that starts on a starved computer can need minutes
// of wall time for seconds of work, so the deadline moves ahead while the starting server keeps using processor time, never past
// limit. A server that does not use the processor, because it is blocked or stopped, still fails at the first deadline.
type runway struct {
	deadline, limit time.Time
	// The process the current window measures, when the window opened and the processor time the process had used then.
	pid     int
	opened  time.Time
	used    time.Duration
	sampled time.Time
}

// newRunway returns a runway that ends after wait unless a starting server earns more.
func newRunway(now time.Time, wait time.Duration) *runway {
	return &runway{deadline: now.Add(wait), limit: now.Add(max(wait, LongestWait))}
}

// extend reads how much processor time the starting server pid used, at most once a second while the deadline has not passed, and
// moves the deadline ahead when the server made progress over the last window (measure).
func (r *runway) extend(now time.Time, pid int) {
	if now.Sub(r.sampled) < sampleEvery && now.Before(r.deadline) {
		return
	}
	used, ok := processorTime(pid)
	r.measure(now, pid, used, ok)
}

// measure takes the reading at now of the processor time the starting server pid used, which ok says could be read. A server that used
// progressLeast over a whole progressWindow keeps the deadline progressLead ahead of now, never past the limit. A pid of zero and a new
// process each open a fresh window and claim nothing. A reading that failed claims nothing and keeps the window of the process it
// measures, since a reading can fail on the starved computer the runway is for, as when the ps run that reads it outlasts its bound.
func (r *runway) measure(now time.Time, pid int, used time.Duration, ok bool) {
	r.sampled = now
	switch {
	case pid <= 0:
		r.pid = 0
	case !ok:
		if r.pid != pid {
			r.pid = 0
		}
	case r.pid != pid:
		r.pid, r.opened, r.used = pid, now, used
	case now.Sub(r.opened) >= progressWindow:
		if used-r.used >= progressLeast {
			if ahead := now.Add(progressLead); ahead.After(r.deadline) {
				r.deadline = ahead
			}
			if r.deadline.After(r.limit) {
				r.deadline = r.limit
			}
		}
		r.opened, r.used = now, used
	}
}

// renew starts the wait over from now, as after a server was replaced, keeping a later deadline and limit.
func (r *runway) renew(now time.Time, wait time.Duration) {
	if deadline := now.Add(wait); deadline.After(r.deadline) {
		r.deadline = deadline
	}
	if limit := now.Add(max(wait, LongestWait)); limit.After(r.limit) {
		r.limit = limit
	}
}

// Ensuring says how Ensure may bring about a server for a settings folder.
type Ensuring struct {
	// Wait is how long a server may take to become ready. A starting server that keeps using processor time earns more, up to
	// LongestWait.
	Wait time.Duration
	// Start allows asking the OS service manager to start the folder's service when it is stopped. Without it a stopped service is
	// left stopped and the caller serves the folder itself.
	Start bool
	// Elsewhere is the sentence that says a plugin runs the profile the caller opens on another computer, or empty when the profile
	// runs here. Such a profile is neither started nor attached to on this computer.
	Elsewhere string
	// Retire stops the folder's server process pid, so a current server can take the folder over. It is called once, with
	// RetireBudget to finish, for a server that an older icebath left running, which speaks an older control protocol, and its error
	// becomes the sentence the verdict says. The kernel and the root package pass install.Daemon.Retire for the folder: it restarts a
	// server that runs under a service manager through that manager, asks any other server to finish and exit and ends it by force when
	// it stays, and refuses a server that another icebath installation runs and one it cannot match to a live server process for the
	// folder. Nil leaves such a server alone.
	Retire func(ctx context.Context, pid int) error
	// Leaving is set when the caller follows a host of the folder that stopped hosting it. A server that is stopping, or a host with a
	// control channel that does not answer, is then not waited for: the caller serves the folder itself at once and takes the folder
	// over once that host is gone. A program that is closing its embedded server is still waited for, which takes moments.
	Leaving bool
	// Waiting is called once, as soon as Ensure waits, so the caller can start work it needs only while it waits: before Ensure first
	// pauses to look at the server again, has a server an older icebath left running stopped, or asks the service manager to start the
	// folder's service, and when one look at the server takes longer than a pause between looks. A slow look calls it on another
	// goroutine, and Ensure goes on only once it returned. Nil calls nothing.
	Waiting func()
}

// Verdict is how Ensure ended.
type Verdict struct {
	Observation
	// Action is ActAttach when a ready server serves the folder, ActServeHere when the caller serves the folder itself, a reject
	// action when a server holds the folder beyond this process's reach, and empty when ctx ended first.
	Action string
	// Said says why no server is attached, in sentences a client shows as they are. It is empty when nothing needs saying.
	Said string
}

// Ensure brings about a ready server for the settings folder dir, once, and says what the caller does next. It attaches to a ready
// server, waits for a server that is starting, stopping or being updated, has a server an older icebath left running stopped, and
// asks the OS service manager to start this folder's service when it is stopped. It never installs anything, never starts a second
// service after the one it asked for, and never starts the icebath program itself: with no service to start, the caller serves the
// folder in its own process.
func Ensure(ctx context.Context, dir string, opts Ensuring) Verdict {
	if opts.Elsewhere != "" {
		return Verdict{Observation: Observation{State: StateInaccessible, Reason: ReasonElsewhere, Why: errors.New(opts.Elsewhere)},
			Action: ActRejectAccess, Said: opts.Elsewhere}
	}
	e := newEnsure(dir, opts, time.Now())
	for {
		looked, cancel := context.WithDeadline(ctx, e.track.deadline)
		var observed Observation
		if e.waited {
			observed = Observe(looked, dir)
		} else {
			observed, e.waited = observe(looked, dir, opts.Waiting)
		}
		cancel()
		if ctx.Err() != nil {
			return Verdict{Observation: observed}
		}
		verdict, done, pause := e.judge(ctx, time.Now(), observed)
		switch {
		case done:
			return verdict
		case pause <= 0:
			continue
		}
		e.waiting()
		wait := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			wait.Stop()
			return Verdict{Observation: verdict.Observation}
		case <-wait.C:
		}
	}
}

// ensure is one run of Ensure for a settings folder: what it did so far, and the runway of its wait.
type ensure struct {
	dir   string
	opts  Ensuring
	track *runway
	// Set once the service manager was asked to start the folder's service, once a server an older icebath left running was asked to
	// stop, and once a program closing its embedded server was given hostLeaving
	started, retired, leaving bool
	// Set once Waiting was called, and from the start when there is none
	waited bool
	// The observation of the latest look the deadline did not cut short, and whether there is one
	last     Observation
	answered bool
}

// newEnsure starts a run of Ensure for the settings folder dir at now.
func newEnsure(dir string, opts Ensuring, now time.Time) *ensure {
	return &ensure{dir: dir, opts: opts, track: newRunway(now, opts.Wait), waited: opts.Waiting == nil}
}

// waiting tells the caller, once, that Ensure is about to wait.
func (e *ensure) waiting() {
	if !e.waited {
		e.waited = true
		e.opts.Waiting()
	}
}

// answer returns what the look made at now tells about the server. A look is bounded by the deadline alone, so one that the server
// did not answer before the deadline was cut short by the deadline: it tells nothing new, and the server's last answer stands for it,
// with this look's reading of whether an update is in progress, which does not come from the server. Any other look is the server's
// last answer from then on.
func (e *ensure) answer(now time.Time, observed Observation) Observation {
	if observed.Reason == ReasonControlTimeout && !now.Before(e.track.deadline) && e.answered {
		last := e.last
		last.UpdatePaused = observed.UpdatePaused
		return last
	}
	e.last, e.answered = observed, true
	return observed
}

// judge decides what observed, the look at the server that ended at now, means for the wait: the verdict once Ensure is done, and
// otherwise how long to pause before the next look, which is zero when the next look comes at once. It has a server an older icebath
// left running stopped, and asks the service manager to start the folder's service, when the observation calls for it.
func (e *ensure) judge(ctx context.Context, now time.Time, observed Observation) (verdict Verdict, done bool, pause time.Duration) {
	observed = e.answer(now, observed)
	// A program that hosts the folder with an embedded server is never stopped from here: it belongs to whoever runs that program.
	if observed.Older() && !observed.Identity.Embedded && e.opts.Retire != nil && !observed.UpdatePaused {
		if e.retired {
			return Verdict{Observation: observed, Action: ActRejectVersion, Said: "A server that an older icebath left running still " +
				"serves this settings folder after it was asked to stop. Stop it where it was started."}, true, 0
		}
		e.retired = true
		e.waiting()
		retiring, stop := context.WithTimeout(ctx, RetireBudget)
		err := e.opts.Retire(retiring, observed.Identity.PID)
		stop()
		if err != nil {
			return Verdict{Observation: observed, Action: ActRejectVersion, Said: err.Error()}, true, 0
		}
		// The current server starts once the old one is gone, and gets the whole wait from then on. What the old one answered says
		// nothing about the current one.
		e.track.renew(time.Now(), e.opts.Wait)
		e.answered = false
		return Verdict{Observation: observed}, false, 0
	}
	if e.opts.Leaving && (observed.State == StateDraining && !observed.Identity.Embedded || observed.Reason == ReasonControlTimeout) {
		return Verdict{Observation: observed, Action: ActServeHere}, true, 0
	}
	action, err := Next(observed)
	switch {
	case err != nil:
		return Verdict{Observation: observed, Action: ActServeHere, Said: "This client could not make out the state of the icebath " +
			"server on this computer: " + err.Error()}, true, 0
	case action == ActAttach, action == ActServeHere:
		return Verdict{Observation: observed, Action: action}, true, 0
	case action == ActRejectVersion, action == ActRejectAccess, action == ActRejectConflict:
		said := "The icebath server running on this computer refused this client."
		if observed.Why != nil {
			said = observed.Why.Error()
		}
		return Verdict{Observation: observed, Action: action, Said: said}, true, 0
	case action == ActStartService && !e.opts.Start:
		return Verdict{Observation: observed, Action: ActServeHere}, true, 0
	case action == ActStartService && !e.started:
		e.started = true
		e.waiting()
		asked, cancel := context.WithDeadline(ctx, e.track.deadline)
		err := observed.Service.Start(asked)
		cancel()
		if err != nil {
			observed.State, observed.Reason, observed.Why = StateInaccessible, install.ServiceCommandFailed, err
			return Verdict{Observation: observed, Action: ActServeHere, Said: err.Error()}, true, 0
		}
		// The service manager took time to answer, which the wait counts.
		now = time.Now()
	}
	// A server seen starting is measured, so one that makes progress on a starved computer is not given up on.
	if observed.State == StateStarting || action == ActWaitService || action == ActStartService {
		e.track.extend(now, starting(e.dir, observed))
	}
	// A program that stops hosting the folder is waited for until it has closed, so the next host finds none of the folder's sessions
	// still held by that program.
	if observed.State == StateDraining && observed.Identity.Embedded && !e.leaving {
		e.leaving = true
		e.track.renew(now, hostLeaving)
	}
	switch {
	case now.Before(e.track.deadline):
		return Verdict{Observation: observed}, false, min(ensurePoll, e.track.deadline.Sub(now))
	case observed.State == StateDraining && observed.Identity.Embedded:
		observed.Reason = ReasonDeadline
		return Verdict{Observation: observed, Action: ActServeHere, Said: "The program that hosted this settings folder did not finish " +
			"closing in time."}, true, 0
	case observed.UpdatePaused:
		observed.Reason = ReasonUpdate
		return Verdict{Observation: observed, Action: ActServeHere, Said: "An icebath update is in progress on this computer and did " +
			"not finish in time, so its server was not used."}, true, 0
	}
	observed.Reason = ReasonDeadline
	return Verdict{Observation: observed, Action: ActServeHere, Said: "The icebath server on this computer did not become ready in time."},
		true, 0
}

// observe looks at the server for dir like Observe. A look that takes longer than a pause between looks is a wait as well, so then it
// calls waiting and reports that it did. It returns only once waiting returned.
func observe(ctx context.Context, dir string, waiting func()) (Observation, bool) {
	began := time.Now()
	called := make(chan struct{})
	slow := time.AfterFunc(ensurePoll, func() {
		defer close(called)
		waiting()
	})
	observed := Observe(ctx, dir)
	if !slow.Stop() {
		<-called
		return observed, true
	}
	if time.Since(began) < ensurePoll {
		return observed, false
	}
	// The timer was due and had not run yet, as on a computer too busy to run it in time: the look was a wait all the same.
	waiting()
	return observed, true
}

// starting returns which process runs the server that is starting for dir: the process that answered, or when none answered, the
// process the registry records as keeping the folder (install.Process.Keeps), or zero.
func starting(dir string, observed Observation) int {
	if observed.Identity.PID > 0 {
		return observed.Identity.PID
	}
	for _, process := range install.OfSettings(install.Processes(), dir) {
		if process.Keeps() && process.PID != os.Getpid() {
			return process.PID
		}
	}
	return 0
}

// Attach starts or locates a ready server for dir like Ensure and connects the client identity id to it through Local. It returns
// a nil connection when the verdict is not ActAttach, and when the server did not give a ticket, which the verdict then says. The
// caller runs release once it is done with the connection, which closes it for good: a connection never released stays open on both
// ends, because its keepalive pings keep it alive.
func Attach(ctx context.Context, dir string, id *Identity, opts Ensuring) (conn *connect.Client, verdict Verdict, release func()) {
	verdict = Ensure(ctx, dir, opts)
	if verdict.Action != ActAttach {
		return nil, verdict, nil
	}
	conn, identity, release, err := Local(ctx, dir, id)
	if err != nil {
		verdict.Action, verdict.Reason, verdict.Why = ActServeHere, ReasonTicket, err
		verdict.Said = "The icebath server running on this computer could not be reached: " + err.Error()
		return nil, verdict, nil
	}
	verdict.Identity = identity
	return conn, verdict, release
}

// Message is what a client shows when it has no server to attach to: what happened and what to do when the verdict says so, and
// otherwise the state of the server and its reason.
func (v Verdict) Message() string {
	switch {
	case v.Said != "":
		return v.Said
	case v.Why != nil:
		return v.Why.Error()
	case v.Reason != "":
		return "This settings folder's icebath server is " + v.State + " (" + v.Reason + ")."
	}
	return "This settings folder's icebath server is " + v.State + "."
}
