package terminal

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Grace period after a command deadline before the backstop kills it.
const backstopGrace = 2 * time.Second

// Timeout for probing passwordless sudo inside a backend.
const sudoProbeTimeout = 3 * time.Second

// Timeout for copying a file out of an environment.
const fetchTimeout = 5 * time.Minute

// Runner abstracts backend process execution and lifecycle operations for Shell.
type Runner interface {
	// Start bash with script, as a login shell if login is true, optionally providing stdin.
	Run(ctx context.Context, script string, login bool, timeout time.Duration, stdin *string) (Proc, error)
	// Stop the process and its descendants.
	Kill(p Proc)
	// Immediately terminate the process without grace on shutdown.
	ForceKill(p Proc)
	// Remove environment resources; force also removes persistent sandboxes.
	Cleanup(force bool) error
}

// TempDirer provides a custom sandbox-side temporary directory instead of /tmp.
type TempDirer interface {
	TempDir() string
}

// Quoter provides custom path and directory quoting (for example, Windows paths in Git Bash).
type Quoter interface {
	QuoteCwd(cwd string) string
	QuotePath(path string) string
}

// Preparer runs setup tasks before each command, such as syncing files.
type Preparer interface {
	Prepare(ctx context.Context) error
}

// Observer validates or transforms a reported working directory, returning the path to use and whether to keep it.
type Observer interface {
	Observe(previous, cwd string) (string, bool)
}

// Finisher runs cleanup after a command process exits.
type Finisher interface {
	Finish(p Proc)
}

// ShellOptions configures a Shell instance.
type ShellOptions struct {
	Backend string
	Cwd     string
	Timeout time.Duration
	// Persist preserves exported variables across commands.
	Persist bool
	// Heredoc embeds stdin as a heredoc for backends without stdin pipe support.
	Heredoc bool
	// SudoProbe checks sudo -n true before prompting for a password.
	SudoProbe bool
	// Environment capability metadata.
	Persistent    bool
	SessionScoped bool
	HostFiles     bool
	HostCwd       string
	Mount         string
	// Maximum duration for the login shell snapshot (defaults to 30s).
	SnapshotTimeout time.Duration
	// Returns variable names forwarded per command by the backend, excluded from snapshots and restored after sourcing.
	Forwarded func() []string
}

// Shell manages shared bash execution across backends, including login snapshots, persistent exports, cwd tracking, and output capture.
type Shell struct {
	runner   Runner
	terminal *Terminal
	opts     ShellOptions

	mu       sync.Mutex
	cwd      string
	ready    bool
	nonlogin bool
	// Set if the sandbox was recreated during the active command.
	recreated bool
	home      string
	// Variable names forwarded by the backend, excluded from snapshots for the environment lifetime.
	forwarded map[string]bool

	id         string
	snapshot   string
	cwdFile    string
	cwdMarker  string
	pipeMarker string
	// Target session owning this environment's snapshot, or empty if shared across sessions.
	session string
}

// NewShell creates a Shell backed by runner and initializes snapshot and marker paths.
func NewShell(spec *Spec, runner Runner, opts ShellOptions) *Shell {
	if opts.SnapshotTimeout <= 0 {
		opts.SnapshotTimeout = 30 * time.Second
	}
	s := &Shell{runner: runner, terminal: spec.Terminal, opts: opts, cwd: opts.Cwd, id: strs.Random(6), session: spec.Session}
	temp := strings.TrimRight(s.TempDir(), "/")
	s.snapshot = temp + "/icebath-snap-" + s.id + ".sh"
	s.cwdFile = temp + "/icebath-cwd-" + s.id + ".txt"
	s.cwdMarker = "__ICEBATH_CWD_" + s.id + "__"
	s.pipeMarker = "__ICEBATH_PIPE_" + s.id + "__"
	return s
}

func (s *Shell) Backend() string { return s.opts.Backend }

func (s *Shell) Cwd() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cwd
}

func (s *Shell) SetCwd(cwd string) {
	s.mu.Lock()
	s.cwd = cwd
	s.mu.Unlock()
}

func (s *Shell) TempDir() string {
	if t, ok := s.runner.(TempDirer); ok {
		return t.TempDir()
	}
	return "/tmp"
}

func (s *Shell) Mount() (string, string) { return s.opts.HostCwd, s.opts.Mount }
func (s *Shell) Persistent() bool        { return s.opts.Persistent }
func (s *Shell) SessionScoped() bool     { return s.opts.SessionScoped }
func (s *Shell) HostFiles() bool         { return s.opts.HostFiles }

// Snapshot returns the paths to the session snapshot and cwd tracking file.
func (s *Shell) Snapshot() (snapshot, cwdFile string) { return s.snapshot, s.cwdFile }

func (s *Shell) SandboxHome() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.home
}

// StampHome records the sandbox home directory reported by the backend.
func (s *Shell) StampHome(home string) {
	s.mu.Lock()
	s.home = home
	s.mu.Unlock()
}

// MarkRecreated flags that the sandbox was recreated during the current command.
func (s *Shell) MarkRecreated() {
	s.mu.Lock()
	s.recreated = true
	s.mu.Unlock()
}

func (s *Shell) Cleanup(force bool) error { return s.runner.Cleanup(force) }

// Kill terminates a running process and its children.
func (s *Shell) Kill(p Proc) { s.runner.Kill(p) }

func (s *Shell) quoteCwd(cwd string) string {
	if q, ok := s.runner.(Quoter); ok {
		return q.QuoteCwd(cwd)
	}
	return QuoteCwd(cwd)
}

func (s *Shell) quotePath(path string) string {
	if q, ok := s.runner.(Quoter); ok {
		return q.QuotePath(path)
	}
	return strs.Quote(path)
}

// QuoteCwd quotes a cd target while preserving leading tilde expansion.
func QuoteCwd(cwd string) string {
	switch {
	case cwd == "~":
		return cwd
	case cwd == "~/":
		return "$HOME"
	case strings.HasPrefix(cwd, "~/"):
		return "$HOME/" + strs.Quote(cwd[2:])
	}
	return strs.Quote(cwd)
}

// Quoted paths and markers used to construct a single command wrapper script.
type scriptPaths struct {
	cwd, snapshot, base, template, marker string
}

func (s *Shell) paths(cwd string) scriptPaths {
	return s.pathsOf(cwd, "")
}

// pathsOf returns wrapper paths scoped to the given session.
func (s *Shell) pathsOf(cwd, session string) scriptPaths {
	own := s.snapshotOf(session)
	return scriptPaths{cwd: s.quoteCwd(cwd), snapshot: s.quotePath(own), base: s.quotePath(s.snapshot), template: s.quotePath(own + snapTemplate),
		marker: s.cwdMarker}
}

// mktemp template suffix for atomic snapshot updates.
var snapTemplate = ".tmp." + strings.Repeat("X", 10)

// snapshotOf returns the snapshot path for session, using a per-session copy when running in another session's sandbox.
func (s *Shell) snapshotOf(session string) string {
	if session == "" || session == s.session {
		return s.snapshot
	}
	sum := sha256.Sum256([]byte(session))
	return strings.TrimSuffix(s.snapshot, ".sh") + "-" + hex.EncodeToString(sum[:6]) + ".sh"
}

// Seed initializes session's snapshot as a copy of parent's current snapshot.
func (s *Shell) Seed(ctx context.Context, session, parent string) {
	s.mu.Lock()
	ready := s.ready
	s.mu.Unlock()
	from, to := s.snapshotOf(parent), s.snapshotOf(session)
	if !ready || !s.opts.Persist || from == to {
		return
	}
	p, err := s.runner.Run(ctx, "cp -f "+s.quotePath(from)+" "+s.quotePath(to)+" 2>/dev/null || true", false, s.opts.SnapshotTimeout, nil)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to copy parent session snapshot")
		return
	}
	s.wait(ctx, p, wait{timeout: s.opts.SnapshotTimeout})
}

// Shell variable holding the temporary snapshot path from mktemp.
const snapTmp = `"$__icebath_snap_tmp"`

// exportDump writes export -p while excluding icebath internal and backend-forwarded variables.
func exportDump(path string, forwarded []string) string {
	extra := ""
	if len(forwarded) > 0 {
		extra = " " + strs.Quote(forwarded...)
	}
	return "{ ( unset ${!ICEBATH_SESSION_*} ${!ICEBATH_CRON_AUTO_DELIVER_*} AI_AGENT ICEBATH_AGENT ICEBATH_DELEGATED_CHILD_CONTEXT " +
		"ICEBATH_CRON_SESSION ${!ICEBATH_RPC_*} ICEBATH_KERNEL_DIR ICEBATH_UI_SESSION_ID " + LineageEnv + extra + " 2>/dev/null; export -p; ) || true; } > " +
		path
}

// scoped returns the sorted list of backend-forwarded variable names.
func (s *Shell) scoped() []string {
	var names []string
	if s.opts.Forwarded != nil {
		names = s.opts.Forwarded()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, name := range names {
		if envName.MatchString(name) {
			if s.forwarded == nil {
				s.forwarded = map[string]bool{}
			}
			s.forwarded[name] = true
		}
	}
	out := make([]string, 0, len(s.forwarded))
	for name := range s.forwarded {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// keepForwarded generates shell snippets to save and restore backend-forwarded variables around snapshot sourcing.
func keepForwarded(names []string) (save, restore []string) {
	for _, name := range names {
		present, value := "_ICEBATH_RUNTIME_PASSTHROUGH_"+name+"_PRESENT", "_ICEBATH_RUNTIME_PASSTHROUGH_"+name+"_VALUE"
		save = append(save, present+"=${"+name+"+x}", value+"=${"+name+"-}")
		restore = append(restore, `if [ "$`+present+`" = x ]; then export `+name+`="$`+value+`"; else unset `+name+`; fi`, "unset "+present+" "+value)
	}
	return save, restore
}

func cwdPrintf(marker string) string {
	return fmt.Sprintf(`printf '\n%s%%s%s\n' "$(pwd -P)"`, marker, marker)
}

// bootstrapScript generates the login shell script that captures exports, functions, and aliases atomically.
func bootstrapScript(p scriptPaths, forwarded []string) string {
	return "umask 077\n" +
		"__icebath_snap_tmp=$(mktemp " + p.template + ") || exit 1\n" +
		exportDump(snapTmp, forwarded) + "\n" +
		"__icebath_fns=$(declare -F | awk '{print $3}' | grep -vE '^_[^_]') || true\n" +
		"[ -n \"$__icebath_fns\" ] && declare -f $__icebath_fns >> " + snapTmp + " 2>/dev/null || true\n" +
		"alias -p >> " + snapTmp + "\n" +
		"echo 'shopt -s expand_aliases' >> " + snapTmp + "\n" +
		"echo 'set +e' >> " + snapTmp + "\n" +
		"echo 'set +u' >> " + snapTmp + "\n" +
		"mv -f " + snapTmp + " " + p.snapshot + " || rm -f " + snapTmp + "\n" +
		"builtin cd -- " + p.cwd + " 2>/dev/null || true\n" +
		cwdPrintf(p.marker) + "\n"
}

// Init captures the login shell snapshot, falling back to per-command login or non-login shells on failure.
func (s *Shell) Init(ctx context.Context) {
	err := func() error {
		p, err := s.runner.Run(ctx, bootstrapScript(s.paths(s.Cwd()), s.scoped()), true, s.opts.SnapshotTimeout, nil)
		if err != nil {
			return err
		}
		result := s.wait(ctx, p, wait{timeout: s.opts.SnapshotTimeout})
		if result.Code != 0 {
			return fmt.Errorf("snapshot bootstrap failed with exit code %d", result.Code)
		}
		s.mu.Lock()
		s.ready = true
		s.mu.Unlock()
		s.observe(result)
		return nil
	}()
	if err == nil {
		log.Info().Msgf("Session snapshot created (session=%s, cwd=%s)", s.id, s.Cwd())
		return
	}
	nonlogin, detail := s.probeNonlogin(ctx, err.Error())
	s.mu.Lock()
	s.ready, s.nonlogin = false, nonlogin
	s.mu.Unlock()
	if nonlogin {
		log.Warn().Msgf("init_session failed (session=%s): %s. Login bash is unusable, so non-login bash -c runs each command", s.id, err)
	} else {
		log.Warn().Msgf("init_session failed (session=%s): %s. bash -l runs each command instead", s.id, detail)
	}
}

// probeNonlogin tests whether non-login bash succeeds when login bash fails.
func (s *Shell) probeNonlogin(ctx context.Context, detail string) (bool, string) {
	timeout := min(s.opts.SnapshotTimeout, 15*time.Second)
	p, err := s.runner.Run(ctx, "true", false, timeout, nil)
	if err != nil {
		return false, detail + ", non-login probe: " + err.Error()
	}
	result := s.wait(ctx, p, wait{timeout: timeout})
	if result.Code != 0 {
		if text := strings.TrimSpace(result.Output); text != "" {
			detail = text
		}
	}
	return result.Code == 0, detail
}

// commandVars generates sorted export and unset statements for per-command environment variables.
func commandVars(vars map[string]string) []string {
	var set, unset []string
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		switch {
		case !envName.MatchString(name):
		case vars[name] == "":
			unset = append(unset, name)
		default:
			set = append(set, name+"="+strs.Quote(vars[name]))
		}
	}
	var lines []string
	if len(unset) > 0 {
		lines = append(lines, "unset "+strings.Join(unset, " ")+" 2>/dev/null || true")
	}
	if len(set) > 0 {
		lines = append(lines, "export "+strings.Join(set, " "))
	}
	return lines
}

// wrap builds the wrapper script that sources the session snapshot, applies command variables, runs the command, updates the snapshot, and emits markers.
func (s *Shell) wrap(command, cwd, session string, vars map[string]string) string {
	s.mu.Lock()
	ready := s.ready
	s.mu.Unlock()
	p := s.pathsOf(cwd, session)
	escaped := strings.ReplaceAll(command, "'", `'\''`)
	capture := capturesPipeline(command)
	forwarded := s.scoped()
	save, restore := keepForwarded(forwarded)
	parts := save
	if ready {
		if p.snapshot != p.base {
			parts = append(parts, "[ -f "+p.snapshot+" ] || cp -f "+p.base+" "+p.snapshot+" 2>/dev/null || true")
		}
		parts = append(parts, "source "+p.snapshot+" >/dev/null 2>&1 || true")
	}
	parts = append(parts, restore...)
	parts = append(parts, commandVars(vars)...)
	parts = append(parts,
		`export AI_AGENT="${AI_AGENT:-icebath}" ICEBATH_AGENT="${ICEBATH_AGENT:-true}"`,
		`export GIT_PAGER="${GIT_PAGER:-cat}" PAGER="${PAGER:-cat}"`,
		"builtin cd -- "+p.cwd+" || exit 126")
	if capture {
		parts = append(parts, "eval '"+escaped+"\n\n__icebath_rc=$? __icebath_ps=(\"${PIPESTATUS[@]}\"); (exit $__icebath_rc) && :'")
	} else {
		parts = append(parts, "eval '"+escaped+"'")
	}
	parts = append(parts, "__icebath_ec=$?", "umask 077")
	if ready && s.opts.Persist {
		parts = append(parts, "__icebath_snap_tmp=$(mktemp "+p.template+") && { "+exportDump(snapTmp, forwarded)+" && mv -f "+snapTmp+" "+p.snapshot+"; } "+
			"2>/dev/null || rm -f "+snapTmp+" 2>/dev/null || true")
	}
	if capture {
		parts = append(parts, fmt.Sprintf(`printf '\n%s%%s%s\n' "${__icebath_ps[*]-}"`, s.pipeMarker, s.pipeMarker))
	}
	return strings.Join(append(parts, cwdPrintf(p.marker), "exit $__icebath_ec"), "\n")
}

// capturesPipeline reports whether PIPESTATUS tracking can be wrapped safely around command.
func capturesPipeline(command string) bool {
	return !strings.Contains(command, "<<") && !strings.HasSuffix(command, "\\")
}

// controlLine extracts a control marker value from raw captured lines or falls back to output.
func controlLine(result *Result, marker string) (string, string, bool) {
	if value, ok := result.controls[marker]; ok {
		if value == nil {
			return "", result.Output, true
		}
		return *value, result.Output, true
	}
	return cutMarker(result.Output, marker)
}

// cutMarker extracts the payload between the last complete marker pair and removes that line from output.
func cutMarker(output, marker string) (string, string, bool) {
	last := strings.LastIndex(output, marker)
	if last == -1 {
		return "", "", false
	}
	start := max(last-4096, 0)
	first := strings.LastIndex(output[start:last], marker)
	if first == -1 {
		return "", "", false
	}
	first += start
	payload := strings.TrimSpace(output[first+len(marker) : last])
	lineStart := strings.LastIndex(output[:first], "\n")
	if lineStart == -1 {
		lineStart = first
	}
	lineEnd := len(output)
	if i := strings.Index(output[last+len(marker):], "\n"); i >= 0 {
		lineEnd = last + len(marker) + i + 1
	}
	return payload, output[:lineStart] + output[lineEnd:], true
}

// observe parses pipeline exit statuses and updates the working directory from control markers.
func (s *Shell) observe(result *Result) {
	if statuses, cleaned, ok := controlLine(result, s.pipeMarker); ok {
		result.Output = cleaned
		var codes []int
		valid := true
		for _, field := range strings.Fields(statuses) {
			code, err := strconv.Atoi(field)
			if err != nil {
				valid = false
				break
			}
			codes = append(codes, code)
		}
		if valid {
			result.Pipeline = codes
		}
	}
	cwd, cleaned, ok := controlLine(result, s.cwdMarker)
	if !ok {
		return
	}
	result.Output = cleaned
	if cwd == "" {
		return
	}
	previous := s.Cwd()
	if o, ok := s.runner.(Observer); ok {
		kept, ok := o.Observe(previous, cwd)
		if !ok {
			return
		}
		cwd = kept
	}
	s.SetCwd(cwd)
	result.Cwd = cwd
}

// embedStdin wraps command so stdin is supplied via a heredoc without an extra trailing newline.
func embedStdin(command, stdin string) string {
	delimiter := "ICEBATH_STDIN_" + strs.Random(6)
	return "{\n" + command + "\n} << '" + delimiter + "' < <(IFS= read -r -d '' s || :; printf '%s' \"${s%?}\")\n" + stdin + "\n" + delimiter
}

// wait configures process completion and output polling.
type wait struct {
	timeout time.Duration
	output  *collector
	yield   func() bool
	handoff func(Proc, string, string) *Result
}

// wait monitors a running process, handles interrupts, timeouts, and background handoff, and runs Finisher on completion.
func (s *Shell) wait(ctx context.Context, p Proc, w wait) *Result {
	result := s.await(ctx, p, w)
	if f, ok := s.runner.(Finisher); ok && result.Yielded == "" {
		f.Finish(p)
	}
	return result
}

func (s *Shell) await(ctx context.Context, p Proc, w wait) *Result {
	if w.timeout <= 0 {
		w.timeout = 120 * time.Second
	}
	output := w.output
	if output == nil {
		output = newCollector(0, "", "", nil, nil)
	}
	var stop *atomic.Bool
	if w.handoff != nil {
		stop = new(atomic.Bool)
	}
	d := startDrain(p, output, stop)
	deadline := time.Now().Add(w.timeout)
	pause := 5 * time.Millisecond
	for {
		if code, exited := p.Poll(); exited {
			d.join(2 * time.Second)
			if out := p.Output(); out != nil {
				out.Close()
			}
			stdinErr := ""
			if h, ok := p.(*HostProc); ok {
				stdinErr = h.joinStdin(5 * time.Second)
			}
			rendered := output.render("", true)
			result := output.result(rendered, code)
			if stdinErr != "" {
				result.StdinError = stdinErr
				result.Output = rendered + "\n[stdin write failed: " + stdinErr + "]"
			}
			return result
		}
		if ctx.Err() != nil {
			s.runner.Kill(p)
			d.join(2 * time.Second)
			result := output.result(output.render("\n[Command interrupted]", true), 130)
			result.Interrupted = true
			return result
		}
		if w.handoff != nil && w.yield != nil && w.yield() {
			stop.Store(true)
			d.join(time.Second)
			if handed := handoff(w.handoff, p, output.render("", false), output.held()); handed != nil {
				output.closeSpill()
				return handed
			}
			stop.Store(false)
			d = startDrain(p, output, stop)
		}
		if time.Now().After(deadline) {
			s.runner.Kill(p)
			d.join(2 * time.Second)
			rendered := output.render(fmt.Sprintf("\n[Command timed out after %ds]", int(w.timeout.Seconds())), true)
			if output.count() == 0 {
				rendered = strings.TrimLeft(rendered, " \t\n\r")
			}
			result := output.result(rendered, 124)
			result.TimedOut = true
			return result
		}
		time.Sleep(pause)
		pause = min(time.Duration(float64(pause)*1.5), 200*time.Millisecond)
	}
}

// handoff invokes the background handoff callback while recovering from panics.
func handoff(h func(Proc, string, string) *Result, p Proc, soFar, held string) (handed *Result) {
	defer func() {
		if r := recover(); r != nil {
			log.Warn().Str("panic", fmt.Sprint(r)).Msg("yield-to-background handoff failed, so the wait continues")
			handed = nil
		}
	}()
	return h(p, soFar, held)
}

// Execute prepares the runner, executes command through the wrapper script, and returns the result.
func (s *Shell) Execute(ctx context.Context, command string, opts Exec) (*Result, error) {
	if p, ok := s.runner.(Preparer); ok {
		if err := p.Prepare(ctx); err != nil {
			return nil, err
		}
	}
	if !opts.Raw {
		command = RewriteCompoundBackground(command)
	}
	timeout := cmpDuration(opts.Timeout, s.opts.Timeout)
	cwd := opts.Cwd
	if cwd == "" {
		cwd = s.Cwd()
	}
	stdin := opts.Stdin
	if stdin != nil && *stdin != "" && s.opts.Heredoc {
		command, stdin = embedStdin(command, *stdin), nil
	}
	script := s.wrap(command, cwd, opts.Session, opts.Env)
	// Trailing wrapper markers buffered raw by the collector so they can be stripped at the end.
	markers := []string{s.cwdMarker}
	if capturesPipeline(command) {
		markers = []string{s.pipeMarker, s.cwdMarker}
	}
	s.mu.Lock()
	login := !s.ready && !s.nonlogin
	s.mu.Unlock()

	var mu sync.Mutex
	var spawned Proc
	var output *collector
	run := func() (*Result, error) {
		if !s.terminal.enter() {
			return &Result{Output: "[host is exiting: command not started]", Code: 130}, nil
		}
		p, err := s.runner.Run(ctx, script, login, timeout, stdin)
		fenced := s.terminal.leave(s.runner, p)
		if err != nil {
			return nil, err
		}
		defer s.terminal.forget(p)
		collected := newCollector(opts.Limit, opts.Spill, opts.Profile, markers, sudoWatch)
		mu.Lock()
		spawned, output = p, collected
		mu.Unlock()
		if fenced {
			s.runner.ForceKill(p)
		}
		return s.wait(ctx, p, wait{timeout: timeout, output: collected, yield: opts.Yield, handoff: opts.Handoff}), nil
	}
	type outcome struct {
		result *Result
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := run()
		done <- outcome{result, err}
	}()
	var result *Result
	select {
	case out := <-done:
		if out.err != nil {
			return nil, out.err
		}
		result = out.result
	case <-time.After(timeout + backstopGrace):
		mu.Lock()
		p, collected := spawned, output
		mu.Unlock()
		if p != nil {
			s.killWedged(p)
		}
		suffix := fmt.Sprintf("\n[Command timed out after %ds]", int(timeout.Seconds()))
		if collected != nil {
			result = collected.result(strings.TrimLeft(collected.render(suffix, true), "\n"), 124)
		} else {
			result = &Result{Output: strings.TrimLeft(suffix, " \t\n\r"), Code: 124}
		}
		result.TimedOut = true
	}
	s.observe(result)
	s.mu.Lock()
	if s.recreated {
		s.recreated, result.Recreated = false, true
	}
	s.mu.Unlock()
	if result.Pid == 0 {
		mu.Lock()
		if spawned != nil {
			result.Pid = spawned.Pid()
		}
		mu.Unlock()
	}
	return result, nil
}

func cmpDuration(a, b time.Duration) time.Duration {
	if a > 0 {
		return a
	}
	return b
}

// killWedged terminates a timed-out process and its host process tree.
func (s *Shell) killWedged(p Proc) {
	func() {
		defer func() {
			if r := recover(); r != nil {
				log.Debug().Str("panic", fmt.Sprint(r)).Msg("terminal wait-bound kill_process failed")
			}
		}()
		s.runner.Kill(p)
	}()
	if h, ok := p.(*HostProc); ok && h.Pid() > 0 {
		h.KillTree()
	}
}

// SudoWithoutPassword probes whether sudo -n succeeds inside the environment.
func (s *Shell) SudoWithoutPassword(ctx context.Context) bool {
	if !s.opts.SudoProbe {
		return false
	}
	p, err := s.runner.Run(ctx, "sudo -n true", false, sudoProbeTimeout, nil)
	if err != nil {
		return false
	}
	return s.wait(ctx, p, wait{timeout: sudoProbeTimeout}).Code == 0
}

// FetchFile copies a regular file up to max bytes from the environment via base64.
func (s *Shell) FetchFile(ctx context.Context, remote, local string, max int) error {
	marker := "__ICEBATH_FETCH_" + strs.Random(6) + "__"
	quoted := strs.Quote(remote)
	command := fmt.Sprintf("[ -f %s ] && echo %s && head -c %d < %s | base64 && echo %s", quoted, marker, max+1, quoted, marker)
	result, err := s.Execute(ctx, command, Exec{Timeout: fetchTimeout, Raw: true})
	if err != nil {
		return err
	}
	first, last := strings.Index(result.Output, marker), strings.LastIndex(result.Output, marker)
	if result.Code != 0 || first == -1 || last <= first {
		return &FetchError{Reason: fmt.Sprintf("could not read %q in the sandbox (missing, not a regular file, or unreadable)", remote)}
	}
	data, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(result.Output[first+len(marker):last]), ""))
	if err != nil {
		return &FetchError{Reason: fmt.Sprintf("transfer for %q was corrupted in transit: %v", remote, err)}
	}
	if len(data) > max {
		return &FetchError{Reason: fmt.Sprintf("%q exceeds the %d MB delivery limit", remote, max/(1024*1024))}
	}
	return os.WriteFile(local, data, 0o600)
}

// FetchRealpath resolves remote via readlink -f inside the environment, or returns "" on failure.
func (s *Shell) FetchRealpath(ctx context.Context, remote string) string {
	result, err := s.Execute(ctx, "readlink -f "+strs.Quote(remote)+" 2>/dev/null", Exec{Raw: true})
	if err != nil || result.Code != 0 {
		return ""
	}
	lines := strings.Split(result.Output, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); strings.HasPrefix(line, "/") {
			return line
		}
	}
	return ""
}
