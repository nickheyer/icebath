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
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Request describes the run that a feature requests.
type Request struct {
	// Profile is the profile the session runs on. An empty Profile means the profile in use
	Profile string
	// Source identifies the feature source that started the run, one of the sources that a registrant registers, and the session records
	// it as its source. Origin identifies the item within that source, for example the job ID
	Source, Origin string
	// Title is the run title that the user sees, for example the job name. A session made for the run gets it as its title
	Title string
	// Session is the profile session to run in. When it is empty, the driver makes a session for the run in Directory, then in the From
	// session's folder, then in the folder where new sessions for the profile start
	Session   string
	Directory string
	// From is the profile session that a session made for the run forks. The new session starts with a copy from its messages. With an
	// empty From, the new session is not a fork
	From string
	// FromLimit caps the characters carried over from those messages and keeps the newest. Zero carries every message
	FromLimit int
	// Parent is the profile session that started the run, for example the session where the user typed /bg. A session made for the run
	// becomes its spawned child and joins the window that shows the parent. With an empty Parent, the new session has no parent session
	Parent string
	// Text is the message sent to the agent. Display, when set, replaces it in the transcript and in the session title
	Text, Display string
	// Media lists the images that the message passes to the model, for example images that a program sent with its request
	Media []*sessionsv1.Media
	// Author is who wrote the run's message, for example a bot whose delivery the run answers. It is zero when icebath or its user wrote it
	Author tools.Author
	// Instructions adds run instructions on top of the instructions every session gets, for example the answer format a program wants. A
	// session made for the run keeps them, and a session that the run picks uses them for the run's turn only
	Instructions string
	// Prefill is a JSON file with a list of role and content messages that every model call in the session sends ahead of the session
	// messages, for example sample answers. A session made for the run keeps it, and a session that the run picks uses it for the run's
	// turn only. An empty Prefill adds nothing
	Prefill string
	// Watch receives each thing the session does while it answers the run's message, in order and right away, for example new reply text.
	// Watch is nil when nobody follows the run. The goroutine that drives the run calls it, so it must return at once
	Watch func(step Step)
	// Model, Provider and Effort pin the session to a model, a provider and a reasoning effort. Empty values keep the session settings. A
	// session made for the run keeps them, and a session that the run picks uses them for the run's turn only
	Model, Provider, Effort string
	// Speed is the answer speed where the provider sells another tier: normal, slow, fast or ultrafast. An empty Speed keeps the session
	// setting. It applies the same way Model does
	Speed string
	// Toolsets lists the toolsets that the run may use when Restricted is set. With an empty list, the run has no toolsets
	Toolsets   []string
	Restricted bool
	// Skills lists the skills that the session prompt loads. A session made for the run keeps them, and a session that the run picks loads
	// them for the run's turn only
	Skills []string
	// Settings overrides the profile settings for the session, by key. A session made for the run keeps them, and a session that the run
	// picks applies them over its own settings for the run's turn only
	Settings map[string]any
	// Steps caps the model calls in the run's reply. Zero uses the session limit. A session made for the run keeps it, and a session that
	// the run picks uses it for the run's turn only
	Steps int
	// Scope wraps the run's reply context, for example to mark the context as a review for the review tools. A nil Scope wraps nothing
	Scope func(ctx context.Context) context.Context
	// Unattended means nobody answers the session prompts. A reply that stops to ask is stopped and fails, and the session made for the run
	// is released once the run ends. Risky commands follow the approval settings for the run's source, for example the settings for
	// scheduled jobs
	Unattended bool
	// Finite means nobody hears about work that the reply leaves running after it ends, for example a background process that reports its
	// end. The reply then waits for that work itself, like a query reply that its client awaits
	Finite bool
	// Hidden keeps a session made for the run out of the session pickers from the moment the session exists, for example a board worker
	// session, which the board opens from its own view. A session that the run picks stays unchanged
	Hidden bool
	// Worker is the kind of execution that runs the run's turn, a workers.Kind value as text: cron for a scheduled job and kanban for a
	// task board worker. An empty Worker is compute, the kind of every other run. A child execution never comes from a run, because its
	// parent reserves it on the parent's own receipt stream
	Worker string
	// Principal is who the run's message is admitted for, for example the scheduler for a scheduled job, or the owner of a room for a
	// reply of one of its members. With an empty Principal the agent admits the message for the run's source
	Principal authority.Principal
	// RequestID is the id the run's message is admitted under, so the same message sent twice is one input. With an empty RequestID the
	// agent makes one
	RequestID string
	// Hosted is the member check of a room for a reply of one of its members. The admission of the run's message runs it inside its
	// write, and a member the check refuses is not admitted. Hosted is nil for a run outside a room
	Hosted authority.MemberGuard
	// WhenIdle runs the request only while the session has no reply running and refuses it with ErrBusy otherwise, for example a heartbeat
	// that returns to an idle session
	WhenIdle bool
	// Deliver is a comma list with the addresses that receive the reply. It is empty when the feature delivers results itself. Failure
	// lists the addresses that receive a failure report
	Deliver, Failure string
	// Promised is a comma list with the addresses where a feature that delivers results itself will send the reply, so the agent does not
	// need to send its answer there itself
	Promised string
	// Limit caps the run's duration over the idle limit. A zero Limit leaves the run without a cap
	Limit time.Duration
	// Idle caps how long the run may go without progress. Zero uses the profile idle limit, and a negative value turns the idle limit off,
	// for example for a board worker because its board judges the worker's progress
	Idle time.Duration
	// Rerun means the feature runs the work again later itself when the provider can't be reached before the model answered once, for
	// example a scheduled job retry. The agent then does not wait for the provider inside the run: the run fails at once, and the feature
	// waits out the outage in one place
	Rerun bool
	// Pinned keeps the run on its requested model and provider. When they fail, the run skips the profile fallback models, for example for
	// a job pinned to its model
	Pinned bool
	// Attempt is the run's attempt number, 1 for the first. A run that an icebath left cut off when it ended, and that another icebath took
	// up again, continues as its next attempt
	Attempt int
	// Occurrence is the schedule occurrence that the run serves, for example the time a job was due. It is zero when no schedule started
	// the run
	Occurrence time.Time
	// Prepare does work in the run's place before the agent gets anything, for example a job script. It returns the text for the agent, or
	// an empty text to keep the request text. It can instead return the reply that ends the run without the agent, for example for a
	// script with output that is the result
	Prepare func(ctx context.Context, run *Run) (text string, done *Reply, err error)
}

// Reply describes how a run's message ended in its session.
type Reply struct {
	// Session is the session where the reply ended. A compression may move the reply on to a continuation session. When the driver leaves
	// it empty, finish fills in the run's current session, so it is empty only when the run never had a session
	Session string `json:"session,omitempty"`
	// Text is the final reply text. It is empty when the reply has no text
	Text string `json:"text,omitempty"`
	// Failure says why the reply failed. It is empty when the reply did not fail
	Failure string `json:"failure,omitempty"`
	// Stopped reports that the reply was stopped before it ended
	Stopped bool `json:"stopped,omitempty"`
	// Waiting reports that the reply waited for an answer that nobody gives, and stopped there
	Waiting bool `json:"waiting,omitempty"`
	// Quiet reports that the run produced nothing worth delivering, for example a script that saw no change. The run is done and delivers
	// nothing
	Quiet bool `json:"quiet,omitempty"`
	// Cause is the provider failure kind that ended the reply, in the provider.ErrorKind words, for example rate_limit or auth. It is empty
	// when the reply did not fail on its provider
	Cause string `json:"cause,omitempty"`
	// Provider identifies the provider that failed, and Resets is when that provider takes requests again. Resets is zero when the provider
	// gave no time
	Provider string    `json:"provider,omitempty"`
	Resets   time.Time `json:"resets,omitzero"`
	// Answered counts the model calls in the reply that the model answered
	Answered int `json:"answered,omitempty"`
	// Exhausted reports that the reply used every model call it may make and the model was asked to sum up its work
	Exhausted bool `json:"exhausted,omitempty"`
	// Halt is the Halt kind for the host's stop. It is empty when nothing stopped the reply or when it stopped inside its session
	Halt string `json:"halt,omitempty"`
	// Turn is the id of the turn that answered the run's message, and Row is the stored row of the user message that started it. Row is
	// zero when the turn stored no user message, so a host that addresses the turn by its row refuses to
	Turn string `json:"turn,omitempty"`
	Row  int64  `json:"row,omitempty"`
	// Reason is why the reply failed or ended short, in the words of the failure reasons or of the turn's own ending, for example
	// rate_limit or truncated. It is empty when the reply ended well
	Reason string `json:"reason,omitempty"`
	// Retryable reports that sending the message again may succeed
	Retryable bool `json:"retryable,omitempty"`
	// Explained reports that the reply text is only the agent's explanation of why the turn ended without an answer, which a feature that
	// delivers results treats as no result
	Explained bool `json:"explained,omitempty"`
	// Budget is the step limit of a reply that used every model call it may make (Exhausted), which is also the count of steps it took. It
	// is zero for any other reply
	Budget int `json:"budget,omitempty"`
}

// Step is one thing that a run's session does while it answers the run's message. Each step sets one group of its fields.
type Step struct {
	// Delta and Reasoning add text and reasoning to the reply, and Restart reports that the reply text so far was dropped first
	Delta, Reasoning string
	Restart          bool
	// Message is a message that the session stored: the agent's reply with its tool calls, or a tool result
	Message *sessionsv1.Message
	// Progress reports a running tool's progress
	Progress *Progress
	// Approvals lists the approval prompts that wait for the user, oldest first. The list is empty once no prompt waits, and Prompted marks
	// the step as an approvals change
	Approvals []Approval
	Prompted  bool
	// Questions lists the questions that wait for the user's answer. It is nil once no questions wait, and Asked marks the step as a
	// questions change
	Questions *Questions
	Asked     bool
	// Continued is the session where the run continues from now on, after a compression moved it there
	Continued string
	// Notice is a message beside the reply, for example why the reply failed
	Notice string
	// DataUse lists the data use limits of the content the run's model read so far, such as zero_retention, which the step's text may carry
	DataUse []string
}

// Progress reports how far a tool got.
type Progress struct {
	// Call identifies the tool call, Tool is the tool name, and Message says what the tool does now
	Call, Tool, Message string
	// Done is how much of the work is done, and Total is the full amount when the tool knows it
	Done  float64
	Total *float64
}

// Approval is a risky command or action that waits for the user's answer.
type Approval struct {
	ID string
	// Command is what would run or change, Reason is why it was flagged, and Title is the heading for a prompt that is not a command
	// approval
	Command, Reason, Title string
	// Choices lists the answers that the prompt takes, each with its label, and deny comes last
	Choices []Choice
	// Deadline is when the prompt stops waiting and counts as denied
	Deadline time.Time
}

// Choice is one answer for an approval prompt.
type Choice struct {
	Value, Label string
}

// Questions lists the questions that the agent asks the user at once.
type Questions struct {
	ID        string
	Questions []Question
	// From says who asks, in words for the user, for example the extension Foo. It is empty when the agent asks
	From string
}

// Question is one question, with its choices when it has choices.
type Question struct {
	ID, Text string
	Choices  []string
	Multi    bool
	Secret   bool
}

// Silent is the answer for a run with nothing new, and the run delivers nothing.
const Silent = "[SILENT]"

// IsSilent reports whether the answer says there is nothing new: the bare word, or the word marked up as bold or code.
func IsSilent(answer string) bool {
	return strings.EqualFold(strings.Trim(strings.TrimSpace(answer), "*`_ "), Silent)
}

// The run states. A Left run was left running by an icebath that ended, and waits for the keeper to take it up again or report it as cut
// off. An Interrupted run was cut off when the icebath running it ended first, and nobody took it up again. Its halt is HaltAsked when a
// stop was asked for it and nobody saw the run end
const (
	Waiting     = "waiting"
	Running     = "running"
	Left        = "left"
	Done        = "done"
	Failed      = "failed"
	Stopped     = "stopped"
	Interrupted = "interrupted"
)

// The Halt kinds say why the host stopped a run.
const (
	// HaltAsked means the user or a feature stopped the run through Cancel or CancelOf, here or from another icebath. On an interrupted
	// run, it means a stop was asked for the run before its icebath ended, and the run had not ended
	HaltAsked = "asked"
	// HaltLimit means the run went past its own limit
	HaltLimit = "limit"
	// HaltIdle means the run made no progress for the idle limit
	HaltIdle = "idle"
	// HaltShutdown means icebath stopped
	HaltShutdown = "shutdown"
	// HaltProfile means the profile folder moved or was deleted
	HaltProfile = "profile"
	// HaltSession means the run's session was deleted
	HaltSession = "session"
	// HaltCut means the icebath running the run ended without a stop, and the next icebath for the folder found the run
	HaltCut = "cut"
)

// Run is one run that the host follows.
type Run struct {
	Request
	ID      string
	Started time.Time
	Ended   time.Time
	State   string
	Reply   Reply
	// Sent lists how the result went to each delivery address, in try order
	Sent []*Sending

	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	touched time.Time
	why     string
	// halt is the Halt kind for the host's stop. It is empty while nothing stopped the run
	halt string
	// current is the run's session after the driver made a session or a compression moved the run
	current string
	// held releases the lock that tells every icebath the run continues in this process, and place releases the run's slot under the
	// profile limit
	held, place func()
	// host is the runner that follows the run and keeps the run's record in the profile folder while the run changes
	host *Runner
	// saving is locked while the run's record is written to the profile folder, so a state read earlier never lands over a state read
	// later. kept reports whether the record was written with the ended runs yet
	saving sync.Mutex
	kept   bool
	// unhook releases the run's stop hook on icebath shutdown once the run ended
	unhook func() bool
	// over is closed once the run was driven to its end and kept with the ended runs
	over chan struct{}
	// asked is the request before the host restricted it. The live record keeps it for an icebath that takes the run up after a stop
	asked Request
	// try is the run's attempt ID in the ledger, and beat is when its heartbeat was last written there
	try  string
	beat time.Time
	// exit is the exit code from the last program that the run ran, and exited reports whether it ran a program
	exit   int
	exited bool
	// used keeps the tokens and cost for each named session from before the run, so the ledger records only what the run took
	used map[string]spent
	// left reports that icebath stopped while the run continued and left the run cut off for the next icebath to take up, so the run did
	// not end here
	left bool
}

// In records that the run is in the session: a session made for the run, or a continuation after a compression. When the run's session
// changes, In saves the live record and writes the session into the run's ledger attempt, so RunOf and Runs find an active run, a run left
// at shutdown and a run cut off when its icebath died.
func (run *Run) In(session string) {
	run.mu.Lock()
	was := cmp.Or(run.current, run.Session)
	run.current = session
	now := cmp.Or(run.current, run.Session)
	run.mu.Unlock()
	if now != was && run.host != nil {
		run.host.save(run)
		run.host.placed(run)
	}
}

// Current returns the run's current session: the requested session until the run moves to another session.
func (run *Run) Current() string {
	run.mu.Lock()
	defer run.mu.Unlock()
	return cmp.Or(run.current, run.Session)
}

// Touch records that the run moved, which resets its idle limit.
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

// stop stops the run with the reason and the Halt kind. The first stop keeps its words and kind.
func (run *Run) stop(halt, why string) {
	run.mu.Lock()
	run.why = cmp.Or(run.why, why)
	run.halt = cmp.Or(run.halt, halt)
	run.mu.Unlock()
	run.cancel()
}

// Why returns why the run was stopped. It is empty when nothing stopped the run.
func (run *Run) Why() string {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.why
}

// halted returns why the run was stopped and the stop kind. Both are empty when nothing stopped the run.
func (run *Run) halted() (why, halt string) {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.why, run.halt
}

var (
	ErrBusy     = errors.New("The session is busy with a reply.")
	ErrUnknown  = connect.NewError(connect.CodeNotFound, "That run is not active. Reopen the run list to refresh it.")
	ErrStopping = errors.New("icebath is stopping, so the run did not start.")
)

// shutdown is the reason that an active run stops when icebath stops.
const shutdown = "icebath stopped, so the run was stopped."

// watchEvery is how often an active run checks whether it went past its limits or another icebath stopped it.
const watchEvery = 5 * time.Second

// placeWait is how often a run that waits for a slot under its profile limit checks again for a slot that another icebath released.
const placeWait = 2 * time.Second

// runKinds are the execution kinds that a run's turn can have. workers.KindChild is not one of them, because a child execution is
// reserved by its parent and never comes from a run.
var runKinds = []workers.Kind{workers.KindCompute, workers.KindCron, workers.KindKanban}

// Run runs the request through to its reply and delivers the reply where the request asks. It waits for a slot under the profile limit,
// makes a session when the request has no session, follows the run while it runs and records it with the ended runs.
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

// ErrLeft reports that Run returned before the run ended: icebath stopped while the run continued and left it for the next icebath to take
// up.
var ErrLeft = errors.New("icebath stopped during the run, so the next icebath on this computer resumes it.")

// Dispatch starts the run and returns at once. The reply goes where the request asks once the run ends, and ended, when given, gets the
// run.
func (r *Runner) Dispatch(ctx context.Context, request Request, ended func(run *Run)) (*Run, error) {
	run, err := r.begin(ctx, request)
	if err != nil {
		return nil, err
	}
	r.background(func() {
		r.drive(run)
		// A run that icebath stopped midway and left for the next start did not end, and the feature that takes the run up reports its end
		if ended != nil && !run.leftCut() {
			ended(run)
		}
	})
	return run, nil
}

// begin checks the request and records the run as waiting for its slot.
func (r *Runner) begin(ctx context.Context, request Request) (*Run, error) {
	return r.open(ctx, request, "", nil)
}

// open checks the request and records the run as waiting for its slot, under the id, or under a new id with a new lock when id is empty.
// held is the lock on a run with that id that another icebath left cut off, which this icebath took to continue the run as its next
// attempt. open writes the attempt into the ledger before any part of the run executes.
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
	if request.Worker != "" && !slices.Contains(runKinds, workers.Kind(request.Worker)) {
		return nil, fmt.Errorf("A run can't be a %s execution, so it did not start. A run is a cron, kanban or compute execution.",
			request.Worker)
	}
	if request.Profile == "" {
		return nil, errors.New("A run needs a profile.")
	}
	if !r.config.Exists(request.Profile) {
		return nil, fmt.Errorf("There is no profile named %s, so the run did not start.", request.Profile)
	}
	// A run can't stop to repair its settings, so one whose config.yaml does not parse does not start. The broken copy is kept
	if err := r.config.In(request.Profile).Parseable(); err != nil {
		return nil, err
	}
	for _, session := range []string{request.Session, request.From} {
		if err := r.owns(ctx, request.Profile, session); err != nil {
			return nil, err
		}
	}
	// A run that drives nothing itself, for example a script with output that is the result, runs whether or not the session replies
	if driven && request.WhenIdle && request.Session != "" && !driver.Idle(request.Session) {
		return nil, ErrBusy
	}
	request.Attempt = max(request.Attempt, 1)
	// The author is an untrusted record, so it is cleaned before the turn reads it, and one with no id and no name is no author
	request.Author, _ = tools.CleanAuthor(request.Author.ID, request.Author.Name, request.Author.Bot, request.Author.Hops, "")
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

// owns refuses a session named for a run on the profile when the session does not exist or belongs to another profile, so a run never
// continues in or starts from another profile's session. It returns nil when the session is empty.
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
		return fmt.Errorf("The session %s belongs to another profile, so the run did not start.", session)
	}
	return nil
}

// restrict returns the run's settings. A run that lists toolsets limits its session to those toolsets instead of the toolsets for its
// place, and the tools host resolves the composites and single tools among them the same way it does for every place.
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

// drive waits for the run's slot, drives the run to its end, records it and delivers its reply.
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
	// When icebath stops a run midway, the run stays for the next start to take up if the feature that started it takes runs up
	if reply.Halt == HaltShutdown && r.leave(run, cfg) {
		return
	}
	r.finish(run, cfg, reply)
}

// work prepares the run, then has the driver send its text and follow the reply.
func (r *Runner) work(run *Run) Reply {
	// Remote settings that can't be read now fail this run alone. The next run asks again
	if err := r.config.In(run.Profile).Available(); err != nil {
		return Reply{Session: run.Session, Failure: err.Error()}
	}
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

// watch stops the run once it goes past its limit or its idle limit, or once another icebath asks it to stop.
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
		// A moved run's heartbeat goes into the ledger at most once per check
		if running {
			r.beatRun(run)
		}
	}
}

// admit takes a slot under the profile limit. Each slot is a lock file in the profile folder, so every icebath counts the same slots.
// admit waits while every slot is taken and while an icebath stop pauses the profile. It returns false when the run was stopped first.
func (r *Runner) admit(run *Run, cfg *config.Config) bool {
	for {
		// An icebath stop keeps the run waiting at its turn until the stop is lifted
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

// free releases the run's slot and wakes the runs in this process that wait for a slot.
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

// finish records how the run ended and delivers its reply where the request asks. Failed deliveries are tried again in the background.
func (r *Runner) finish(run *Run, cfg *config.Config, reply Reply) {
	state := Done
	switch {
	case reply.Stopped:
		state = Stopped
	case reply.Failure != "":
		state = Failed
	}
	// A reply that only explains why the turn ended without an answer is no result, like a silent one
	if state == Done && (IsSilent(reply.Text) || reply.Explained) {
		reply.Quiet = true
	}
	// A reply that was stopped in its session, for example by the user, has no reason, so the run list and a delivered failure use this
	// text
	if state == Stopped && strings.TrimSpace(reply.Failure) == "" {
		reply.Failure = "The run was stopped before it ended."
	}
	// A reply without a session ended in the run's session, so the record, the ledger attempt and the deliveries all show the same session
	reply.Session = cmp.Or(reply.Session, run.Current())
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

// Cancel stops the profile's active run with the id, in this process or another.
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

// CancelOf stops the profile's active runs for the source and origin, for example a job's runs, in this icebath or another, and returns
// how many it stopped.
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

// Promised returns a comma list with the addresses that will receive the reply from the active run in the session once it ends. It returns
// an empty string when no run in this icebath is active there, or when the run delivers its reply nowhere.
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
		if run.Current() == session {
			return strings.Join(append(Split(run.Deliver), Split(run.Promised)...), ",")
		}
	}
	return ""
}

// Live returns the profile's active runs in this process and every other process, oldest first.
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
