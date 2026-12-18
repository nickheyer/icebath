package client

import (
	"context"
	"errors"
	"os"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/install"
)

const (
	// LongestWait is the most a client waits for a starting server that keeps making progress.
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
	// sampleEvery is the shortest time between two readings of a server's processor time.
	sampleEvery = time.Second
	// retireBudget bounds the stop of a server an older icebath left running, whatever remains of the wait for a ready server.
	retireBudget = 30 * time.Second
	// windowLeaving is the least a client waits for a terminal window that stops hosting the folder to finish closing. The window's own
	// exit watchdog ends it before then under the default settings.
	windowLeaving = time.Minute
)

// runway is the deadline of one wait for a server to become ready. A server that starts on a starved computer can need minutes of
// wall time for seconds of work, so the deadline moves ahead while the starting server keeps using processor time, never past limit.
// A server that uses none, because it is blocked or stopped, still fails at the first deadline.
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

// extend takes one reading of the starting server pid and moves the deadline ahead when the server made progress over the last
// window. A pid of zero, a process that cannot be read and a new process each open a fresh window and claim nothing.
func (r *runway) extend(now time.Time, pid int) {
	if now.Sub(r.sampled) < sampleEvery && now.Before(r.deadline) {
		return
	}
	r.sampled = now
	used, ok := processorTime(pid)
	switch {
	case pid <= 0 || !ok:
		r.pid = 0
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
	// Start allows asking the OS service manager to start a stopped service of the folder. Without it a stopped service is left
	// stopped and the caller serves the folder itself.
	Start bool
	// Elsewhere is the sentence that says a plugin runs the profile the caller opens on another computer, or empty when the profile
	// runs here. Such a profile is neither started nor attached to on this computer.
	Elsewhere string
	// Retire stops the server process pid of the folder, so a current server can take the folder over. It is called once for a
	// server that an older icebath left running, which speaks an older control protocol. Nil leaves such a server alone.
	Retire func(ctx context.Context, pid int) error
	// Leaving is set when the caller follows a host of the folder that stopped hosting it. A server that is stopping, or a host whose
	// control channel does not answer, is then not waited for: the caller serves the folder itself at once and takes the folder over
	// once that host is gone. A window that is closing is still waited for, which takes moments.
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
	// Said tells the person why no server is attached, in sentences. It is empty when nothing needs saying.
	Said string
}

// Ensure brings about a ready server for the settings folder dir, once, and says what the caller does next. It attaches to a ready
// server, waits for one that is starting, stopping or being updated, has a server an older icebath left running stopped, and asks the
// OS service manager to start a stopped service of this folder. It never installs anything, never starts a second service after the
// one it asked for, and never starts the icebath program itself: with no service to start, the caller serves the folder in its own
// process.
func Ensure(ctx context.Context, dir string, opts Ensuring) Verdict {
	if opts.Elsewhere != "" {
		return Verdict{Observation: Observation{State: StateInaccessible, Reason: ReasonElsewhere, Why: errors.New(opts.Elsewhere)},
			Action: ActRejectAccess, Said: opts.Elsewhere}
	}
	track := newRunway(time.Now(), opts.Wait)
	started, retired, leaving := false, false, false
	// waited is set once Waiting was called, and from the start when there is none
	waited := opts.Waiting == nil
	// waiting tells the caller, once, that Ensure is about to wait.
	waiting := func() {
		if !waited {
			waited = true
			opts.Waiting()
		}
	}
	for {
		looked, cancel := context.WithDeadline(ctx, track.deadline)
		var observed Observation
		if waited {
			observed = Observe(looked, dir)
		} else {
			observed, waited = observe(looked, dir, opts.Waiting)
		}
		if ctx.Err() != nil {
			cancel()
			return Verdict{Observation: observed}
		}
		// A terminal window that hosts the folder is never stopped from here: it belongs to the person using it.
		if observed.Older() && !observed.Identity.Window && opts.Retire != nil && !observed.UpdatePaused {
			if retired {
				cancel()
				return Verdict{Observation: observed, Action: ActRejectVersion, Said: "A server of an older icebath still serves this " +
					"settings folder after it was asked to stop. Stop it where it was started."}
			}
			retired = true
			cancel()
			waiting()
			retiring, stop := context.WithTimeout(ctx, retireBudget)
			err := opts.Retire(retiring, observed.Identity.PID)
			stop()
			if err != nil {
				return Verdict{Observation: observed, Action: ActRejectVersion, Said: err.Error()}
			}
			// The current server starts once the old one is gone, and gets the whole wait from then on.
			track.renew(time.Now(), opts.Wait)
			continue
		}
		cancel()
		if opts.Leaving && (observed.State == StateDraining && !observed.Identity.Window || observed.Reason == ReasonControlTimeout) {
			return Verdict{Observation: observed, Action: ActServeHere}
		}
		action, err := Next(observed)
		switch {
		case err != nil:
			return Verdict{Observation: observed, Action: ActServeHere, Said: "The state of the icebath server on this computer could not " +
				"be told: " + err.Error()}
		case action == ActAttach, action == ActServeHere:
			return Verdict{Observation: observed, Action: action}
		case action == ActRejectVersion, action == ActRejectAccess, action == ActRejectConflict:
			said := "The icebath server running on this computer refused this terminal."
			if observed.Why != nil {
				said = observed.Why.Error()
			}
			return Verdict{Observation: observed, Action: action, Said: said}
		case action == ActStartService && !opts.Start:
			return Verdict{Observation: observed, Action: ActServeHere}
		case action == ActStartService && !started:
			started = true
			waiting()
			asked, cancel := context.WithDeadline(ctx, track.deadline)
			err := observed.Service.Start(asked)
			cancel()
			if err != nil {
				observed.State, observed.Reason, observed.Why = StateInaccessible, install.ServiceCommandFailed, err
				return Verdict{Observation: observed, Action: ActServeHere, Said: err.Error()}
			}
		}
		// A server seen starting is measured, so one that makes progress on a starved computer is not given up on.
		now := time.Now()
		if observed.State == StateStarting || action == ActWaitService || action == ActStartService {
			track.extend(now, starting(dir, observed))
		}
		// A window that stops hosting the folder is waited for until it has closed, so the next host finds none of the folder's sessions
		// still held by that window.
		if observed.State == StateDraining && observed.Identity.Window && !leaving {
			leaving = true
			track.renew(now, windowLeaving)
		}
		switch {
		case now.Before(track.deadline):
		case observed.State == StateDraining && observed.Identity.Window:
			observed.Reason = ReasonDeadline
			return Verdict{Observation: observed, Action: ActServeHere, Said: "The icebath window that hosted this settings folder did not " +
				"finish closing in time."}
		case observed.UpdatePaused:
			observed.Reason = ReasonUpdate
			return Verdict{Observation: observed, Action: ActServeHere, Said: "An update of icebath is in progress on this computer and did " +
				"not finish in time, so its server was not used."}
		default:
			observed.Reason = ReasonDeadline
			return Verdict{Observation: observed, Action: ActServeHere, Said: "The icebath server on this computer did not become ready in time."}
		}
		waiting()
		wait := time.NewTimer(min(ensurePoll, track.deadline.Sub(now)))
		select {
		case <-ctx.Done():
			wait.Stop()
			return Verdict{Observation: observed}
		case <-wait.C:
		}
	}
}

// observe looks at the server of dir like Observe. A look that takes longer than a pause between looks is a wait as well, so then it
// calls waiting and reports that it did. It returns only once waiting returned.
func observe(ctx context.Context, dir string, waiting func()) (Observation, bool) {
	called := make(chan struct{})
	slow := time.AfterFunc(ensurePoll, func() {
		defer close(called)
		waiting()
	})
	observed := Observe(ctx, dir)
	if slow.Stop() {
		return observed, false
	}
	<-called
	return observed, true
}

// starting returns the process of the server that is starting for dir: the one that answered, else the one the process registry
// holds for the folder, else zero.
func starting(dir string, observed Observation) int {
	if observed.Identity.PID > 0 {
		return observed.Identity.PID
	}
	for _, process := range install.OfSettings(install.Processes(), dir) {
		if process.Purpose == install.Server && process.PID != os.Getpid() {
			return process.PID
		}
	}
	return 0
}

// Attach starts or locates a ready server for dir (like Ensure) and connects window to it. Returns a nil
// connection if the verdict is not ActAttach or if the server did not issue a ticket (described in verdict).
// Callers must invoke release when finished to close the connection permanently. Unreleased connections stay
// open on both ends due to keepalive pings.
func Attach(ctx context.Context, dir string, window *Window, opts Ensuring) (conn *connect.Client, verdict Verdict, release func()) {
	verdict = Ensure(ctx, dir, opts)
	if verdict.Action != ActAttach {
		return nil, verdict, nil
	}
	conn, identity, release, err := Local(ctx, dir, window)
	if err != nil {
		verdict.Action, verdict.Reason, verdict.Why = ActServeHere, ReasonTicket, err
		verdict.Said = "The icebath server running on this computer could not be reached: " + err.Error()
		return nil, verdict, nil
	}
	verdict.Identity = identity
	return conn, verdict, release
}

// Message is what a client shows when it has no server to attach to: what happened and what to do when the verdict says so, else the
// state of the server and its reason.
func (v Verdict) Message() string {
	switch {
	case v.Said != "":
		return v.Said
	case v.Why != nil:
		return v.Why.Error()
	case v.Reason != "":
		return "The icebath server of this settings folder is " + v.State + " (" + v.Reason + ")."
	}
	return "The icebath server of this settings folder is " + v.State + "."
}
