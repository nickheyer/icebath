package turns

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/files"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/runner"
	runnerconfig "github.com/nickheyer/icebath/v2/internal/runner/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Words the room keeps for why a reply waits or failed, beyond those a provider gives
const (
	// A reply stopped at the limit of its time
	deadline = "turn_deadline_exceeded"
	// A lost reply no record of whose run was found
	unknownWhy = "outcome_unknown"
	// A reply cut off time after time as the icebath that ran it went away
	cutWhy = "run_cut_off"
)

// Wait before the next try at starting a reply of a room, and when it is over
type delay struct {
	length time.Duration
	until  time.Time
}

// One try at a reply running in this icebath, from its start to the move that ends it
type attempt struct {
	runtime *Runtime
	// Room and member as they were read when the try started, and the settings of the member's profile
	found    room.Room
	member   room.Member
	settings *config.Config
	// The task at this try, the try as the store started it, and what the run of it is known by among the runs of its profile
	task   room.Task
	try    room.Attempt
	origin string
	// Hooks of the member's profile hear what the member does
	observed bool
	// The member answers from another icebath, which runs the reply: nothing of it runs here, and a stop here leaves it going there. The
	// run there, which an approval it asks names in place of a session
	remote    bool
	elsewhere string
	// Told that the session of the run asks or goes on elsewhere, that the run ended, and that nothing more is done for the try
	changed chan struct{}
	over    chan struct{}
	done    chan struct{}
	once    sync.Once
	// Session the room has the member answer in, and the prompt the room was told the reply waits on; the worker's alone
	seated string
	asked  string

	mu  sync.Mutex
	run *runner.Run
	// The run ended, and the worker of the room left the try to itself
	ended     bool
	abandoned bool
	// Why this icebath stopped the run, empty while it did not, and whether the run was asked to stop
	why    string
	halted bool
	// Approval prompts of the session as they last changed, and whether they changed since the worker looked
	prompts  []runner.Approval
	prompted bool
	// Events the hooks were told so far, and the prompts they were told of last
	seq    int64
	opened string
}

// Says that nothing more is done for the try
func (a *attempt) finish() {
	a.once.Do(func() { close(a.done) })
}

// Told by the runner host that the run ended: the try is no longer among those running here, and one its worker left to itself is over
func (a *attempt) ran(run *runner.Run) {
	a.runtime.forget(a)
	a.mu.Lock()
	a.run, a.ended = run, true
	abandoned := a.abandoned
	a.mu.Unlock()
	close(a.over)
	if abandoned {
		a.finish()
	}
}

// Leaves the try to itself, nothing more written for it by its worker: over once its run ended. False when it was left before
func (a *attempt) abandon() bool {
	a.mu.Lock()
	first := !a.abandoned
	a.abandoned = true
	ended := a.ended
	a.mu.Unlock()
	if ended {
		a.finish()
	}
	return first
}

// Whether the try was left to itself
func (a *attempt) left() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.abandoned
}

// Stops the run of the try, saying why, once: the first reason given is the one its run records. A try whose run is not there yet
// keeps the reason, and is stopped for it once the run is
func (a *attempt) halt(why string) {
	a.mu.Lock()
	a.why = cmp.Or(a.why, why)
	why = a.why
	asked := a.halted
	a.halted = a.halted || a.run != nil
	a.mu.Unlock()
	if a.remote {
		// The run is the other icebath's: its follower is woken, and stops it there only for a stop asked in the room
		select {
		case a.changed <- struct{}{}:
		default:
		}
		return
	}
	if !asked {
		a.runtime.host.CancelOf(a.member.Profile, room.Source, a.origin, why)
	}
}

// Session the run is in, empty before one is made for it
func (a *attempt) session() string {
	a.mu.Lock()
	run := a.run
	a.mu.Unlock()
	if run == nil {
		return ""
	}
	return run.Current()
}

// Puts the try among those running in this icebath
func (r *Runtime) enter(a *attempt) {
	r.mu.Lock()
	r.attempts[a.origin] = a
	r.mu.Unlock()
}

// Takes the try out of those running in this icebath
func (r *Runtime) forget(a *attempt) {
	r.mu.Lock()
	if r.attempts[a.origin] == a {
		delete(r.attempts, a.origin)
	}
	r.mu.Unlock()
}

// When a reply of the room by a member of the profile may start: the zero time for at once, else when the wait after a start that
// failed, or the hold on a profile whose folder moves, is over
func (r *Runtime) waits(id, profile string) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	var until time.Time
	if waited := r.backoff[id]; waited.until.After(now) {
		until = waited.until
	}
	held, ok := r.held[profile]
	switch {
	case ok && !held.After(now):
		delete(r.held, profile)
	case ok && held.After(until):
		until = held
	}
	return until
}

// Has the next try at starting a reply of the room wait, twice as long as the last time up to the most; when the wait is over
func (r *Runtime) backOff(id string) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	waited := r.backoff[id]
	waited.length = min(max(waited.length*2, routeBackoff), routeBackoffMost)
	waited.until = time.Now().Add(waited.length)
	r.backoff[id] = waited
	return waited.until
}

// Session the member answers in as the room has it, empty for a member that never answered or whose session is no longer a session
// of its profile, such as one a person deleted: its next reply starts a session of its own
func (r *Runtime) sessionOf(ctx context.Context, found room.Room, member room.Member) string {
	session, err := r.store.Session(ctx, found.ID, member.ID)
	if err != nil || session == "" {
		return ""
	}
	kept, err := r.host.Store(r.host.Settings(member.Profile))
	if err != nil {
		return session
	}
	held, err := kept.Get(ctx, session)
	if errors.Is(err, sessions.ErrNotFound) || err == nil && held.GetProfile() != member.Profile {
		return ""
	}
	return session
}

// Starts the first reply that waits in the queue of the room and follows it to its end; false when none waits, none may start yet, or
// the start was refused, as it is while an earlier reply of the room is not over
func (w *worker) next(ctx context.Context, found room.Room) bool {
	r := w.runtime
	if r.stopping() {
		return false
	}
	queued, err := r.store.Tasks(ctx, found.ID, room.Queued)
	if err != nil {
		if !w.fenced(err) {
			r.troubled(ctx, err, "The replies that wait in a room could not be listed")
		}
		return false
	}
	if len(queued) == 0 {
		return false
	}
	task := queued[0]
	member, seated := found.Member(task.Work.Member)
	if until := r.waits(found.ID, member.Profile); !until.IsZero() {
		w.wait(until)
		return false
	}
	try, err := r.store.Start(ctx, task.Identity, w.lease, task.Cancels)
	switch {
	case w.fenced(err) || moved(err):
		return false
	case err != nil:
		r.troubled(ctx, err, "A reply of a room could not be started")
		return false
	}
	// The task as the queue gave it is at the try before, and what is written of this try names this one
	task.Status, task.Generation = room.Running, try.Generation
	a := &attempt{runtime: r, found: found, member: member, settings: r.host.Settings(member.Profile), task: task, try: try,
		origin: room.Origin(task.Identity, try.Generation), changed: make(chan struct{}, 1), over: make(chan struct{}),
		done: make(chan struct{})}
	if !seated {
		w.unstarted(ctx, a, errors.New("The room no longer seats the member this reply is of."))
		return true
	}
	w.answer(ctx, a)
	return true
}

// Has the member answer: the start of the try written to the log, the files of the messages handed over, and the reply run in the
// hidden session of the member, one made for its first reply, with the tools of its profile but those that ask the person. The run
// is followed to its end and the reply ended by what came of it
func (w *worker) answer(ctx context.Context, a *attempt) {
	r := w.runtime
	if _, _, err := r.store.Append(ctx, policy.Started(a.found, a.task)); err != nil && !w.fenced(err) {
		r.troubled(ctx, err, "The start of a reply could not be written to the log of its room")
	}
	if w.lost {
		a.finish()
		return
	}
	if a.member.Remote() {
		a.remote = true
		r.enter(a)
		defer r.forget(a)
		w.remote(ctx, a)
		return
	}
	media, lines, err := files.Hand(ctx, r.store, r.shells, a.settings, a.task)
	if err != nil {
		w.unstarted(ctx, a, err)
		return
	}
	a.seated = r.sessionOf(ctx, a.found, a.member)
	a.observed = r.fire.Has(a.settings, hooks.RoomMemberActivity)
	request := runner.Request{Profile: a.member.Profile, Source: room.Source, Origin: a.origin, Title: "Room: " + a.found.Name,
		Session: a.seated, Text: a.task.Work.Prompt + lines, Media: media, Instructions: policy.Instructions(a.found, a.member), Hidden: true,
		Watch: a.watch}
	// The try is among those running here before its run is, so a stop of its profile or of icebath that comes meanwhile is kept
	r.enter(a)
	run, err := r.host.Dispatch(ctx, request, a.ran)
	if err != nil {
		r.forget(a)
		w.unstarted(ctx, a, err)
		return
	}
	a.mu.Lock()
	a.run = run
	why := a.why
	a.mu.Unlock()
	if why != "" {
		a.halt(why)
	}
	r.mu.Lock()
	delete(r.backoff, a.found.ID)
	r.mu.Unlock()
	log.Info().Str("room", a.found.ID).Str("member", a.member.ID).Str("task", a.task.Task).Int64("try", a.try.Generation).
		Str("run", run.ID).Msg("A member of a room answers")
	w.follow(ctx, a)
	if w.lost {
		// The room is another's by now: nothing more is written for the reply, which whoever holds the room finds by its run
		a.abandon()
		return
	}
	w.conclude(ctx, a)
	a.finish()
}

// Ends a try whose run never began: back in the queue when icebath stops or the file of the rooms was busy, the room tried again
// after a wait that doubles; else put off with why in words the room shows, for the person to have tried again or let go
func (w *worker) unstarted(ctx context.Context, a *attempt, cause error) {
	r := w.runtime
	defer a.finish()
	if err := files.Clear(r.config, a.task); err != nil {
		log.Warn().Str("room", a.found.ID).Str("task", a.task.Task).Err(err).Msg("The files handed to a reply that did not start stay behind")
	}
	why := strs.Fit(strs.Full(cause.Error()), maxReason, "…")
	move := func() error {
		_, err := r.store.DeferRunning(ctx, a.try, why)
		return err
	}
	if errors.Is(cause, runner.ErrStopping) || errors.Is(cause, runner.ErrBusy) || errors.Is(cause, room.ErrBusy) {
		move = func() error {
			_, err := r.store.RequeueRunning(ctx, a.try)
			return err
		}
		if !errors.Is(cause, runner.ErrStopping) {
			w.wait(r.backOff(a.found.ID))
		}
	}
	if w.land(ctx, move) {
		log.Warn().Str("room", a.found.ID).Str("member", a.member.ID).Str("task", a.task.Task).Err(cause).
			Msg("A reply of a room could not be started")
	}
}

// Makes the move that ends a try, again while it fails for no reason of the reply or of the lease, each wait twice the one before
// up to the most, the lease renewed meanwhile; whether it landed. A reply moved by another hand and a lease lost end the tries, and
// so do a few failures as icebath stops, when the next icebath finds the reply by its run
func (w *worker) land(ctx context.Context, move func() error) bool {
	r := w.runtime
	wait := activePoll
	for tries := 1; ; tries++ {
		err := move()
		switch {
		case err == nil:
			return true
		case w.fenced(err):
			return false
		case moved(err):
			log.Info().Str("room", w.binding.Room).Err(err).Msg("A reply of a room was moved on by another hand before its end was written")
			return false
		case r.stopping() && tries >= appendTries:
			r.troubled(ctx, err, "The end of a reply could not be written as icebath stopped")
			return false
		}
		r.troubled(ctx, err, "The end of a reply could not be written, which is tried again")
		time.Sleep(wait)
		wait = min(wait*2, routeBackoffMost)
		if !w.renew(ctx) {
			return false
		}
	}
}

// Follows the run of the try until it ended: every active poll, and at once when its session asks or goes on elsewhere, the lease is
// renewed and the try looked at. A lease lost stops the run and ends the following with nothing more written
func (w *worker) follow(ctx context.Context, a *attempt) {
	tick := time.NewTicker(activePoll)
	defer tick.Stop()
	for {
		select {
		case <-a.over:
			return
		case <-a.changed:
		case <-tick.C:
		}
		if w.renew(ctx) {
			w.look(ctx, a)
		}
		if w.lost {
			a.halt(lostWhy)
			return
		}
	}
}

// One look at a try that runs: the session its run is in noted for its member, a stop asked of it in the room passed on to its run,
// and its approvals taken to the room and their answers back
func (w *worker) look(ctx context.Context, a *attempt) {
	r := w.runtime
	w.seat(ctx, a, a.session())
	if w.lost {
		return
	}
	task, err := r.store.Task(ctx, a.task.Identity)
	switch {
	case err != nil && moved(err):
		w.lost = true
	case err != nil:
		r.troubled(ctx, err, "A reply that runs could not be read")
	case task.Generation != a.try.Generation || task.Status != room.Running && task.Status != room.Stopping:
		// Only another holder of the room moves a try that runs, so the room is no longer this worker's
		w.lost = true
	case task.Status == room.Stopping:
		a.halt(stopWhy)
	default:
		w.asks(ctx, a)
	}
}

// Notes that the member answers in the session from now on, once for each session its replies move to
func (w *worker) seat(ctx context.Context, a *attempt, session string) {
	if session == "" || session == a.seated {
		return
	}
	err := w.runtime.store.Seat(ctx, a.found.ID, a.member.ID, session)
	switch {
	case err == nil:
		a.seated = session
	case !w.fenced(err):
		w.runtime.troubled(ctx, err, "The session a member of a room answers in could not be noted")
	}
}

// How the run of a try came out for its task
type verdict struct {
	// It was cut off with nothing to show for it, so the reply waits its turn again
	again bool
	// It was cut off time after time, so the reply is put off for the word given
	off string
	// It settled or failed, with what is kept of it
	outcome string
	result  room.Result
}

// The verdict of a reply that failed for the words given, cut to what is kept of a failure
func failure(why, cause string, timeout time.Duration) verdict {
	why = strs.Filled(why, "The reply failed without saying why.")
	kept := strs.Fit(why, maxError, "…")
	return verdict{outcome: room.Failed, result: room.Result{Error: kept, Reason: policy.Reason(cause, why), Truncated: kept != why,
		Timeout: int64(timeout / time.Second)}}
}

// What a run of the reply came to, from how its reply ended: one cut off by what is no doing of the reply waits its turn again, as
// icebath stopping, its profile's folder moving, its session deleted, the room passing to another icebath, or the icebath that ran it
// going away, the last only a few times; one stopped at the limit of its time, stopped otherwise or failed has failed; any other
// settled with its text, the files it shares by MEDIA: tags kept in the room for the event its reply is written under. Session is the
// one the reply was written in. The runner ends a run whose icebath went away before it did as cut, once its keeper found it and it was
// not taken up again; one the room asked to stop that went away so is told with the room's words first, then the runner's
func (r *Runtime) judge(ctx context.Context, found room.Room, member room.Member, task room.Task, reply runner.Reply, session string) (verdict,
	error) {
	settings := r.host.Settings(member.Profile)
	crashed := reply.Halt == runner.HaltCut
	ours := func(why string) bool { return reply.Failure == why || strings.HasPrefix(reply.Failure, why+" ") }
	cut := reply.Halt == runner.HaltShutdown || reply.Halt == runner.HaltProfile || reply.Halt == runner.HaltSession ||
		reply.Halt == runner.HaltPaused || reply.Halt == runner.HaltAsked && (ours(lostWhy) || ours(movedWhy) || ours(shutWhy))
	switch {
	case crashed && task.Generation >= cutTries:
		return verdict{off: cutWhy}, nil
	case crashed || cut:
		return verdict{again: true}, nil
	case reply.Halt == runner.HaltIdle:
		return failure(reply.Failure, deadline, settings.GetDuration(runnerconfig.Idle)), nil
	case reply.Halt == runner.HaltLimit:
		return failure(reply.Failure, deadline, 0), nil
	case reply.Stopped:
		return failure(strs.Filled(reply.Failure, "The reply was stopped before it ended."), "", 0), nil
	case strings.TrimSpace(reply.Failure) != "":
		return failure(reply.Failure, reply.Cause, 0), nil
	}
	text, shared, err := files.Share(ctx, r.store, r.host, r.shells, settings, found.Binding(), policy.ReplyID(task), session, nil,
		reply.Text)
	if err != nil {
		return verdict{}, err
	}
	// The policy cuts a reply to what a room keeps as it writes it and says so in the text, so the text is kept past that length, as
	// far as a result takes it
	truncated := len(text) > policy.MaxTextBytes
	if len(text) > 2*policy.MaxTextBytes {
		text = strings.ToValidUTF8(text[:2*policy.MaxTextBytes], "")
	}
	return verdict{outcome: room.Settled, result: room.Result{Text: text, Files: shared, Truncated: truncated}}, nil
}

// Ends the try by what came of its run, in one move of its task: back in the queue when it was cut off; cancelled when a stop of the
// room stopped it, or settled all the same when it ended by itself before the stop reached it; else settled or failed. The session
// the reply ended in is noted for its member and the files handed to it are removed first
func (w *worker) conclude(ctx context.Context, a *attempt) {
	r := w.runtime
	reply := a.run.Reply
	w.seat(ctx, a, cmp.Or(reply.Session, a.run.Current()))
	if w.lost || a.left() {
		a.abandon()
		return
	}
	if err := files.Clear(r.config, a.task); err != nil {
		log.Warn().Str("room", a.found.ID).Str("task", a.task.Task).Err(err).Msg("The files handed to a reply that ended stay behind")
	}
	if reply.Halt == runner.HaltProfile {
		r.hold(a.member.Profile)
	}
	if failed := strings.TrimSpace(reply.Failure); failed != "" && !reply.Stopped {
		a.tell("turn.error", failed, "")
	}
	var ruled verdict
	judged := false
	how := ""
	landed := w.land(ctx, func() error {
		task, err := r.store.Task(ctx, a.task.Identity)
		if err != nil {
			return err
		}
		stopping := task.Status == room.Stopping && task.Generation == a.try.Generation
		if stopping && reply.Stopped {
			how = room.Cancelled
			_, err = r.store.CompleteStop(ctx, a.task.Identity, task.Cancel, task.Cancels)
			return err
		}
		if !judged {
			if ruled, err = r.judge(ctx, a.found, a.member, a.task, reply, cmp.Or(reply.Session, a.seated)); err != nil {
				return err
			}
			judged = true
		}
		switch {
		case stopping:
			how = ruled.outcome
			_, err = r.store.SettleStopping(ctx, a.task.Identity, w.lease, a.try.Generation, task.Cancels, "settle:"+a.run.ID, ruled.outcome,
				ruled.result)
		case ruled.again:
			how = room.Queued
			_, err = r.store.RequeueRunning(ctx, a.try)
		default:
			how = ruled.outcome
			_, err = r.store.Settle(ctx, a.try, "settle:"+a.run.ID, ruled.outcome, ruled.result)
		}
		// A reply the room can't keep as it came, such as one whose text takes more than a result holds, has failed for that
		if errors.Is(err, room.ErrInvalid) && ruled.outcome == room.Settled {
			ruled = failure(strs.Full(err.Error()), "", 0)
			return errors.New("The reply could not be kept as it came, so it is kept as failed.")
		}
		// A stop asked between the look at the reply and its move is seen at the next try
		if errors.Is(err, room.ErrStaleTask) && !stopping && task.Status == room.Running {
			if now, read := r.store.Task(ctx, a.task.Identity); read == nil && now.Status == room.Stopping {
				return errors.New("A stop was asked of the reply as its end was written, so it is ended as stopped.")
			}
		}
		return err
	})
	if landed {
		log.Info().Str("room", a.found.ID).Str("member", a.member.ID).Str("task", a.task.Task).Int64("try", a.try.Generation).
			Str("run", a.run.ID).Str("came", how).Msg("A reply of a room ended")
	}
}
