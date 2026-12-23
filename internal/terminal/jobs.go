package terminal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fence"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// maxOutput is the per-job retained character budget; older output is dropped past this limit.
	maxOutput = 200_000
	// Default trailing character count included in completion notices.
	completionChars = 2000
	// Retention period for finished jobs.
	finishedTTL = 30 * time.Minute
	// Maximum tracked jobs before pruning the oldest finished entry.
	maxJobs = 64
	// Maximum post-exit output bytes drained if a descendant leaves stdout open.
	finalDrainMax = 1 << 20
	// Timeout waiting for final drain after the direct child exits.
	finalDrainWait = time.Second
)

// Prefix of the startup marker line emitted immediately before a background command.
const startPrefix = "__icebath_start_"

// Ledger purpose tag recorded for background job processes.
const backgroundPurpose = "terminal-background"

// Maximum startup output buffered while waiting for the startup marker.
const startupHeadMax = 256 * 1024

// Deliver sends a job notice to its target session.
type Deliver func(notice tools.Notice) error

// Job tracks a background command managed by process_manage.
type Job struct {
	ID      string
	Command string
	// Owning session ID and profile configuration.
	Session string
	Config  *config.Config
	Cwd     string
	Pid     int
	// Saved shell state text from earlier session commands (see Shell.Carried) used when checking stdin writes, or "" for a fresh shell
	Carried string
	// Conversation the owning session belonged to when the job started (the parent session of a subagent), whose sessions may act on
	// the job too.
	root string
	// Session that originally started the job, preserved when a subagent transfers the job to its parent.
	origin string
	// Hosted sandbox the job runs in, or "" for a profile that runs on this computer; only that sandbox's profile sees the job.
	sandbox string
	// File the job writes its output to, so it survives icebath exiting and a later process can adopt it, or "" for a pipe or PTY.
	outputLog string
	// Where the job started instead of its requested working folder, which was gone, or nil.
	fallback *Fallback
	// Execution handle: host process, PTY, or sandbox environment.
	proc *HostProc
	pty  *ptyProc
	env  Environment
	// Process start timestamp to detect PID reuse.
	start     int64
	StartedAt time.Time
	// Process recovered after an icebath restart without live handles.
	Detached bool
	// True if Pid is a host PID rather than a sandbox PID.
	hostPid bool
	// Survives session release.
	Persist bool
	// Originating agent task and tool call ID; empty for recovered jobs.
	Task string
	Call string
	// Data-use restrictions active when the command was issued.
	DataUse []string
	// Subagent attribution line for notices forwarded to a delegating agent; empty for session-owned jobs.
	Attribution string
	// Reason a pty=true request used pipe fallback.
	ptyFallback string
	// True when launched via wsl/wsl.exe.
	wsl bool
	// Transient systemd scope unit and whether stopping it failed and needs a retry.
	unit         string
	scopePending bool
	// bus is the XDG_RUNTIME_DIR the environment of a scoped spawn named before the user bus was derived, to tell a lost bus later
	bus string
	// Serializes stdin validation and writes; typed tracks recent stdin history.
	typing sync.Mutex
	typed  string

	mu       sync.Mutex
	exited   bool
	exitedAt time.Time
	code     *int
	// Exit reason (exited, killed, lost, or failed_start) and termination source.
	reason string
	source string
	// Retained output, masked incrementally by the profile scrubber.
	output string
	total  int
	scrub  *scrubber
	// Handoff note provided by a transferring subagent.
	handoff string
	// Timestamp when final drain was first requested after child exit.
	drainAsked time.Time
	// Cached ANSI-stripped output for job snapshots (View.Tail), invalidated on change.
	shown      string
	shownTotal int
	shownLen   int
	// Closed at the job's next change (output, exit, hide request) so Follow streams wait on a channel; nil until a stream waits.
	wake chan struct{}
	// Follow streams showing the job, and the count of requests to stop showing it.
	viewers int
	hidden  int

	notify          bool
	completionChars int
	patterns        []string
	heartbeat       int
	beatLast        time.Time
	beatTotal       int
	beatSeq         int
	watchHits       int
	watchSuppressed int
	watchOff        bool
	watchCooldown   time.Time
	watchStrike     bool
	watchStrikes    int
	deliver         Deliver

	completed       *event
	finishClaimed   bool
	readerDone      chan struct{}
	finishRequested *event
	selectable      bool
	marker          string
	runSeq, finSeq  int64
}

// event is a one-shot latch that blocks waiters until set.
type event struct {
	once sync.Once
	ch   chan struct{}
}

func newEvent() *event { return &event{ch: make(chan struct{})} }

func (s *event) set() { s.once.Do(func() { close(s.ch) }) }

func (s *event) isSet() bool {
	select {
	case <-s.ch:
		return true
	default:
		return false
	}
}

func (s *event) wait(d time.Duration) bool {
	if d <= 0 {
		return s.isSet()
	}
	select {
	case <-s.ch:
		return true
	case <-time.After(d):
		return false
	}
}

// newJob creates a Job configured with a secret scrubber for profile.
func newJob(id, command, profile string) *Job {
	return &Job{ID: id, Command: command, reason: "exited", completed: newEvent(), finishRequested: newEvent(), scrub: newScrubber(profile)}
}

// appendLocked feeds text through the scrubber (flushing if final) and appends to output within maxOutput.
func (j *Job) appendLocked(text string, final bool) {
	text = j.scrub.feed(text)
	if final {
		text += j.scrub.flush()
	}
	if text == "" {
		return
	}
	j.output += text
	j.total += utf8.RuneCountInString(text)
	if utf8.RuneCountInString(j.output) > maxOutput {
		j.output = strs.Tail(j.output, maxOutput)
	}
	j.stirLocked()
}

// stirLocked wakes every Follow stream waiting on j. Called under j.mu; it allocates nothing while no stream waits.
func (j *Job) stirLocked() {
	if j.wake != nil {
		close(j.wake)
		j.wake = nil
	}
}

// wokenLocked returns a channel closed at j's next change. Called under j.mu.
func (j *Job) wokenLocked() <-chan struct{} {
	if j.wake == nil {
		j.wake = make(chan struct{})
	}
	return j.wake
}

func (j *Job) add(text string) {
	j.mu.Lock()
	j.appendLocked(text, false)
	j.mu.Unlock()
}

// addIfRunning appends text unless the job has already exited.
func (j *Job) addIfRunning(text string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.exited {
		return false
	}
	j.appendLocked(text, false)
	return true
}

// markExited flushes the scrubber and records an exit unless one is already recorded, so the first observer's result (a raced kill,
// an environment-close settlement, a reconcile) stands. It reports whether it recorded. Called under j.mu.
func (j *Job) markExited(code *int, reason, source string) bool {
	if j.exited {
		return false
	}
	j.appendLocked("", true)
	j.exited, j.code, j.reason = true, code, reason
	if source != "" {
		j.source = source
	}
	j.stirLocked()
	return true
}

func (j *Job) Exited() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.exited
}

func (j *Job) readerAlive() bool {
	if j.readerDone == nil {
		return false
	}
	select {
	case <-j.readerDone:
		return false
	default:
		return true
	}
}

// finalizing reports whether exit was reconciled while the output reader is still draining.
func (j *Job) finalizing() bool {
	return j.finishRequested.isSet() && !j.completed.isSet() && j.readerAlive()
}

// tailLocked returns the last n ANSI-stripped characters under j.mu.
func (j *Job) tailLocked(n int) string {
	return safetext.StripANSI(strs.Tail(j.output, n))
}

// tailNoted returns the last n ANSI-stripped characters under j.mu, prepending an omission count when truncated.
func (j *Job) tailNoted(n int) string {
	tail := j.tailLocked(n)
	if omitted := utf8.RuneCountInString(j.output) - n; omitted > 0 {
		return fmt.Sprintf("...(%d earlier characters omitted)\n%s", omitted, tail)
	}
	return tail
}

// shownLocked returns the cached ANSI-stripped retained output under j.mu.
func (j *Job) shownLocked() string {
	if j.total != j.shownTotal || len(j.output) != j.shownLen {
		j.shown, j.shownTotal, j.shownLen = strings.Clone(safetext.StripANSI(j.output)), j.total, len(j.output)
	}
	return j.shown
}

// completionLocked returns the completion output tail and omitted character count under j.mu.
func (j *Job) completionLocked() (string, int) {
	limit := j.completionChars
	if limit == 0 {
		limit = completionChars
	}
	return j.tailLocked(limit), max(utf8.RuneCountInString(j.output)-limit, 0)
}

// Jobs manages active and recently finished background processes and delivers their notices.
type Jobs struct {
	t        *Terminal
	mu       sync.Mutex
	running  map[string]*Job
	finished map[string]*Job
	seq      int64
	// Job IDs whose completion output was already read (wait, log, kill, acknowledged poll), and job IDs a poll saw exit without
	// acknowledging, which is no read of the result.
	marks    sync.Mutex
	consumed map[string]bool
	observed map[string]bool
	// Allows background jobs to survive server shutdown for recovery on restart.
	outlive bool
	// Set during shutdown to suppress exit notifications.
	closing atomic.Bool
	beating bool
	watch   globalWatch
	notes   notices
	policy  waitPolicy
	// Transient systemd scopes used under systemd.
	scopes *scopes
	// Unstopped scopes for dead processes, keyed by profile, retried on next startup.
	unresolved map[string][]checkpointEntry
	// Serializes checkpoint reads and writes so the latest state wins.
	saving sync.Mutex
	// Ended jobs the Exiters are still to hear of, and whether the goroutine that tells them is running. told wakes Close, under ends,
	// each time that goroutine ran out of jobs.
	ends       sync.Mutex
	ending     []exit
	delivering bool
	told       *sync.Cond
	// Clients that watch the process list for changes (Watching)
	subscribers subscribers
}

// Exiter is implemented by Registrants notified whenever a background job ends (normal exit, kill, session or icebath shutdown, or
// crash recovery on restart). session identifies the owning session and call identifies the launching tool call (or "" if none).
// Notifications run sequentially on a dedicated goroutine without holding job locks so implementations may safely acquire locks and query
// jobs without deadlock.
type Exiter interface {
	Exited(cfg *config.Config, session, call string)
}

// Exited notifies every registered Exiter (including nested registries) that a background job for session and call finished.
// Panics in one Exiter are logged without blocking subsequent Exiters.
func (r *Registry) Exited(cfg *config.Config, session, call string) {
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			nested.Exited(cfg, session, call)
			continue
		}
		if exiter, ok := registrant.(Exiter); ok {
			hear(exiter, cfg, session, call)
		}
	}
}

// hear invokes one Exiter for a finished job and recovers any panic as a logged error.
func hear(exiter Exiter, cfg *config.Config, session, call string) {
	defer func() {
		if cause := recover(); cause != nil {
			log.Error().Interface("panic", cause).Bytes("stack", debug.Stack()).Str("session", session).
				Msg("A hook on background process exits panicked")
		}
	}()
	exiter.Exited(cfg, session, call)
}

// exit is a job's end the Exiters are still to hear of.
type exit struct {
	cfg           *config.Config
	session, call string
}

// ended enqueues a job-exit notification for registered Exiters and starts the delivery goroutine if idle. Delivery is asynchronous so
// callers holding job or wrapper locks never re-enter Exiter hooks synchronously.
func (r *Jobs) ended(cfg *config.Config, session, call string) {
	r.ends.Lock()
	defer r.ends.Unlock()
	r.ending = append(r.ending, exit{cfg, session, call})
	if !r.delivering {
		r.delivering = true
		go r.deliver()
	}
}

// deliver dispatches queued job-exit notifications in order until the queue drains, even during shutdown so killed jobs are still
// reported before Close returns.
func (r *Jobs) deliver() {
	r.ends.Lock()
	for len(r.ending) > 0 {
		next := r.ending[0]
		r.ending = r.ending[1:]
		r.ends.Unlock()
		r.t.Registry.Exited(next.cfg, next.session, next.call)
		r.ends.Lock()
	}
	r.delivering = false
	r.told.Broadcast()
	r.ends.Unlock()
}

// settled waits until the Exiters heard of every job that ended so far.
func (r *Jobs) settled() {
	r.ends.Lock()
	for r.delivering {
		r.told.Wait()
	}
	r.ends.Unlock()
}

// Calling reports whether a job started by tool call is still running and either belongs to session or was started by session before
// being transferred.
func (r *Jobs) Calling(session, call string) bool {
	if call == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, j := range r.running {
		if (j.Session == session || j.origin == session) && j.Call == call && !j.Exited() {
			return true
		}
	}
	return false
}

func newJobs(t *Terminal) *Jobs {
	r := &Jobs{
		t:          t,
		running:    map[string]*Job{},
		finished:   map[string]*Job{},
		consumed:   map[string]bool{},
		observed:   map[string]bool{},
		notes:      notices{pending: map[string]*batch{}, deliverers: map[string]Deliver{}, lanes: map[string]*lane{}},
		policy:     waitPolicy{state: map[string]waitEntry{}},
		scopes:     newScopes(),
		unresolved: map[string][]checkpointEntry{},
	}
	r.told = sync.NewCond(&r.ends)
	return r
}

func (r *Jobs) consume(id string) {
	r.marks.Lock()
	r.consumed[id] = true
	r.marks.Unlock()
}

// observe records that a poll saw job id exit. The poll is read-only, so the completion notice still goes out.
func (r *Jobs) observe(id string) {
	r.marks.Lock()
	r.observed[id] = true
	r.marks.Unlock()
}

// read reports whether job id's result was read or its exit seen by a poll.
func (r *Jobs) read(id string) bool {
	r.marks.Lock()
	defer r.marks.Unlock()
	return r.consumed[id] || r.observed[id]
}

// Consumed reports whether a job's completion was already observed via wait or log.
func (r *Jobs) Consumed(id string) bool {
	r.marks.Lock()
	defer r.marks.Unlock()
	return r.consumed[id]
}

// insertRunning registers j in r.running with an assigned sequence number under r.mu.
func (r *Jobs) insertRunning(j *Job) {
	if j.runSeq == 0 {
		r.seq++
		j.runSeq = r.seq
	}
	r.running[j.ID] = j
	r.changed()
}

// insertFinished registers j in r.finished with an assigned sequence number under r.mu.
func (r *Jobs) insertFinished(j *Job) {
	if j.finSeq == 0 {
		r.seq++
		j.finSeq = r.seq
	}
	r.finished[j.ID] = j
	r.changed()
}

// Launch specifies parameters for starting a background job.
type Launch struct {
	// Profile configuration for the job.
	Config  *config.Config
	Session string
	Command string
	// Starting working directory.
	Cwd string
	// Execution environment; Spawner implementations run locally on the host.
	Env Environment
	// Run attached to a PTY for interactive input.
	Pty bool
	// Survives owning session termination.
	Persist bool
	// Callback for job notifications.
	Deliver Deliver
	// Send a completion notice on exit with up to Chars characters (default when zero).
	Notify bool
	Chars  int
	// Send watch notices for output lines matching any of these patterns.
	Patterns []string
	// Per-command environment variables.
	Vars map[string]string
	// Originating agent task and tool call IDs for hooks.
	Task string
	Call string
	// Data-use restrictions from the originating turn for hooks.
	DataUse []string
	// Subagent attribution line (e.g., `Started by subagent sa-0-1a2b3c4d. Task: "..."`), or empty.
	Attribution string
	// CwdFallback starts the job in the nearest usable ancestor when Cwd is gone, which Job.Fallback then reports. Only a launch in the
	// session folder sets it: a working folder the model named is refused instead of swapped for a parent.
	CwdFallback bool
	// Saved shell state text from earlier session commands used when checking stdin writes, or "" for a fresh shell
	Carried string
}

func (r *Jobs) newJob(s Launch, command string) *Job {
	profile := ""
	if s.Config != nil {
		profile = s.Config.Profile()
	}
	j := newJob("proc_"+strs.Random(6), command, profile)
	j.Session, j.Config, j.Cwd, j.Persist, j.Carried = s.Session, s.Config, s.Cwd, s.Persist, s.Carried
	j.origin = s.Session
	j.sandbox = sandboxOf(s.Config)
	if s.Config != nil && s.Session != "" {
		j.root = r.t.aliasOf(s.Config, s.Session)
	}
	j.Task, j.Call, j.Attribution, j.DataUse = s.Task, s.Call, strings.TrimSpace(s.Attribution), slices.Clone(s.DataUse)
	j.wsl = wslLauncher(command)
	j.StartedAt = time.Now()
	j.deliver = s.Deliver
	j.notify, j.completionChars, j.patterns = s.Notify, s.Chars, append([]string(nil), s.Patterns...)
	r.notes.remember(s.Session, s.Deliver)
	return j
}

// owns reports whether job processes should terminate when icebath exits.
func (r *Jobs) owns(persist bool) bool {
	return !persist && !r.outlive
}

// backgroundScript emits the two-part startup marker and runs command in a silenced subshell.
func backgroundScript(id, command string) string {
	return "set +m; printf '%s%s\\n' " + strs.Quote(startPrefix) + " " + strs.Quote(id+"__") + "; ( :\n" + command + "\n)\n__icebath_rc=$?; exec >/dev/null 2>&1; (exit $__icebath_rc)"
}

// Spawn starts a background job locally (PTY or pipe) or via nohup inside a non-local sandbox.
func (r *Jobs) Spawn(ctx context.Context, s Launch) (*Job, error) {
	spawner, local := s.Env.(Spawner)
	if !local {
		return r.spawnInEnv(ctx, s)
	}
	j := r.newJob(s, s.Command)
	j.hostPid = true
	j.marker = startPrefix + j.ID + "__"
	script := backgroundScript(j.ID, RewriteCompoundBackground(s.Command))
	// An empty value unsets its variable, as do the names a registrant unsets for the session.
	vars := r.t.sessionVars(ctx, s.Config, s.Session, s.Vars)
	build := func(script string) (Command, error) {
		command, err := spawner.Command(ctx, script, s.Cwd)
		if err != nil {
			return Command{}, err
		}
		command.Env = append(slices.DeleteFunc(command.Env, func(entry string) bool {
			name, _, _ := strings.Cut(entry, "=")
			_, own := vars[name]
			return name == SpawnEnv || own
		}), SpawnEnv+"="+SpawnTag(backgroundPurpose))
		for _, name := range slices.Sorted(maps.Keys(vars)) {
			if value := vars[name]; value != "" {
				command.Env = append(command.Env, name+"="+value)
			}
		}
		return command, nil
	}
	command, err := build(script)
	if err != nil {
		return nil, err
	}
	j.Cwd = command.Dir
	if checker, ok := s.Env.(interface {
		Enterable(cwd string) (string, bool, bool)
	}); ok && s.CwdFallback {
		if _, moved, checked := checker.Enterable(s.Cwd); checked && moved {
			j.fallback = &Fallback{Requested: s.Cwd, Used: command.Dir}
		}
	}
	suffix := j.ID
	if s.Pty {
		if !ptyAvailable() {
			j.ptyFallback = "the PTY library is not available on this host"
			log.Warn().Msg("PTY support unavailable, falling back to pipe mode")
		} else if err := r.startPty(j, r.scope(s.Config, j, command, j.ID, "PTY")); err != nil {
			j.ptyFallback = fmt.Sprintf("the PTY spawn failed (%v)", err)
			log.Warn().Msgf("PTY spawn failed (%v), falling back to pipe mode", err)
			if j.unit != "" {
				if !stopUnit(j.unit) {
					return nil, fmt.Errorf("failed to stop PTY systemd scope, refusing pipe fallback to prevent duplicate execution: %w", err)
				}
				j.unit, suffix = "", j.ID+"-pipe-fallback"
			}
		} else {
			return j, nil
		}
	}
	logPath := r.logFor(s.Config, j.ID, s.Persist)
	var out *os.File
	if logPath != "" {
		if out, err = openLog(logPath); err != nil {
			log.Warn().Err(err).Msg("Could not open the background process output log, so the process writes to a pipe")
			logPath = ""
		} else if command, err = build(recordExit(logPath, script)); err != nil {
			out.Close()
			return nil, err
		}
	}
	cmd := r.scope(s.Config, j, command, suffix, "Local").exec()
	NewSession(cmd)
	var p *HostProc
	if out != nil {
		p, err = StartTo(cmd, out)
		out.Close()
	} else {
		p, err = Start(cmd, nil)
	}
	if err != nil {
		if logPath != "" {
			os.Remove(logPath)
		}
		return nil, err
	}
	if r.owns(s.Persist) {
		p.Own(r.t.Supervisor)
		RegisterChild(s.Config, p.Pid(), backgroundPurpose)
	}
	j.proc, j.Pid = p, p.Pid()
	j.start, _ = StartTime(j.Pid)
	if logPath != "" {
		// The log reader owns the output, so a reconcile asks it to finish rather than settling the job itself.
		j.outputLog, j.selectable = logPath, true
		r.track(j, func() { r.tailLog(j) })
		return j, nil
	}
	r.track(j, func() { r.readPipe(j) })
	return j, nil
}

// Fallback returns where j started instead of its requested working folder, which was gone, or nil.
func (j *Job) Fallback() *Fallback {
	return j.fallback
}

func (c Command) exec() *exec.Cmd {
	cmd := exec.Command(c.Argv[0], c.Argv[1:]...)
	cmd.Dir, cmd.Env = c.Dir, c.Env
	return cmd
}

// startPty launches a 30x120 PTY with pagers disabled.
func (r *Jobs) startPty(j *Job, command Command) error {
	env := slices.Clone(command.Env)
	for _, pager := range []string{"GIT_PAGER", "PAGER"} {
		if !slices.ContainsFunc(env, func(entry string) bool { return strings.HasPrefix(entry, pager+"=") }) {
			env = append(env, pager+"=cat")
		}
	}
	p, err := startPty(command.Argv, command.Dir, env, 30, 120)
	if err != nil {
		return err
	}
	if r.owns(j.Persist) {
		r.t.Supervisor.Own(p.Pid())
		RegisterChild(j.Config, p.Pid(), backgroundPurpose)
	}
	j.pty, j.Pid = p, p.Pid()
	j.start, _ = StartTime(j.Pid)
	r.track(j, func() { r.readPty(j) })
	return nil
}

// Adopt promotes a running foreground HostProc to a background job, seeding its scrubber with soFar (including any unmasked trailing buffer).
func (r *Jobs) Adopt(s Launch, p *HostProc, soFar string) *Job {
	j := r.newJob(s, s.Command)
	j.proc, j.Pid, j.hostPid = p, p.Pid(), true
	j.start, _ = StartTime(j.Pid)
	owned := p.owned
	p.owned = 0
	switch {
	case owned != 0 && r.owns(false):
		p.owned = owned
	case owned != 0:
		r.t.Supervisor.Release(owned)
	}
	if soFar != "" {
		j.add(soFar)
	}
	r.track(j, func() { r.readPipe(j) })
	return j
}

// spawnInEnv launches a nohup background job inside a remote sandbox and starts log polling.
func (r *Jobs) spawnInEnv(ctx context.Context, s Launch) (*Job, error) {
	j := r.newJob(s, s.Command)
	j.env = s.Env
	j.marker = startPrefix + j.ID + "__"
	temp := strings.TrimRight(s.Env.TempDir(), "/")
	if !strings.HasPrefix(temp, "/") {
		temp = "/tmp"
	}
	logfile, pid, exit := fmt.Sprintf("%s/icebath_bg_%s.log", temp, j.ID), fmt.Sprintf("%s/icebath_bg_%s.pid", temp, j.ID), fmt.Sprintf("%s/icebath_bg_%s.exit", temp, j.ID)
	// set -m gives the job its own process group for a group kill, and the redirects keep it from holding the exec's pipes open.
	launch := fmt.Sprintf("mkdir -p %s && { set -m; ( nohup bash -lc %s > %s 2>&1; rc=$?; printf '%%s\\n' \"$rc\" > %s ) </dev/null >/dev/null 2>&1 & "+
		"echo $! > %s && cat %s; }",
		strs.Quote(temp), strs.Quote(backgroundScript(j.ID, s.Command)), strs.Quote(logfile), strs.Quote(exit), strs.Quote(pid), strs.Quote(pid))
	result, err := s.Env.Execute(ctx, launch, Exec{Cwd: s.Cwd, Raw: true, Env: s.Vars, Session: s.Session, CwdFallback: s.CwdFallback})
	if err != nil {
		return nil, err
	}
	if result.Fallback != nil {
		j.Cwd, j.fallback = result.Fallback.Used, result.Fallback
	}
	output := strings.TrimSpace(result.Output)
	for _, line := range strings.Split(output, "\n") {
		if n, err := strconv.Atoi(strings.TrimSpace(line)); err == nil && n > 0 {
			j.Pid = n
			break
		}
	}
	if j.Pid == 0 {
		if output == "" {
			output = "(no output)"
		}
		return nil, fmt.Errorf("launch wrapper exited %d without a PID: %s", result.Code, output)
	}
	r.track(j, func() { r.pollEnv(j, logfile, pid, exit) })
	return j, nil
}

// track registers j before starting its reader goroutine so exit notices never race registration.
func (r *Jobs) track(j *Job, reader func()) {
	j.readerDone = make(chan struct{})
	r.mu.Lock()
	r.pruneLocked()
	r.insertRunning(j)
	r.mu.Unlock()
	go func() {
		defer close(j.readerDone)
		reader()
	}()
	if j.env == nil {
		go r.follow(j, fence.Stamp())
	}
	r.checkpoint(j.Config)
}

// lockChanged is appended to a local job's output when it is stopped due to a skill lock change.
const lockChanged = "\n[icebath stopped this process because skill locks changed after it started, and OS-level protection only applies to " +
	"newly started processes. Run it again.]\n"

// follow terminates a local running job if OS-level skill lock protection changes past stamp on platforms where locks cannot update live
// processes. icebath does not restart the command automatically because commands may not be idempotent. The agent sees the exit and can
// re-run it.
func (r *Jobs) follow(j *Job, stamp uint64) {
	select {
	case <-j.readerDone:
	case <-fence.Moved(stamp):
		if j.addIfRunning(lockChanged) {
			r.kill(context.Background(), j, j.ID, "skill lock change", false, false)
		}
	}
}

// startup buffers job output until the startup marker line to discard shell startup noise.
type startup struct {
	marker  string
	head    string
	passing bool
	lineEnd bool
}

func newStartup(marker string) *startup {
	return &startup{marker: marker, passing: marker == ""}
}

// feed discards output before the startup marker and returns command output afterward.
func (f *startup) feed(text string) string {
	if f.passing {
		return f.dropLineEnd(text)
	}
	f.head += text
	i := strings.Index(f.head, f.marker)
	if i < 0 {
		if len(f.head) > startupHeadMax {
			return f.flush()
		}
		return ""
	}
	rest := f.head[i+len(f.marker):]
	f.passing, f.head, f.lineEnd = true, "", true
	return f.dropLineEnd(rest)
}

func (f *startup) dropLineEnd(text string) string {
	for f.lineEnd && text != "" {
		switch text[0] {
		case '\r':
			text = text[1:]
		case '\n':
			text, f.lineEnd = text[1:], false
		default:
			f.lineEnd = false
		}
	}
	return text
}

// flush releases buffered startup output if the marker never appeared.
func (f *startup) flush() string {
	head := f.head
	f.passing, f.head = true, ""
	return head
}

// ingest appends text to j and scans for watch pattern matches.
func (r *Jobs) ingest(j *Job, text string, unlessExited bool) {
	if !unlessExited {
		j.add(text)
	} else if !j.addIfRunning(text) {
		return
	}
	r.matchPatterns(j, text)
}

// readPipe drains a pipe job's stdout until EOF or idle after child exit.
func (r *Jobs) readPipe(j *Job) {
	start := newStartup(j.marker)
	dec := &decoder{}
	add := func(chunk string) {
		if chunk = start.feed(chunk); chunk != "" {
			r.ingest(j, chunk, false)
		}
	}
	stdout := newTap(j.proc.Output())
	j.selectable = true
	// While the process runs the reader waits for output with no timer. The exit and a request to finish end that wait.
	left := make(chan struct{})
	go func() {
		select {
		case <-j.proc.Done():
		case <-j.finishRequested.ch:
		case <-left:
			return
		}
		stdout.rouse()
	}()
	idle, drained := 0, 0
	buf := make([]byte, 4096)
	for {
		var n int
		var ready bool
		var err error
		finishing := j.finishRequested.isSet()
		switch {
		case finishing:
			// Once asked to finish, drain only buffered pipe output and stop.
			n, ready, err = stdout.within(buf, finalGrace)
		case stdout.isRoused():
			// A descendant can keep the pipe open after the process exits, so the reader goes once the pipe has stayed quiet.
			n, ready, err = stdout.within(buf, 200*time.Millisecond)
		default:
			n, ready, err = stdout.wait(buf)
		}
		if !ready && err == nil {
			if finishing {
				break
			}
			if _, done := j.proc.Poll(); done {
				idle++
			}
			if idle >= 3 {
				break
			}
			continue
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				log.Debug().Msgf("Process stdout reader ended: %v", err)
			}
			break
		}
		chunk := dec.decode(buf[:n])
		add(chunk)
		if j.finishRequested.isSet() {
			if drained += utf8.RuneCountInString(chunk); drained >= finalDrainMax {
				break
			}
		}
		idle = 0
	}
	close(left)
	stdout.end()
	r.finishReader(j, dec, start, add, func() error { _, err := j.proc.Wait(0); return err }, func() *int {
		code, done := j.proc.Poll()
		if !done {
			return nil
		}
		return &code
	})
}

// readPty reads a PTY job's output and answers terminal device queries.
func (r *Jobs) readPty(j *Job) {
	dec := &decoder{}
	responder := newQueryResponder(30, 120)
	start := newStartup(j.marker)
	add := func(text string) {
		if text = start.feed(text); text != "" {
			r.ingest(j, text, true)
		}
	}
	buf := make([]byte, 4096)
	var deadline time.Time
	drained := 0
	for {
		var n int
		var ready bool
		var err error
		if j.pty.Alive() {
			// The wait ends when output arrives, when the process exits, and when the PTY closes, so a quiet job costs nothing.
			n, ready, err = j.pty.ReadLive(buf)
		} else {
			// A descendant can keep the PTY open after the process exits, so what is left is read within a bounded time and size.
			if deadline.IsZero() {
				deadline = time.Now().Add(finalDrainWait)
			}
			wait := min(200*time.Millisecond, time.Until(deadline))
			if wait <= 0 {
				break
			}
			n, ready, err = j.pty.ReadWithin(buf, wait)
		}
		if n > 0 {
			chunk, replies := responder.process(buf[:n])
			if len(replies) > 0 && j.pty.Alive() {
				if werr := j.pty.Write(replies); werr != nil {
					log.Debug().Err(werr).Msg("PTY query response write failed")
				}
			}
			add(dec.decode(chunk))
		}
		if err != nil {
			break
		}
		if !deadline.IsZero() {
			drained += n
			if !ready || drained >= finalDrainMax {
				break
			}
		}
	}
	add(dec.decode(responder.flush()))
	r.finishReader(j, dec, start, add, func() error { j.pty.Wait(); return nil }, j.pty.ExitStatus)
}

// finishReader flushes the decoder and startup buffer, waits for exit, and marks the job finished. A scoped job that failed before its
// startup marker appeared never ran its command: systemd-run itself failed, so the user bus is checked (scopes.lostBus).
func (r *Jobs) finishReader(j *Job, dec *decoder, start *startup, add func(string), wait func() error, code func() *int) {
	add(dec.finish())
	started := start.passing
	add(start.flush())
	if err := wait(); err != nil {
		if code() == nil {
			log.Warn().Msgf("Wait for %s failed; process stays tracked: %v", j.ID, err)
			return
		}
		log.Warn().Msgf("Wait for %s failed; recording known exit status: %v", j.ID, err)
	}
	exit := code()
	if !started && j.unit != "" && exit != nil && *exit != 0 {
		r.scopes.lostBus(j.bus)
	}
	r.finish(j, exit, "exited", "", true)
}

// finish marks j exited and moves it to finished, reporting whether this call recorded the exit.
func (r *Jobs) finish(j *Job, code *int, reason, source string, fromReader bool) bool {
	j.mu.Lock()
	recorded := j.markExited(code, reason, source)
	j.mu.Unlock()
	r.moveToFinished(j, fromReader)
	return recorded
}

// moveToFinished transitions j from running to finished and schedules completion notification.
func (r *Jobs) moveToFinished(j *Job, fromReader bool) bool {
	r.mu.Lock()
	_, wasRunning := r.running[j.ID]
	if wasRunning {
		j.finishClaimed = true
		j.mu.Lock()
		j.exitedAt = time.Now()
		j.mu.Unlock()
		r.saveReceipt(j)
		delete(r.running, j.ID)
	}
	claimed := j.finishClaimed
	r.insertFinished(j)
	r.mu.Unlock()
	if j.proc != nil {
		j.proc.Release()
	} else if j.pty != nil && r.owns(j.Persist) {
		r.t.Supervisor.Release(j.Pid)
	}
	defer func() {
		if wasRunning || !claimed {
			j.completed.set()
		}
	}()
	r.releaseHandles(j, fromReader)
	r.checkpoint(j.Config)
	r.policy.forget(j.ID)
	if wasRunning {
		r.completion(j)
		// Only the caller that removed the job from running jobs reaches here, ensuring Exiters are notified once.
		r.ended(j.Config, j.Session, j.Call)
	}
	return wasRunning
}

// releaseHandles closes a finished job's pipe and PTY handles.
func (r *Jobs) releaseHandles(j *Job, fromReader bool) {
	if j.proc != nil && j.proc.Output() != nil {
		j.proc.Output().Close()
	}
	if j.pty != nil && (fromReader || !j.readerAlive()) {
		j.pty.Close()
	}
}

// pruneLocked removes expired and oldest excess finished jobs under r.mu.
func (r *Jobs) pruneLocked() {
	var expired []string
	prunable := map[string]*Job{}
	for id, j := range r.finished {
		if !j.scopePending && (!j.finishClaimed || j.completed.isSet()) {
			prunable[id] = j
			// Measure TTL from exit time so long-running jobs stay visible after completion.
			j.mu.Lock()
			ended := j.exitedAt
			j.mu.Unlock()
			if ended.IsZero() {
				ended = j.StartedAt
			}
			if time.Since(ended) > finishedTTL {
				expired = append(expired, id)
			}
		}
	}
	if len(r.running)+len(r.finished)-len(expired) >= maxJobs {
		oldest := ""
		for id, j := range prunable {
			if !slices.Contains(expired, id) && (oldest == "" || j.StartedAt.Before(r.finished[oldest].StartedAt) || j.StartedAt.Equal(r.finished[oldest].StartedAt) && id < oldest) {
				oldest = id
			}
		}
		if oldest != "" {
			expired = append(expired, oldest)
		}
	}
	for _, id := range expired {
		r.releaseHandles(r.finished[id], false)
		delete(r.finished, id)
	}
	if len(expired) > 0 {
		r.changed()
	}
	r.marks.Lock()
	for _, marks := range []map[string]bool{r.consumed, r.observed} {
		for id := range marks {
			if r.running[id] == nil && r.finished[id] == nil {
				delete(marks, id)
			}
		}
	}
	r.marks.Unlock()
}

// wslLauncher reports whether command invokes wsl or wsl.exe.
func wslLauncher(command string) bool {
	if strings.TrimSpace(command) == "" {
		return false
	}
	var candidates []string
	if words, err := strs.Shell(command); err == nil && len(words) > 0 {
		candidates = append(candidates, words[0])
	}
	if words := strings.Fields(command); len(words) > 0 {
		candidates = append(candidates, words[0])
	}
	for _, first := range candidates {
		base := strings.ToLower(strings.Trim(filepath.Base(strings.ReplaceAll(first, `\`, "/")), `'"`))
		if base == "wsl" || base == "wsl.exe" {
			return true
		}
	}
	return false
}

// Running reports whether any active job belongs to one of sessions.
func (r *Jobs) Running(sessions ...string) bool {
	r.mu.Lock()
	jobs := make([]*Job, 0, len(r.running))
	for _, j := range r.running {
		jobs = append(jobs, j)
	}
	r.mu.Unlock()
	for _, j := range jobs {
		r.refresh(j)
		if !j.Exited() && slices.Contains(sessions, j.Session) {
			return true
		}
	}
	return false
}

// runningIn reports whether any active job runs inside env, whichever session started it.
func (r *Jobs) runningIn(env Environment) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, j := range r.running {
		if j.env == env && !j.Exited() {
			return true
		}
	}
	return false
}

// settleClosed marks every running job polled through env as lost, because a closed environment can no longer report on it and its
// poller would keep polling a sandbox that is gone. It returns how many jobs it settled.
func (r *Jobs) settleClosed(env Environment) int {
	if env == nil {
		// A nil environment would match every job that runs on this computer.
		return 0
	}
	r.mu.Lock()
	var polled []*Job
	for _, j := range r.running {
		if j.env == env {
			polled = append(polled, j)
		}
	}
	r.mu.Unlock()
	settled := 0
	for _, j := range polled {
		// A job that exits between the snapshot and its settlement keeps its own result.
		code := -1
		if r.finish(j, &code, "lost", "env_closed", false) {
			settled++
		}
	}
	return settled
}

// Transfer reassigns a running job from one session to another (e.g., subagent handoff), updating notification delivery and the handoff
// note.
func (r *Jobs) Transfer(cfg *config.Config, from, id, to string, deliver Deliver, note string) *Job {
	j := r.Get(cfg, from, id)
	if j == nil || j.Session != from || j.Exited() {
		return nil
	}
	r.mu.Lock()
	j.Session, j.root = to, r.t.aliasOf(cfg, to)
	r.changed()
	r.mu.Unlock()
	j.mu.Lock()
	j.deliver, j.handoff = deliver, note
	j.mu.Unlock()
	r.notes.remember(to, deliver)
	r.checkpoint(j.Config)
	return j
}

// Get finds a job by exact ID or unique prefix across active jobs, finished jobs, and saved receipts for cfg's profile, as session may
// act on it. A job of another conversation, or of another hosted sandbox, is returned as nil exactly like a missing one, so its ID
// cannot be probed; an empty session is the daemon's own plumbing and sees every job of the profile.
func (r *Jobs) Get(cfg *config.Config, session, id string) *Job {
	if id == "" {
		return nil
	}
	r.mu.Lock()
	j := r.running[id]
	if j == nil {
		j = r.finished[id]
	}
	r.mu.Unlock()
	if j != nil && !j.visible(cfg) {
		j = nil
	}
	if j == nil && cfg != nil {
		j = r.receipts(cfg, session, id)[id]
	}
	if j == nil {
		j = r.prefix(cfg, session, id)
	}
	if j != nil && !r.allowed(cfg, session, j) {
		return nil
	}
	return r.refresh(j)
}

// prefix matches a job by unique ID prefix (accepting a bare suffix without proc_).
func (r *Jobs) prefix(cfg *config.Config, session, query string) *Job {
	query = strings.TrimSpace(query)
	if !strings.HasPrefix(query, "proc_") {
		query = "proc_" + query
	}
	if len(query)-len("proc_") < 4 {
		return nil
	}
	matches := map[string]*Job{}
	if cfg != nil {
		matches = r.receipts(cfg, session, query)
	}
	var a *access
	if session != "" {
		a = r.accessFor(cfg, session)
		a.load()
	}
	r.mu.Lock()
	// Another sandbox's or another conversation's job neither matches nor makes a prefix ambiguous.
	for _, table := range []map[string]*Job{r.running, r.finished} {
		for id, j := range table {
			if !strings.HasPrefix(id, query) || !j.visible(cfg) {
				continue
			}
			if a != nil && !a.allows(j.Session, j.root) {
				continue
			}
			matches[id] = j
		}
	}
	r.mu.Unlock()
	if len(matches) != 1 {
		return nil
	}
	for _, j := range matches {
		return j
	}
	return nil
}

// ofProfile reports whether j belongs to cfg's profile (true when cfg is nil).
func ofProfile(cfg *config.Config, j *Job) bool {
	return cfg == nil || j.Config != nil && j.Config.Profile() == cfg.Profile()
}

// refresh checks a detached job's host PID and transitions exited or recycled jobs (retaining systemd-scoped exited jobs for cleanup). A
// job adopted with its output log is left to its log reader, which collects the recorded exit itself.
func (r *Jobs) refresh(j *Job) *Job {
	if j == nil || j.Exited() || !j.Detached || !j.hostPid || j.outputLog != "" {
		return j
	}
	switch fate(j.Pid, j.start) {
	case "running":
		return j
	case "gone":
		// Record the transition and update the checkpoint only on the first observation.
		j.mu.Lock()
		first := !j.exited
		if first {
			j.appendLocked("", true)
		}
		j.exited = true
		j.stirLocked()
		j.mu.Unlock()
		if first {
			r.mu.Lock()
			delete(r.running, j.ID)
			delete(r.finished, j.ID)
			if j.unit != "" {
				r.insertFinished(j)
			}
			r.changed()
			r.mu.Unlock()
			r.checkpoint(j.Config)
			j.completed.set()
			r.ended(j.Config, j.Session, j.Call)
		}
		if j.unit != "" {
			return j
		}
		return nil
	}
	r.closeReused(j)
	return j
}

// closeReused closes a recovered job when its PID was reassigned to another process without signaling it.
func (r *Jobs) closeReused(j *Job) {
	j.mu.Lock()
	if j.exited {
		j.mu.Unlock()
		return
	}
	j.appendLocked("", true)
	j.exited, j.exitedAt = true, time.Now()
	j.stirLocked()
	j.mu.Unlock()
	r.mu.Lock()
	delete(r.running, j.ID)
	r.insertFinished(j)
	r.mu.Unlock()
	r.checkpoint(j.Config)
	j.completed.set()
	// The process that held the PID is gone, so the job ended.
	r.ended(j.Config, j.Session, j.Call)
}

// fate checks a PID and start time, returning "running", "reused", or "gone".
func fate(pid int, start int64) string {
	running, current, known := standing(pid)
	switch {
	case !running:
		return "gone"
	case start == 0 || !known || current == start:
		return "running"
	}
	return "reused"
}

// reconcile transitions a local job after its child exited with an orphaned pipe, optionally waiting up to finalDrainWait for the
// reader to finish draining.
func (r *Jobs) reconcile(j *Job, wait bool) {
	if j == nil || j.Exited() || j.proc == nil {
		return
	}
	code, done := j.proc.Poll()
	if !done {
		return
	}
	if j.selectable && j.readerAlive() {
		j.finishRequested.set()
		j.mu.Lock()
		if j.drainAsked.IsZero() {
			j.drainAsked = time.Now()
		}
		left := finalDrainWait - time.Since(j.drainAsked)
		j.mu.Unlock()
		if !wait && left > 0 {
			return
		}
		if j.completed.wait(left) {
			return
		}
		j.mu.Lock()
		if j.exited {
			j.mu.Unlock()
			return
		}
		j.markExited(&code, "exited", "")
		j.mu.Unlock()
		log.Info().Msgf("Reconciled session %s: direct child exited with code %d; reader will publish completion after final drain.", j.ID, code)
		return
	}
	// Move to finished only on the first call that observes the exited child.
	j.mu.Lock()
	if j.exited {
		j.mu.Unlock()
		return
	}
	j.markExited(&code, "exited", "")
	j.mu.Unlock()
	log.Info().Msgf("Reconciled session %s: direct child exited with code %d but reader was still blocked (orphaned pipe). Flipped to "+
		"exited.", j.ID, code)
	r.moveToFinished(j, false)
}
