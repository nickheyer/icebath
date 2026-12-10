package terminal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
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
	// Cached ANSI-stripped output for the processes screen, invalidated on change.
	shown      string
	shownTotal int
	shownLen   int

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
	j.output += text
	j.total += utf8.RuneCountInString(text)
	if utf8.RuneCountInString(j.output) > maxOutput {
		j.output = strs.Tail(j.output, maxOutput)
	}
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

// markExited flushes the scrubber and records exit metadata without overwriting a prior kill.
func (j *Job) markExited(code *int, reason, source string) {
	j.appendLocked("", true)
	j.exited = true
	if j.reason != "killed" {
		j.code, j.reason = code, reason
		if source != "" {
			j.source = source
		}
	}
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
	return term.StripANSI(strs.Tail(j.output, n))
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
		j.shown, j.shownTotal, j.shownLen = strings.Clone(term.StripANSI(j.output)), j.total, len(j.output)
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
	// Job IDs with completion output already read via wait or log.
	marks    sync.Mutex
	consumed map[string]bool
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
}

func newJobs(t *Terminal) *Jobs {
	return &Jobs{
		t:          t,
		running:    map[string]*Job{},
		finished:   map[string]*Job{},
		consumed:   map[string]bool{},
		notes:      notices{pending: map[string]*batch{}, deliverers: map[string]Deliver{}, lanes: map[string]*lane{}},
		policy:     waitPolicy{state: map[string]waitEntry{}},
		scopes:     newScopes(),
		unresolved: map[string][]checkpointEntry{},
	}
}

func (r *Jobs) consume(id string) {
	r.marks.Lock()
	r.consumed[id] = true
	r.marks.Unlock()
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
}

func (r *Jobs) insertFinished(j *Job) {
	if j.finSeq == 0 {
		r.seq++
		j.finSeq = r.seq
	}
	r.finished[j.ID] = j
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
}

func (r *Jobs) newJob(s Launch, command string) *Job {
	profile := ""
	if s.Config != nil {
		profile = s.Config.Profile()
	}
	j := newJob("proc_"+strs.Random(6), command, profile)
	j.Session, j.Config, j.Cwd, j.Persist = s.Session, s.Config, s.Cwd, s.Persist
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
	command, err := spawner.Command(ctx, script, s.Cwd)
	if err != nil {
		return nil, err
	}
	j.Cwd = command.Dir
	command.Env = append(slices.DeleteFunc(command.Env, func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		_, own := s.Vars[name]
		return name == SpawnEnv || own
	}), SpawnEnv+"="+SpawnTag(backgroundPurpose))
	for _, name := range slices.Sorted(maps.Keys(s.Vars)) {
		if value := s.Vars[name]; value != "" {
			command.Env = append(command.Env, name+"="+value)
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
	cmd := r.scope(s.Config, j, command, suffix, "Local").exec()
	NewSession(cmd)
	p, err := Start(cmd, nil)
	if err != nil {
		return nil, err
	}
	if r.owns(s.Persist) {
		p.Own(r.t.Supervisor)
		RegisterChild(s.Config, p.Pid(), backgroundPurpose)
	}
	j.proc, j.Pid = p, p.Pid()
	j.start, _ = StartTime(j.Pid)
	r.track(j, func() { r.readPipe(j) })
	return j, nil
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
	launch := fmt.Sprintf("mkdir -p %s && ( nohup bash -lc %s > %s 2>&1; rc=$?; printf '%%s\\n' \"$rc\" > %s ) & echo $! > %s && cat %s",
		strs.Quote(temp), strs.Quote(backgroundScript(j.ID, s.Command)), strs.Quote(logfile), strs.Quote(exit), strs.Quote(pid), strs.Quote(pid))
	result, err := s.Env.Execute(ctx, launch, Exec{Cwd: s.Cwd, Raw: true, Env: s.Vars, Session: s.Session})
	if err != nil {
		return nil, err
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
	r.track(j, func() { r.poll(j, logfile, pid, exit) })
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
	r.checkpoint(j.Config)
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
	stdout := j.proc.Output()
	j.selectable = true
	idle, drained := 0, 0
	buf := make([]byte, 4096)
	for {
		timeout := 200 * time.Millisecond
		if j.finishRequested.isSet() {
			timeout = 0
		}
		n, ready, err := readChunk(stdout, buf, timeout)
		if !ready && err == nil {
			if j.finishRequested.isSet() {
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
	for j.pty.Alive() {
		n, err := j.pty.Read(buf)
		if err != nil {
			break
		}
		if n == 0 {
			continue
		}
		chunk, replies := responder.process(buf[:n])
		if len(replies) > 0 {
			if err := j.pty.Write(replies); err != nil {
				log.Debug().Err(err).Msg("PTY query response write failed")
			}
		}
		add(dec.decode(chunk))
	}
	add(dec.decode(responder.flush()))
	r.finishReader(j, dec, start, add, func() error { j.pty.Wait(); return nil }, j.pty.ExitStatus)
}

// finishReader flushes the decoder and startup buffer, waits for exit, and marks the job finished.
func (r *Jobs) finishReader(j *Job, dec *decoder, start *startup, add func(string), wait func() error, code func() *int) {
	add(dec.finish())
	add(start.flush())
	if err := wait(); err != nil {
		if code() == nil {
			log.Warn().Msgf("Wait for %s failed; process stays tracked: %v", j.ID, err)
			return
		}
		log.Warn().Msgf("Wait for %s failed; recording known exit status: %v", j.ID, err)
	}
	r.finish(j, code(), "exited", "", true)
}

// poll periodically fetches new log bytes and exit status for a sandbox job.
func (r *Jobs) poll(j *Job, logfile, pid, exit string) {
	ctx := context.Background()
	start := newStartup(j.marker)
	offset := 0
	add := func(delta string) bool {
		if delta == "" {
			return true
		}
		if !j.addIfRunning(delta) {
			return false
		}
		r.matchPatterns(j, delta)
		return true
	}
	end := func(code *int, reason, source string) {
		add(start.flush())
		r.finish(j, code, reason, source, true)
	}
	lost := func() {
		code := -1
		end(&code, "lost", "backend_lost")
	}
	for !j.Exited() {
		time.Sleep(2 * time.Second)
		result, err := j.env.Execute(ctx, logDelta(strs.Quote(logfile), offset), Exec{Timeout: 10 * time.Second, Raw: true})
		if err != nil {
			lost()
			return
		}
		header, delta, _ := strings.Cut(result.Output, "\n")
		size, used := -1, -1
		if parts := strings.Fields(header); len(parts) == 2 {
			a, errA := strconv.Atoi(parts[0])
			b, errB := strconv.Atoi(parts[1])
			if errA == nil && errB == nil {
				size, used = a, b
			}
		}
		if size < 0 {
			delta = ""
		} else {
			if used < offset {
				// Reset buffered output and scrubber state if the log was truncated or rotated.
				j.mu.Lock()
				gone := j.exited
				if !gone {
					j.output = ""
					j.scrub.flush()
				}
				j.mu.Unlock()
				if gone {
					return
				}
			}
			offset = size
		}
		if !add(start.feed(delta)) {
			return
		}
		check, err := j.env.Execute(ctx, fmt.Sprintf("kill -0 \"$(cat %s 2>/dev/null)\" 2>/dev/null; echo $?", strs.Quote(pid)), Exec{Timeout: 5 * time.Second, Raw: true})
		if err != nil {
			lost()
			return
		}
		lines := strings.Split(strings.TrimSpace(check.Output), "\n")
		if strings.TrimSpace(check.Output) == "" || strings.TrimSpace(lines[len(lines)-1]) == "0" {
			continue
		}
		status, err := j.env.Execute(ctx, "cat "+strs.Quote(exit)+" 2>/dev/null", Exec{Timeout: 5 * time.Second, Raw: true})
		if err != nil {
			lost()
			return
		}
		code := -1
		if text := strings.TrimSpace(status.Output); text != "" {
			last := strings.Split(text, "\n")
			if n, err := strconv.Atoi(strings.TrimSpace(last[len(last)-1])); err == nil {
				code = n
			}
		}
		end(&code, "exited", "")
		return
	}
}

// logDelta builds a shell command that reads log bytes since offset on a UTF-8 boundary.
func logDelta(path string, offset int) string {
	return fmt.Sprintf("O=%d; ", offset) +
		fmt.Sprintf("S=$({ wc -c < %s; } 2>/dev/null | tr -dc '0-9'); ", path) +
		"S=${S:-0}; " +
		`if [ "$S" -lt "$O" ]; then O=0; fi; ` +
		`N=0; P=$S; while [ "$P" -gt "$O" ] && [ "$N" -lt 3 ]; do ` +
		fmt.Sprintf("B=$(tail -c +$P %s 2>/dev/null | head -c 1 | od -An -to1 | tr -dc '0-9'); ", path) +
		`case "$B" in 2[0-7][0-7]) P=$((P-1)); N=$((N+1));; *) break;; esac; done; ` +
		`if [ "$N" -gt 0 ] || [ "$P" -eq "$S" ]; then ` +
		fmt.Sprintf("B=$(tail -c +$P %s 2>/dev/null | head -c 1 | od -An -to1 | tr -dc '0-9'); ", path) +
		`case "$B" in 3[0-3][0-7]) L=2;; 3[4-5][0-7]) L=3;; 3[6-7][0-7]) L=4;; *) L=1;; esac; ` +
		`if [ "$L" -gt $((N+1)) ]; then S=$((P-1)); fi; fi; ` +
		`echo "$S $O"; ` +
		fmt.Sprintf(`if [ "$S" -gt "$O" ]; then tail -c +$((O+1)) %s 2>/dev/null | head -c $((S-O)); fi`, path)
}

// finish marks j exited and moves it to finished.
func (r *Jobs) finish(j *Job, code *int, reason, source string, fromReader bool) {
	j.mu.Lock()
	j.markExited(code, reason, source)
	j.mu.Unlock()
	r.moveToFinished(j, fromReader)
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
	r.marks.Lock()
	for id := range r.consumed {
		if r.running[id] == nil && r.finished[id] == nil {
			delete(r.consumed, id)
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

// Transfer reassigns a running job from one session to another (e.g., subagent handoff),
// updating notification delivery and the handoff note.
func (r *Jobs) Transfer(cfg *config.Config, from, id, to string, deliver Deliver, note string) *Job {
	j := r.Get(cfg, from, id)
	if j == nil || j.Session != from || j.Exited() {
		return nil
	}
	r.mu.Lock()
	j.Session = to
	r.mu.Unlock()
	j.mu.Lock()
	j.deliver, j.handoff = deliver, note
	j.mu.Unlock()
	r.notes.remember(to, deliver)
	r.checkpoint(j.Config)
	return j
}

// Get finds a job by exact ID or unique prefix across active jobs, finished jobs, and saved receipts for cfg's profile.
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
	if j != nil && !ofProfile(cfg, j) {
		j = nil
	}
	if j == nil && cfg != nil {
		j = r.receipts(cfg, session, id)[id]
	}
	if j == nil {
		j = r.prefix(cfg, session, id)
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
	r.mu.Lock()
	for _, table := range []map[string]*Job{r.running, r.finished} {
		for id, j := range table {
			if strings.HasPrefix(id, query) && ofProfile(cfg, j) {
				matches[id] = j
			}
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

// refresh checks a detached job's host PID and transitions exited or recycled jobs (retaining systemd-scoped exited jobs for cleanup).
func (r *Jobs) refresh(j *Job) *Job {
	if j == nil || j.Exited() || !j.Detached || !j.hostPid {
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
		j.mu.Unlock()
		if first {
			r.mu.Lock()
			delete(r.running, j.ID)
			delete(r.finished, j.ID)
			if j.unit != "" {
				r.insertFinished(j)
			}
			r.mu.Unlock()
			r.checkpoint(j.Config)
			j.completed.set()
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
	j.mu.Unlock()
	r.mu.Lock()
	delete(r.running, j.ID)
	r.insertFinished(j)
	r.mu.Unlock()
	r.checkpoint(j.Config)
	j.completed.set()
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

// reconcile transitions a local job after its child exited with an orphaned pipe, optionally waiting up to finalDrainWait for the reader to finish draining.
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
