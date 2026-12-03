package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	runnerconfig "github.com/nickheyer/icebath/v2/internal/runner/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a feature asks of a run
type Request struct {
	// Profile the session runs on, the one in use when empty
	Profile string
	// What started it, one of the sources a registrant names, recorded as the session's source; and what of that source, such as the job's id
	Source, Origin string
	// What a person calls the run, such as the name of the job, and the title of a session made for it
	Title string
	// Session of the profile to run in, one made for the run when empty, in the folder given, else the folder of the session it starts from,
	// else the folder sessions of its profile start in when nothing names one
	Session   string
	Directory string
	// Session of the profile whose messages a session made for the run starts with, as a fork of it; none when empty
	From string
	// Most characters of those messages carried over, the newest kept; all of it when zero
	FromLimit int
	// Session of the profile that started the run, such as one /bg was typed in: a session made for the run is spawned by it, held by the
	// window that holds it; none when empty
	Parent string
	// What the agent is sent, and what the transcript and the session's title show in its place when not empty
	Text, Display string
	// Images the message hands the model, such as those a program sent with its request
	Media []*sessionsv1.Media
	// What the agent is told for the run on top of what every session is told, such as how a program wants its answers: kept by a
	// session made for the run, for the run's turn alone in one it names
	Instructions string
	// File of messages every model call of the session sends ahead of its own messages, a JSON list of role and content, such as examples
	// of the answers wanted: kept by a session made for the run, for the run's turn alone in one it names; none when empty
	Prefill string
	// Told each thing the session does while the run's message is answered, in order and as it happens, such as the text the reply
	// grows by; nil for a run nobody follows. It is called from what drives the run, so it returns at once
	Watch func(step Step)
	// Model and provider the session is held to, and its reasoning effort; the session's own when empty. A session made for the run keeps
	// them, one it names has the run's turn alone take them
	Model, Provider, Effort string
	// How fast the model answers where its provider sells another tier: normal, slow, fast or ultrafast; the session's own when empty.
	// Kept and taken as the model is
	Speed string
	// Toolsets the run may use when Restricted: an empty list gives it none
	Toolsets   []string
	Restricted bool
	// Skills the session's prompt loads: a session made for the run keeps them, one it names loads them for the run's turn alone
	Skills []string
	// Settings the session runs with over its profile's, by key: a session made for the run keeps them, one it names has the run's turn
	// alone take them over its own
	Settings map[string]any
	// Most model calls of the reply of the run, the session's own limit when zero: kept by a session made for the run, for the run's turn
	// alone in one it names
	Steps int
	// Wraps the context the run's reply runs in, such as one that tells the tools of a review it is one; nil for none
	Scope func(ctx context.Context) context.Context
	// Nobody answers the session's prompts: a reply that stops to ask is stopped and fails, and the session made for it is let go once it
	// ended. Risky commands go as the approval settings of its source say, such as those of scheduled jobs
	Unattended bool
	// Nothing hears of work the reply leaves going after it ends, such as a background process that tells of its end: the reply waits for
	// such work itself, as the reply of a query its client waits for alone does
	Finite bool
	// The session made for the run is kept out of the lists a person picks a session from, from the moment it is made, such as a board
	// worker's, which is opened from where its work is shown; a session the run names is left as it is
	Hidden bool
	// The run goes only while the session has no reply running, refused with ErrBusy otherwise, such as a heartbeat that comes back to an
	// idle session
	WhenIdle bool
	// Addresses the reply is delivered to, a comma list, none for a feature that delivers on its own; and those a failure is told to
	Deliver, Failure string
	// Addresses a feature that delivers on its own will deliver the reply to, a comma list, so what the agent does in the run need not
	// send its answer to one of them itself
	Promised string
	// Longest the run may take, the run's own limit over the idle limit; none when zero
	Limit time.Duration
	// Longest the run may go without progress: the idle limit of its profile when zero, none when below zero, such as a board worker,
	// whose board judges its progress itself
	Idle time.Duration
	// The feature runs the work again later itself when the provider can't be reached before the model answered once, such as a scheduled
	// job's retry, so the agent does not wait inside the run for the provider to come back: the run fails at once, and the outage is
	// waited out in one place
	Rerun bool
	// The run is held to the model and provider it names: when they fail, the profile's fallback models are not tried, as a job pinned to
	// its model asks
	Pinned bool
	// Its number among the attempts of the run, 1 for the first: a run an icebath that ended left cut off and another took up again is its
	// next attempt
	Attempt int
	// Occurrence of a schedule the run is of, such as the time a job was due at; zero for a run of none
	Occurrence time.Time
	// Work done inside the run's place before the agent is sent anything, such as a job's script: the text the agent is sent then, the
	// request's own when empty; or the reply the run ends with, the agent sent nothing, such as a script whose output is the result
	Prepare func(ctx context.Context, run *Run) (text string, done *Reply, err error)
}

// What came of a run's message in its session
type Reply struct {
	// Session the reply ended in, which compression may have moved on from the one it started in
	Session string `json:"session,omitempty"`
	// Final text of the reply, empty when there was none
	Text string `json:"text,omitempty"`
	// Why the reply failed, empty when it did not
	Failure string `json:"failure,omitempty"`
	// The reply was stopped before it ended
	Stopped bool `json:"stopped,omitempty"`
	// It waited for an answer nobody gives, and was left there
	Waiting bool `json:"waiting,omitempty"`
	// Nothing came of the run worth delivering, such as a script that saw no change: the run is done and delivers nothing
	Quiet bool `json:"quiet,omitempty"`
	// Kind of the provider's failure that ended the reply, as provider.ErrorKind names it, such as rate_limit or auth; empty for a reply
	// that did not fail on its provider
	Cause string `json:"cause,omitempty"`
	// Provider whose failure that was, and when it said it takes requests again, zero when it named no time
	Provider string    `json:"provider,omitempty"`
	Resets   time.Time `json:"resets,omitzero"`
	// Model calls of the reply that the model answered
	Answered int `json:"answered,omitempty"`
	// The reply used every model call it may make and was asked to sum up its work
	Exhausted bool `json:"exhausted,omitempty"`
	// Why the host stopped the run, one of the Halt kinds; empty for a reply nothing stopped, or one stopped in its session
	Halt string `json:"halt,omitempty"`
}

// One thing the session of a run does while the run's message is answered. Each step holds one of these
type Step struct {
	// Text and reasoning the reply being written grew by, and whether what was written of it so far was dropped first
	Delta, Reasoning string
	Restart          bool
	// A message the session stored: what the agent wrote, with the tools it calls, or what a tool gave back
	Message *sessionsv1.Message
	// How far a tool the agent runs got
	Progress *Progress
	// Approval prompts waiting for a person, oldest first, when they changed: none once nothing waits
	Approvals []Approval
	Prompted  bool
	// Questions the agent waits on a person for, nil once none wait, when they changed
	Questions *Questions
	Asked     bool
	// Session the run goes on in from now on, a compression having continued it there
	Continued string
	// Something told beside the reply, such as why it failed
	Notice string
}

// How far a tool got
type Progress struct {
	// Call of the tool, the tool by its name, and what it does now
	Call, Tool, Message string
	// How much of its work is done, and of how much when the tool knows
	Done  float64
	Total *float64
}

// A risky command or action waiting for a person's answer
type Approval struct {
	ID string
	// What would run or change, what it was flagged as, and the heading of a prompt that is no approval of a command
	Command, Reason, Title string
	// Answers it takes, each with the words shown for it, deny last
	Choices []Choice
	// When it stops waiting and counts as denied
	Deadline time.Time
}

// One answer of an approval prompt
type Choice struct {
	Value, Label string
}

// Questions the agent asks a person at once
type Questions struct {
	ID        string
	Questions []Question
	// Who asks, as a person reads it, such as the extension Foo; empty for the agent
	From string
}

// One question, with the choices to pick from when it has any
type Question struct {
	ID, Text string
	Choices  []string
	Multi    bool
	Secret   bool
}

// Answer of a run with nothing new, which delivers nothing
const Silent = "[SILENT]"

// Whether the answer says there is nothing new, the word alone or marked up as bold or code
func IsSilent(answer string) bool {
	return strings.EqualFold(strings.Trim(strings.TrimSpace(answer), "*`_ "), Silent)
}

// States of a run: a left one was left going by an icebath that ended, and waits for the keeper to take it up again or tell it as cut
// off; an interrupted one was cut off as the icebath running it ended before it did, and was not taken up again, its halt HaltAsked when a
// stop was asked of it that nobody saw it end on
const (
	Waiting     = "waiting"
	Running     = "running"
	Left        = "left"
	Done        = "done"
	Failed      = "failed"
	Stopped     = "stopped"
	Interrupted = "interrupted"
)

// Why the host stopped a run
const (
	// A person or a feature stopped it, through Cancel or CancelOf, here or from another icebath; on an interrupted run, asked it to stop
	// before its icebath ended with it not ended
	HaltAsked = "asked"
	// It went past its own limit
	HaltLimit = "limit"
	// It made no progress for the idle limit
	HaltIdle = "idle"
	// icebath stopped
	HaltShutdown = "shutdown"
	// The profile's folder moved or went
	HaltProfile = "profile"
	// Its session was deleted
	HaltSession = "session"
	// The icebath running it ended without a stop, which the next icebath of the folder found
	HaltCut = "cut"
)

// One run, as the host follows it
type Run struct {
	Request
	ID      string
	Started time.Time
	Ended   time.Time
	State   string
	Reply   Reply
	// How the result went to each place it was delivered to, in the order they were tried
	Sent []*Sending

	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	touched time.Time
	why     string
	// Kind of the host's stop of the run, one of the Halt kinds, empty while nothing stopped it
	halt string
	// Session the run is in now, once one is made for it
	current string
	// Lock that tells every icebath the run goes on in this process, and the place of the profile's limit it holds
	held, place func()
	// Host that follows it, which keeps it in the profile's folder as it changes
	host *Runner
	// Held while the run is kept in the profile's folder, so a state read earlier never lands over one read later, and whether it was kept
	// with the runs that ended yet
	saving sync.Mutex
	kept   bool
	// Lets go of the stop of the run as icebath stops, once it ended
	unhook func() bool
	// Closed once the run was driven to its end and kept with the runs that ended
	over chan struct{}
	// What was asked of it before the host restricted it, which its live record keeps for an icebath that takes it up after a stop
	asked Request
	// Its attempt in the ledger, and when its heartbeat was last written there
	try  string
	beat time.Time
	// Code the last program it ran exited with, and whether it ran one
	exit   int
	exited bool
	// Tokens and cost of the session it names as they stood before it, so the ledger keeps what it took alone
	used map[string]spent
	// icebath stopped while it went on and left it cut off for the next icebath to take up, so it did not end here
	left bool
}

// Says the run is in the session, one made for it or one a compression moved it on to
func (run *Run) In(session string) {
	run.mu.Lock()
	changed := run.current != session
	run.current = session
	run.mu.Unlock()
	if changed && run.host != nil {
		run.host.save(run)
	}
}

// Session the run is in now, the one it asked for until another is named
func (run *Run) Current() string {
	run.mu.Lock()
	defer run.mu.Unlock()
	return cmp.Or(run.current, run.Session)
}

// Says the run moved, which holds its idle limit off
func (run *Run) Touch() {
	run.mu.Lock()
	run.touched = time.Now()
	run.mu.Unlock()
}

func (run *Run) idle() time.Duration {
	run.mu.Lock()
	defer run.mu.Unlock()
	return time.Since(run.touched)
}

// Stops the run, saying why and of which of the Halt kinds the stop is; the first stop's words and kind are kept
func (run *Run) stop(halt, why string) {
	run.mu.Lock()
	run.why = cmp.Or(run.why, why)
	run.halt = cmp.Or(run.halt, halt)
	run.mu.Unlock()
	run.cancel()
}

// Why the run was stopped, empty when nothing stopped it
func (run *Run) Why() string {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.why
}

// Why the run was stopped and the kind of the stop, both empty when nothing stopped it
func (run *Run) halted() (why, halt string) {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.why, run.halt
}

var (
	ErrBusy     = errors.New("The session is busy with a reply.")
	ErrUnknown  = connect.NewError(connect.CodeNotFound, "That run is not going on. Open the list of runs again to see what runs now.")
	ErrStopping = errors.New("icebath is stopping, so the run did not start.")
)

// Why a run going on as icebath stops was stopped
const shutdown = "icebath stopped, so the run was stopped."

// How often a run going on looks at whether it went past its limits or was stopped from another icebath
const watchEvery = 5 * time.Second

// How often a run waiting for a place of its profile's limit looks again, for a place another icebath let go of
const placeWait = 2 * time.Second

// Runs the request through to its reply and delivers the reply where it asks: waits for a place under the profile's limit, makes its
// session when it names none, follows it while it runs and records it with the runs that ended
func (r *Runner) Run(ctx context.Context, request Request) (*Run, error) {
	run, err := r.begin(ctx, request)
	if err != nil {
		return nil, err
	}
	r.drive(run)
	if run.leftCut() {
		return run, ErrLeft
	}
	return run, nil
}

// Why a run waited for did not end: icebath stopped while it went on and left it for the next icebath to take up
var ErrLeft = errors.New("icebath stopped while the run went on, so the next icebath of this computer takes it up.")

// Starts the run and returns at once, the reply delivered where the request asks once it ends; ended is told the run when given
func (r *Runner) Dispatch(ctx context.Context, request Request, ended func(run *Run)) (*Run, error) {
	run, err := r.begin(ctx, request)
	if err != nil {
		return nil, err
	}
	r.background(func() {
		r.drive(run)
		// A run icebath stopped in the middle of and left for the next start to take up did not end: the feature that takes it up hears of
		// its end there
		if ended != nil && !run.leftCut() {
			ended(run)
		}
	})
	return run, nil
}

// Checks the request and records the run as waiting for its place
func (r *Runner) begin(ctx context.Context, request Request) (*Run, error) {
	return r.open(ctx, request, "", nil)
}

// Checks the request and records the run of the id as waiting for its place, a new id and its lock taken for none; held is the lock of a
// run of that id another icebath left cut off, which this one took to take the run up as its next attempt. Its attempt is written into
// the ledger before anything of it runs
func (r *Runner) open(ctx context.Context, request Request, id string, held func()) (*Run, error) {
	if r.ctx.Err() != nil {
		return nil, ErrStopping
	}
	driver, driven := r.Driver()
	if !driven && request.Prepare == nil {
		return nil, ErrNoDriver
	}
	if strings.TrimSpace(request.Text) == "" && request.Prepare == nil {
		return nil, errors.New("The run has nothing to send to the agent.")
	}
	if request.Source == "" {
		return nil, errors.New("A run must say what started it.")
	}
	if request.Profile == "" {
		return nil, errors.New("A run must name the profile it runs on.")
	}
	if !r.config.Exists(request.Profile) {
		return nil, fmt.Errorf("There is no profile named %s, so the run did not start.", request.Profile)
	}
	for _, session := range []string{request.Session, request.From} {
		if err := r.owns(ctx, request.Profile, session); err != nil {
			return nil, err
		}
	}
	// A run that drives nothing itself, such as a script whose output is the result, goes whether the session replies or not
	if driven && request.WhenIdle && request.Session != "" && !driver.Idle(request.Session) {
		return nil, ErrBusy
	}
	request.Attempt = max(request.Attempt, 1)
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	run := &Run{Request: request, ID: cmp.Or(id, strs.Random(12)), Started: time.Now(), State: Waiting, cancel: cancel, touched: time.Now(),
		host: r, over: make(chan struct{}), asked: request}
	run.ctx = context.WithValue(runCtx, runKey{}, run)
	run.unhook = context.AfterFunc(r.ctx, func() { run.stop(HaltShutdown, shutdown) })
	run.Settings = r.restrict(run)
	if held == nil {
		taken, ok, err := fsx.TryLock(r.livePath(run.Profile, run.ID, lockExt))
		if err == nil && !ok {
			err = errors.New("another icebath holds its lock")
		}
		if err != nil {
			run.unhook()
			cancel()
			return nil, fmt.Errorf("The run could not be recorded in the profile's folder: %v.", err)
		}
		held = taken
	}
	run.held = held
	r.mu.Lock()
	r.live[run.ID] = run
	r.mu.Unlock()
	r.save(run)
	r.claimedRun(run)
	return run, nil
}

// Refusal of a session a run of the profile names that is not there or is of another profile, so no run ever goes on in, or starts from,
// a session of another profile; nil for none named
func (r *Runner) owns(ctx context.Context, profile, session string) error {
	if session == "" {
		return nil
	}
	store, err := r.Store(r.Settings(profile))
	if err != nil {
		return err
	}
	found, err := store.Get(ctx, session)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		return fmt.Errorf("There is no session %s, so the run did not start.", session)
	case err != nil:
		return err
	case found.GetProfile() != profile:
		return fmt.Errorf("The session %s is of another profile, so the run did not start.", session)
	}
	return nil
}

// Settings of the run, a run that names toolsets holding its session to them in place of those of its place: the tools host resolves them,
// composites and single tools among them, as it does every place's
func (r *Runner) restrict(run *Run) map[string]any {
	values := map[string]any{}
	for key, value := range run.Settings {
		values[key] = value
	}
	if !run.Restricted {
		return values
	}
	held := make([]any, len(run.Toolsets))
	for i, name := range run.Toolsets {
		held[i] = name
	}
	values[toolsconfig.Held], values[toolsconfig.Only] = true, held
	return values
}

// Waits for the run's place, drives it to its end, records it and delivers its reply
func (r *Runner) drive(run *Run) {
	defer close(run.over)
	defer run.unhook()
	defer run.cancel()
	cfg := r.Settings(run.Profile)
	go r.watch(run, cfg)
	r.before(run)
	if !r.admit(run, cfg) {
		why, halt := run.halted()
		if why == "" || why == shutdown {
			why, halt = "icebath stopped before the run had its turn.", HaltShutdown
		}
		if halt != HaltShutdown || !r.leave(run, cfg) {
			r.finish(run, cfg, Reply{Stopped: true, Failure: why, Halt: halt})
		}
		return
	}
	defer r.free(run)
	r.mu.Lock()
	run.State, run.Started = Running, time.Now()
	r.mu.Unlock()
	run.Touch()
	r.save(run)
	r.startedRun(run)
	reply := r.work(run)
	if why, halt := run.halted(); why != "" {
		reply.Stopped, reply.Failure, reply.Halt = true, why, halt
	}
	// A run icebath stops in the middle of is left for the next start to take up where the feature that started it would
	if reply.Halt == HaltShutdown && r.leave(run, cfg) {
		return
	}
	r.finish(run, cfg, reply)
}

// Prepares the run, then has the driver send its text and follow the reply
func (r *Runner) work(run *Run) Reply {
	if run.Prepare != nil {
		text, done, err := run.Prepare(run.ctx, run)
		run.Touch()
		switch {
		case err != nil:
			return Reply{Session: run.Session, Failure: err.Error()}
		case done != nil:
			return *done
		case text != "":
			run.Text = text
		}
		if strings.TrimSpace(run.Text) == "" {
			return Reply{Failure: "The run has nothing to send to the agent."}
		}
	}
	driver, ok := r.Driver()
	if !ok {
		return Reply{Failure: ErrNoDriver.Error()}
	}
	reply, err := driver.Drive(run.ctx, run)
	if err != nil {
		reply.Failure = cmp.Or(reply.Failure, err.Error())
	}
	return reply
}

// Stops the run once it goes past its limit or its idle limit, or another icebath asked it to stop
func (r *Runner) watch(run *Run, cfg *config.Config) {
	idle := cfg.GetDuration(runnerconfig.Idle)
	if run.Idle != 0 {
		idle = run.Idle
	}
	tick := time.NewTicker(watchEvery)
	defer tick.Stop()
	for {
		select {
		case <-run.ctx.Done():
			return
		case <-tick.C:
		}
		if why, asked := r.asked(run.Profile, run.ID); asked {
			run.stop(HaltAsked, why)
			return
		}
		r.mu.Lock()
		running := run.State == Running
		r.mu.Unlock()
		switch {
		case !running:
		case run.Limit > 0 && time.Since(run.Started) > run.Limit:
			run.stop(HaltLimit, fmt.Sprintf("The run went past its limit of %s and was stopped.", strs.Span(run.Limit)))
		case idle > 0 && run.idle() > idle:
			run.stop(HaltIdle, fmt.Sprintf("The run made no progress for %s and was stopped.", strs.Span(idle)))
		}
		// The heartbeat of a run that moved goes into the ledger, at most once a look
		if running {
			r.beatRun(run)
		}
	}
}

// Takes a place of the profile's limit, kept as a lock in the profile's folder so every icebath counts the same places, waiting while each
// is taken and while a stop of icebath holds the profile; false when the run was stopped first
func (r *Runner) admit(run *Run, cfg *config.Config) bool {
	for {
		// A stop of icebath holds the run at its turn until it is lifted
		if !r.unheld(run.ctx, run.Profile) {
			return false
		}
		limit := cfg.GetInt(runnerconfig.MaxParallel)
		if limit <= 0 {
			return true
		}
		for n := range limit {
			release, ok, err := fsx.TryLock(filepath.Join(r.folder(run.Profile), "places", strconv.Itoa(n)+lockExt))
			if err != nil {
				log.Warn().Str("profile", run.Profile).Err(err).
					Msg("A run's place under its profile's limit could not be taken, so it runs without one")
				return true
			}
			if ok {
				run.place = release
				return true
			}
		}
		r.mu.Lock()
		freed := r.freed
		r.mu.Unlock()
		select {
		case <-freed:
		case <-run.ctx.Done():
			return false
		case <-time.After(placeWait):
		}
	}
}

// Lets go of the run's place, waking the runs of this process that wait for one
func (r *Runner) free(run *Run) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if run.place != nil {
		run.place()
		run.place = nil
	}
	close(r.freed)
	r.freed = make(chan struct{})
}

// Records how the run ended and delivers its reply where it asks, failed deliveries tried again in the background
func (r *Runner) finish(run *Run, cfg *config.Config, reply Reply) {
	state := Done
	switch {
	case reply.Stopped:
		state = Stopped
	case reply.Failure != "":
		state = Failed
	}
	if state == Done && IsSilent(reply.Text) {
		reply.Quiet = true
	}
	// A reply stopped in its session, such as by the person, says nothing of why, so the list of runs and a failure delivered say this
	if state == Stopped && strings.TrimSpace(reply.Failure) == "" {
		reply.Failure = "The run was stopped before it ended."
	}
	r.mu.Lock()
	run.Reply, run.State, run.Ended = reply, state, time.Now()
	delete(r.live, run.ID)
	r.mu.Unlock()
	r.save(run)
	r.endedRun(run)
	r.trim(cfg)
	r.ended(run)
	record := r.Record(run)
	r.followed(func(follower Follower) { follower.Ended(record) })
	if run.Deliver != "" && state == Done && !reply.Quiet && strings.TrimSpace(reply.Text) != "" {
		r.Deliver(run, cfg, run.Deliver, Delivery{Title: run.Title, Text: reply.Text, Source: run.Source, Origin: run.Origin,
			Session: reply.Session}, nil)
	}
	if failure := cmp.Or(run.Failure, run.Deliver); state != Done && failure != "" {
		r.Deliver(run, cfg, failure, Delivery{Title: run.Title, Text: strs.Full(reply.Failure), Source: run.Source, Origin: run.Origin,
			Session: reply.Session, Failure: true}, nil)
	}
}

// Stops a run of the profile going on in this process or another
func (r *Runner) Cancel(profile, id string) error {
	if profile == "" {
		return ErrUnknown
	}
	r.mu.Lock()
	run, ok := r.live[id]
	r.mu.Unlock()
	if ok && run.Profile == profile {
		run.stop(HaltAsked, "You stopped the run.")
		return nil
	}
	for _, record := range r.elsewhere(profile) {
		if record.ID == id {
			return r.ask(profile, id, "You stopped the run.")
		}
	}
	return ErrUnknown
}

// Stops the runs of the profile of the source and origin going on in this icebath or another, such as a job's, how many there were
func (r *Runner) CancelOf(profile, source, origin, why string) int {
	if profile == "" {
		return 0
	}
	r.mu.Lock()
	var runs []*Run
	for _, run := range r.live {
		if run.Profile == profile && run.Source == source && run.Origin == origin {
			runs = append(runs, run)
		}
	}
	r.mu.Unlock()
	for _, run := range runs {
		run.stop(HaltAsked, why)
	}
	stopped := len(runs)
	for _, record := range r.elsewhere(profile) {
		if record.Source == source && record.Origin == origin && r.ask(profile, record.ID, why) == nil {
			stopped++
		}
	}
	return stopped
}

// Addresses the reply of the run going on in the session will be delivered to once it ends, a comma list: empty when no run of this
// icebath goes on there, or its reply is delivered nowhere
func (r *Runner) Promised(session string) string {
	if session == "" {
		return ""
	}
	r.mu.Lock()
	runs := make([]*Run, 0, len(r.live))
	for _, run := range r.live {
		runs = append(runs, run)
	}
	r.mu.Unlock()
	for _, run := range runs {
		run.mu.Lock()
		in := cmp.Or(run.current, run.Session)
		run.mu.Unlock()
		if in == session {
			return strings.Join(append(Split(run.Deliver), Split(run.Promised)...), ",")
		}
	}
	return ""
}

// Runs of the profile going on now in this process and every other, oldest first
func (r *Runner) Live(profile string) []Record {
	if profile == "" {
		return nil
	}
	r.mu.Lock()
	var own []*Run
	for _, run := range r.live {
		if run.Profile == profile {
			own = append(own, run)
		}
	}
	r.mu.Unlock()
	out := make([]Record, 0, len(own))
	for _, run := range own {
		out = append(out, r.Record(run))
	}
	others := r.elsewhere(profile)
	r.overlay(profile, others)
	out = append(out, others...)
	slices.SortFunc(out, func(a, b Record) int { return a.Started.Compare(b.Started) })
	return out
}
