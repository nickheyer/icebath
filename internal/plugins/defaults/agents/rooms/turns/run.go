package turns

import (
	"cmp"
	"context"
	"errors"
	"fmt"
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
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Deferral and failure reason codes recorded in room task results.
const (
	// Reply halted due to idle or total turn timeout.
	deadline = "turn_deadline_exceeded"
	// Lost reply with no recorded run.
	unknownWhy = "outcome_unknown"
	// Reply cut off repeatedly by exiting host processes.
	cutWhy = "run_cut_off"
)

// refusedWhy is recorded when the room member guard rejects a member before or during admission.
const refusedWhy = "The room no longer lets this member answer from its profile. Check the room's members, then try the reply again."

// Additional member guard operation names beyond room store defaults.
const (
	guardResume  = "resume"
	guardApprove = "approve"
)

// delay tracks per-room exponential backoff before retrying a failed reply start.
type delay struct {
	length time.Duration
	until  time.Time
}

// attempt tracks a single in-flight reply execution from start to conclusion.
type attempt struct {
	runtime *Runtime
	// Room, member, and profile config captured when the attempt started.
	found    room.Room
	member   room.Member
	settings *config.Config
	// Task, store attempt handle, and runner origin identifier.
	task   room.Task
	try    room.Attempt
	origin string
	// True when the member's profile subscribes to RoomMemberActivity hooks.
	observed bool
	// True for remote members running on a peer host, while elsewhere stores "peer-run:<run_id>".
	remote    bool
	elsewhere string
	// Signals for prompt/session changes, run completion, and full worker teardown.
	changed chan struct{}
	over    chan struct{}
	done    chan struct{}
	once    sync.Once
	// Worker-owned session tracking, active prompt ID, mismatched seat session, and logged withheld prompt.
	seated   string
	asked    string
	unbound  string
	withheld string

	mu  sync.Mutex
	run *runner.Run
	// Run completion and worker abandonment flags.
	ended     bool
	abandoned bool
	// Recorded stop reason and whether cancellation was already requested.
	why    string
	halted bool
	// Latest approval prompts and dirty flag for worker sync.
	prompts  []runner.Approval
	prompted bool
	// Hook activity sequence counter and last opened request ID.
	seq    int64
	opened string
	// Accumulated data-use tags attached to emitted hook events.
	uses []string
	// Tool a remote member's run reports it is in now and the time of its latest step, read from the peer's status.
	far   string
	farAt time.Time
	// tally collects a local reply's tool calls and the tool it is in now.
	tally room.Tally
}

// finish closes a.done once to unblock callers waiting on attempt teardown.
func (a *attempt) finish() {
	a.once.Do(func() { close(a.done) })
}

// ran is the runner completion callback that records the finished run and signals waiters.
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

// abandon marks the attempt abandoned by its worker and finishes teardown if the run has already ended.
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

// left reports whether the attempt was abandoned by its worker.
func (a *attempt) left() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.abandoned
}

// halt cancels the attempt's run with the first supplied reason, deferring cancellation until dispatch if run is not yet set.
func (a *attempt) halt(why string) {
	a.mu.Lock()
	a.why = cmp.Or(a.why, why)
	why = a.why
	asked := a.halted
	a.halted = a.halted || a.run != nil
	a.mu.Unlock()
	if a.remote {
		// Remote runs are monitored by trace, so wake it to propagate room-level stops.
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

// session returns the current session ID for the run, or "" if not yet assigned.
func (a *attempt) session() string {
	a.mu.Lock()
	run := a.run
	a.mu.Unlock()
	if run == nil {
		return ""
	}
	return run.Current()
}

// enter registers an active attempt by origin.
func (r *Runtime) enter(a *attempt) {
	r.mu.Lock()
	r.attempts[a.origin] = a
	r.mu.Unlock()
}

// forget removes an attempt from active tracking if it still matches a.
func (r *Runtime) forget(a *attempt) {
	r.mu.Lock()
	if r.attempts[a.origin] == a {
		delete(r.attempts, a.origin)
	}
	r.mu.Unlock()
}

// waits returns the earliest time a reply for room id and profile may start, or zero if ready immediately.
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

// backOff doubles the room retry delay up to routeBackoffMost and returns its expiration time.
func (r *Runtime) backOff(id string) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	waited := r.backoff[id]
	waited.length = min(max(waited.length*2, routeBackoff), routeBackoffMost)
	waited.until = time.Now().Add(waited.length)
	r.backoff[id] = waited
	return waited.until
}

// sessionOf returns the member's stored room session if it still exists, belongs to the profile and room source, and is bound to this seat.
// Updates the session title if the room was renamed, logging any relabel failure without failing the reply.
func (r *Runtime) sessionOf(ctx context.Context, found room.Room, member room.Member, title string) string {
	session, err := r.store.Session(ctx, found.ID, member.ID)
	if err != nil || session == "" {
		return ""
	}
	kept, err := r.host.Store(r.host.Settings(member.Profile))
	if err != nil {
		return session
	}
	held, err := kept.Get(ctx, session)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		return ""
	case err != nil:
		return session
	case held.GetProfile() != member.Profile:
		return ""
	case held.GetSource() != room.Source:
		log.Warn().Str("room", found.ID).Str("member", member.ID).Str("session", session).Str("source", held.GetSource()).
			Msg("Stored member session is not a room session, starting a fresh session")
		return ""
	case !r.bound(ctx, found, member, session):
		log.Warn().Str("room", found.ID).Str("member", member.ID).Str("session", session).
			Msg("Stored member session is not bound to this seat, starting a fresh session")
		return ""
	}
	if _, err := sessions.Label(ctx, kept, held, title, room.Source); err != nil {
		log.Warn().Str("room", found.ID).Str("member", member.ID).Str("session", session).Err(err).
			Msg("Failed to update room session title")
	}
	return session
}

// allowed evaluates the room member guard for the member and optional task attempt.
// Returns room.ErrAuthority if another instance hosts the room.
func (r *Runtime) allowed(ctx context.Context, found room.Room, member room.Member, task *room.Identity, generation int64,
	operation string) (room.Guard, bool, error) {
	guard := room.Guard{Room: found.ID, Authority: found.Authority, Epoch: found.Epoch, Member: member.ID, Profile: member.Profile,
		Current: r.current(member.Profile), Task: task, Generation: generation}
	owner, owned, err := r.store.Owner(ctx, found.ID)
	if err != nil || !owned {
		return guard, false, err
	}
	guard.Owner = owner
	ok, err := r.store.Authorized(ctx, guard, found.Epoch, operation)
	if err != nil {
		return guard, false, err
	}
	return guard, ok, nil
}

// hostedRequest builds the canonical deduplication request ID for a task attempt: "hosted:" + compact sorted JSON [task, generation].
func hostedRequest(i room.Identity, generation int64) string {
	task := map[string]any{"room_id": i.Room, "task_id": i.Task, "thread_id": i.Thread, "turn_id": i.Turn}
	// Marshaling strings and integers cannot fail.
	text, _ := jsonx.Dumps([]any{task, generation}, jsonx.Style{Compact: true, Sorted: true})
	return "hosted:" + string(text)
}

// next dequeues the next waiting reply in the room, starts it, and drives it to completion.
// Returns false if no task is queued, backoff/hold delays apply, or an active task blocks execution.
func (w *worker) next(ctx context.Context, found room.Room) bool {
	r := w.runtime
	if r.stopping() {
		return false
	}
	queued, err := r.store.Tasks(ctx, found.ID, room.Queued)
	if err != nil {
		if !w.fenced(err) {
			r.troubled(ctx, err, "Failed to list queued replies for room")
		}
		return false
	}
	if len(queued) == 0 {
		return false
	}
	var chosen *room.Task
	var member room.Member
	var seated bool
	for i := range queued {
		cand := &queued[i]
		m, ok := found.Member(cand.Work.Member)
		if !ok {
			chosen, member, seated = cand, m, false
			break
		}
		if !m.Remote() && r.host != nil && r.host.Held(m.Profile) != "" {
			continue
		}
		if until := r.waits(found.ID, m.Profile); !until.IsZero() {
			w.wait(until)
			continue
		}
		chosen, member, seated = cand, m, true
		break
	}
	if chosen == nil {
		return false
	}
	task := *chosen
	try, err := r.store.Start(ctx, task.Identity, w.lease, task.Cancels)
	switch {
	case w.fenced(err) || moved(err):
		return false
	case err != nil:
		r.troubled(ctx, err, "Failed to start room reply")
		return false
	}
	// Update the in-memory task snapshot with the started status and generation.
	task.Status, task.Generation = room.Running, try.Generation
	a := &attempt{runtime: r, found: found, member: member, settings: r.host.Settings(member.Profile), task: task, try: try,
		origin: room.Origin(task.Identity, try.Generation), changed: make(chan struct{}, 1), over: make(chan struct{}),
		done: make(chan struct{})}
	if !seated {
		w.unstarted(ctx, a, errors.New("Member is no longer in the room."))
		return true
	}
	w.answer(ctx, a)
	return true
}

// sender returns the author for replies to the discussion starting at seq source: the /room chat user, a bot author for a peer
// instance, or zero when posted locally or by icebath itself. Later member replies and job posts inherit the discussion's author.
func (r *Runtime) sender(ctx context.Context, found room.Room, source int64) (tools.Author, error) {
	if source < 1 {
		return tools.Author{}, nil
	}
	page, err := r.store.Events(ctx, found.ID, source-1, 1, false)
	if err != nil {
		return tools.Author{}, err
	}
	if len(page.Events) == 0 || page.Events[0].Seq != source {
		return tools.Author{}, fmt.Errorf("The message that started this discussion in room %s is missing, so the reply did not start.",
			found.ID)
	}
	return senderOf(found.ID, page.Events[0]), nil
}

// senderOf resolves the author for replies to event in room id: the embedded chat sender for a ChatActor, a bot author for a
// PeerActor, or zero otherwise. A ChatActor message without an embedded sender still runs under its actor ID rather than locally.
func senderOf(id string, event room.Event) tools.Author {
	actor := event.Actor
	if strings.HasPrefix(actor.ID, room.ChatActor) {
		if said, ok := event.Payload.(room.Message); ok {
			if by, ok := tools.CleanAuthor(said.By.ID, said.By.Name, said.By.Bot, 0, ""); ok {
				return by
			}
		}
		return tools.Author{ID: actor.ID, Name: actor.Name}
	}
	if peer, ok := strings.CutPrefix(actor.ID, room.PeerActor); ok {
		return tools.Author{ID: tools.BotID(id, peer), Name: actor.Name, Bot: true}
	}
	return tools.Author{}
}

// answer executes a started reply attempt (locally or via remote peer dispatch) and records its final outcome.
func (w *worker) answer(ctx context.Context, a *attempt) {
	r := w.runtime
	if _, _, err := r.store.Append(ctx, policy.Started(a.found, a.task)); err != nil && !w.fenced(err) {
		r.troubled(ctx, err, "Failed to append reply start event")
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
	if r.host != nil && r.host.Held(a.member.Profile) != "" {
		w.unstarted(ctx, a, room.ErrBusy)
		return
	}
	// The member check comes before staging, so no file is written into a profile that is gone, moving, or no longer seated.
	guard, allowed, err := r.allowed(ctx, a.found, a.member, &a.task.Identity, a.try.Generation, room.GuardExecute)
	switch {
	case err != nil:
		w.unstarted(ctx, a, err)
		return
	case !allowed && !guard.Current && r.config.Exists(a.member.Profile):
		// Profile is temporarily held during a directory move, so requeue it to run after the hold expires.
		w.unstarted(ctx, a, room.ErrBusy)
		return
	case !allowed && !guard.Current:
		w.unstarted(ctx, a, fmt.Errorf("Profile %s does not exist, so the reply could not start.", a.member.Profile))
		return
	case !allowed:
		w.unstarted(ctx, a, errors.New(refusedWhy))
		return
	}
	media, lines, err := files.Hand(ctx, r.store, r.shells, a.settings, a.task)
	if err != nil {
		w.unstarted(ctx, a, err)
		return
	}
	title := sessions.FitTitle("Room: " + a.found.Name)
	a.seated = r.sessionOf(ctx, a.found, a.member, title)
	if a.seated != "" {
		err := r.bind(ctx, a.found, a.member, a.seated)
		switch {
		case errors.Is(err, room.ErrOwner):
			log.Warn().Str("room", a.found.ID).Str("member", a.member.ID).Str("session", a.seated).
				Msg("Session is bound to another room seat, starting a fresh session")
			a.unbound, a.seated = a.seated, ""
		case err != nil:
			w.unstarted(ctx, a, err)
			return
		}
	}
	by, err := r.sender(ctx, a.found, a.task.Work.Source)
	if err != nil {
		w.unstarted(ctx, a, err)
		return
	}
	a.observed = r.fire.Has(a.settings, hooks.RoomMemberActivity)
	request := runner.Request{Profile: a.member.Profile, Source: room.Source, Origin: a.origin, Title: title,
		Session: a.seated, Text: a.task.Work.Prompt + lines, Media: media, Instructions: policy.Instructions(a.found, a.member), Hidden: true,
		Settings: policy.Overrides(a.settings), Watch: a.watch, Author: by, Principal: authority.Principal(guard.Owner),
		RequestID: hostedRequest(a.task.Identity, a.try.Generation), Hosted: r.store.Guarded(guard, a.found.Epoch)}
	// Register the attempt before dispatching so profile/shutdown stops catch it immediately.
	r.enter(a)
	// Record this process as a candidate host before admitting the message.
	r.admitting(ctx, a)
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
		Str("run", run.ID).Msg("Room member reply started")
	w.follow(ctx, a)
	if w.lost {
		// Lease lost, so let the next lease holder resolve the running attempt.
		a.abandon()
		return
	}
	w.conclude(ctx, a)
	a.finish()
}

// unstarted cleans up and either requeues transient startup errors with backoff or defers permanent startup errors.
func (w *worker) unstarted(ctx context.Context, a *attempt, cause error) {
	r := w.runtime
	defer a.finish()
	if err := files.Clear(r.config, a.task); err != nil {
		log.Warn().Str("room", a.found.ID).Str("task", a.task.Task).Err(err).Msg("Failed to clean up input files for unstarted reply")
	}
	why := strs.Fit(strs.Full(cause.Error()), maxReason, "...")
	move := func() error {
		_, err := r.store.DeferRunning(ctx, a.try, why)
		return err
	}
	// A start that failed before anything ran (shutdown, a busy writer, or reply files a later try may stage) is queued again.
	if errors.Is(cause, runner.ErrStopping) || errors.Is(cause, runner.ErrBusy) || errors.Is(cause, room.ErrBusy) ||
		errors.Is(cause, files.ErrUnstaged) {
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
			Msg("Failed to start room reply")
	}
}

// land retries a task conclusion store transition with exponential backoff while renewing the lease, returning false if fenced or stopping.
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
			log.Info().Str("room", w.binding.Room).Err(err).Msg("Room reply modified by another process before conclusion was written")
			return false
		case r.stopping() && tries >= appendTries:
			r.troubled(ctx, err, "Failed to write reply outcome during shutdown")
			return false
		}
		r.troubled(ctx, err, "Failed to write reply outcome, retrying")
		if !rest(ctx, wait) {
			return false
		}
		wait = min(wait*2, routeBackoffMost)
		if !w.renew(ctx) {
			return false
		}
	}
}

// follow watches the running attempt until completion, renewing the lease and propagating stops and approvals. It wakes when the
// attempt reports a session or prompt change, on every change to the rooms database (a stop, an approval answer, or another process
// taking the room), when the lease is due for renewal, and after activePoll while a renewal or a prompt update waits to be retried.
func (w *worker) follow(ctx context.Context, a *attempt) {
	for {
		changes := w.runtime.store.Changes()
		wait := time.Until(w.lease.Expires.Add(-room.LeaseTTL / 2))
		a.mu.Lock()
		retry := a.prompted
		a.mu.Unlock()
		switch {
		case wait <= 0:
			// The last renewal failed, so try again after a short wait.
			wait = activePoll
		case retry:
			wait = min(wait, activePoll)
		}
		timer := time.NewTimer(wait)
		select {
		case <-a.over:
			timer.Stop()
			return
		case <-a.changed:
		case <-changes:
		case <-timer.C:
		}
		timer.Stop()
		if w.renew(ctx) {
			w.look(ctx, a)
		}
		if w.lost {
			a.halt(lostWhy)
			return
		}
	}
}

// look syncs session state, detects external task stops or lease loss, and relays approval prompts/answers.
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
		r.troubled(ctx, err, "Failed to read running reply")
	case task.Generation != a.try.Generation || task.Status != room.Running && task.Status != room.Stopping:
		// Another lease holder modified this attempt, so this worker no longer owns the lease.
		w.lost = true
	case task.Status == room.Stopping:
		a.halt(stopWhy)
	default:
		w.asks(ctx, a)
	}
}

// seat binds and records the active session for the room member once per session transition.
func (w *worker) seat(ctx context.Context, a *attempt, session string) {
	if session == "" || session == a.seated || session == a.unbound {
		return
	}
	r := w.runtime
	err := r.bind(ctx, a.found, a.member, session)
	if err == nil {
		err = r.store.Seat(ctx, a.found.ID, a.member.ID, session)
	}
	switch {
	case err == nil:
		a.seated = session
	case errors.Is(err, room.ErrOwner):
		a.unbound = session
		log.Warn().Str("room", a.found.ID).Str("member", a.member.ID).Str("session", session).
			Msg("Session is bound to another room seat, skipping member session update")
	case !w.fenced(err):
		r.troubled(ctx, err, "Failed to record member session")
	}
}

// verdict represents the evaluated task transition for a completed runner attempt.
type verdict struct {
	// Requeue the reply for another attempt.
	again bool
	// Defer the reply with this reason (repeated cutoffs or guard rejection).
	off string
	// Terminal outcome (Settled or Failed) and result payload.
	outcome string
	result  room.Result
}

// failure constructs a Failed verdict with truncated error text and mapped reason.
func failure(why, cause string, timeout time.Duration) verdict {
	why = strs.Filled(why, "The reply failed without an error message.")
	kept := strs.Fit(why, maxError, "...")
	return verdict{outcome: room.Failed, result: room.Result{Error: kept, Reason: policy.Reason(cause, why), Truncated: kept != why,
		Timeout: int64(timeout / time.Second)}}
}

// refusedMember reports whether the reply failure came from a room member guard rejection.
func refusedMember(reply runner.Reply) bool {
	return strings.Contains(reply.Failure, authority.MemberDetail)
}

// judge maps a runner reply into a verdict, pulling shared MEDIA: attachments into the room store.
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
	case refusedMember(reply):
		return verdict{off: refusedWhy}, nil
	case reply.Stopped:
		return failure(strs.Filled(reply.Failure, "The reply was stopped before completion."), "", 0), nil
	case strings.TrimSpace(reply.Failure) != "":
		return failure(reply.Failure, reply.Cause, 0), nil
	}
	text, shared, err := files.Share(ctx, r.store, r.host, r.shells, settings, found.Binding(), policy.ReplyID(task), session, nil,
		reply.Text)
	if err != nil {
		return verdict{}, err
	}
	// Retain text past policy.MaxTextBytes up to 2x so truncation can be flagged accurately.
	truncated := len(text) > policy.MaxTextBytes
	if len(text) > 2*policy.MaxTextBytes {
		text = strings.ToValidUTF8(text[:2*policy.MaxTextBytes], "")
	}
	return verdict{outcome: room.Settled, result: room.Result{Text: text, Files: shared, Truncated: truncated}}, nil
}

// conclude cleans up input files, records the member session, judges the run outcome, and persists the task transition.
func (w *worker) conclude(ctx context.Context, a *attempt) {
	r := w.runtime
	reply := a.run.Reply
	w.seat(ctx, a, cmp.Or(reply.Session, a.run.Current()))
	if w.lost || a.left() {
		a.abandon()
		return
	}
	if err := files.Clear(r.config, a.task); err != nil {
		log.Warn().Str("room", a.found.ID).Str("task", a.task.Task).Err(err).Msg("Failed to clean up input files for finished reply")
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
		// A concurrent stop causes the member guard to reject the task because the task is no longer Running.
		if stopping && (reply.Stopped || refusedMember(reply)) {
			how = room.Cancelled
			_, err = r.store.CompleteStop(ctx, a.task.Identity, task.Cancel, task.Cancels)
			return err
		}
		if !judged {
			if ruled, err = r.judge(ctx, a.found, a.member, a.task, reply, cmp.Or(reply.Session, a.seated)); err != nil {
				return err
			}
			if ruled.outcome == room.Settled {
				ruled.result.Tools, ruled.result.Omitted = a.tally.Uses()
			}
			judged = true
		}
		switch {
		case stopping && (ruled.again || ruled.off != ""):
			// Cut-off runs did not finish before the stop took effect, so complete the stop.
			how = room.Cancelled
			_, err = r.store.CompleteStop(ctx, a.task.Identity, task.Cancel, task.Cancels)
		case stopping:
			how = ruled.outcome
			_, err = r.store.SettleStopping(ctx, a.task.Identity, w.lease, a.try.Generation, task.Cancels, "settle:"+a.run.ID, ruled.outcome,
				ruled.result)
		case ruled.again:
			how = room.Queued
			_, err = r.store.RequeueRunning(ctx, a.try)
		case ruled.off != "":
			how = room.Deferred
			_, err = r.store.DeferRunning(ctx, a.try, ruled.off)
		default:
			how = ruled.outcome
			_, err = r.store.Settle(ctx, a.try, "settle:"+a.run.ID, ruled.outcome, ruled.result)
		}
		// Convert oversized or invalid settled replies into Failed outcomes.
		if errors.Is(err, room.ErrInvalid) && ruled.outcome == room.Settled {
			ruled = failure(strs.Full(err.Error()), "", 0)
			return errors.New("Failed to store reply, recording as failed.")
		}
		// Retry if a stop arrived concurrently between reading the task and writing its conclusion.
		if errors.Is(err, room.ErrStaleTask) && !stopping && task.Status == room.Running {
			if now, read := r.store.Task(ctx, a.task.Identity); read == nil && now.Status == room.Stopping {
				return errors.New("A stop was requested while recording the reply, recording as stopped.")
			}
		}
		return err
	})
	if landed {
		log.Info().Str("room", a.found.ID).Str("member", a.member.ID).Str("task", a.task.Task).Int64("try", a.try.Generation).
			Str("run", a.run.ID).Str("came", how).Msg("Room reply finished")
	}
}
