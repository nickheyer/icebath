package terminal

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"os"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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

// FileRunner is a Runner that can hand open files to the shell it starts as descriptors 3 and up. A shell whose runner can do this on a
// system with inheritable descriptors keeps secret exports out of its snapshot file and carries them between commands in memory.
type FileRunner interface {
	RunFiles(ctx context.Context, script string, login bool, timeout time.Duration, stdin *string, files []*os.File) (Proc, error)
}

// Admitter is a Runner whose computer has to allow a command before it starts, such as one that asks its owner. Execute settles that
// before the command's timer starts, because a person may take longer to answer than the command may run. A non-nil result stands for
// the command, which never starts.
type Admitter interface {
	Admit(ctx context.Context) *Result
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

// CwdChooser picks a usable working directory on this computer before the wrapper is built, returning the directory and whether it
// differs from cwd because cwd is gone or not enterable.
type CwdChooser interface {
	Usable(cwd string) (string, bool)
}

// Enterable reports where a command asked to start in cwd can start on this computer, and whether that differs from cwd because cwd is
// gone or cannot be entered. checked is false for an environment that cannot check a directory before its command starts.
func (s *Shell) Enterable(cwd string) (usable string, moved, checked bool) {
	chooser, ok := s.runner.(CwdChooser)
	if !ok {
		return cwd, false, false
	}
	usable, moved = chooser.Usable(cwd)
	return usable, moved, true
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
	// AskpassChecked hands the sudo password through an askpass helper without a separate capability probe, relying on the checks the
	// askpass prologue makes inside each command (backends whose probe would have to be cancelled by stopping the sandbox).
	AskpassChecked bool
	// Foreign marks a shell whose commands run on another person's computer, such as the user's own computer through their app: no
	// variable this machine supplies, neither a caller's per-command variables nor those a registrant resolves for the session, is
	// exported into its scripts.
	Foreign bool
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
	// Parent session per delegated session, whose shell state a session without its own snapshot starts from.
	parents map[string]string
	// Marker the wrapper prints after its cd fell back from a missing working directory.
	fallbackMarker string
	// Profile configuration, for the secret names the snapshot dump keeps off disk.
	config *config.Config
	// Secret exports carried between commands in memory, or nil when the runner cannot hand the shell a channel.
	handoff *secretHandoff
	// Cached answer of the sudo askpass capability probe.
	askpass struct {
		once sync.Once
		ok   bool
	}
	// Long-lived processes started in this environment, by name.
	procs processTable
}

// processes returns the environment's long-lived process table, wired to stop services through this shell.
func (s *Shell) processes() *processTable {
	s.procs.mu.Lock()
	if s.procs.run == nil {
		s.procs.run = func(ctx context.Context, command string) error {
			result, err := s.Execute(ctx, command, Exec{Timeout: 10 * time.Second, Raw: true})
			if err == nil && result.Code != 0 {
				err = fmt.Errorf("stop command exited with code %d", result.Code)
			}
			return err
		}
		if s.terminal != nil {
			s.procs.supervisor = s.terminal.Supervisor
		}
	}
	s.procs.mu.Unlock()
	return &s.procs
}

// NewShell creates a Shell backed by runner and initializes snapshot and marker paths.
func NewShell(spec *Spec, runner Runner, opts ShellOptions) *Shell {
	if opts.SnapshotTimeout <= 0 {
		opts.SnapshotTimeout = 30 * time.Second
	}
	// An environment on another person's computer makes its shell foreign whatever its backend asked for.
	opts.Foreign = opts.Foreign || spec.Foreign
	s := &Shell{runner: runner, terminal: spec.Terminal, opts: opts, cwd: opts.Cwd, id: strs.Random(6), session: spec.Session, config: spec.Config}
	if _, ok := runner.(FileRunner); ok && runtime.GOOS != "windows" {
		s.handoff = &secretHandoff{}
	}
	temp := strings.TrimRight(s.TempDir(), "/")
	s.snapshot = temp + "/icebath-snap-" + s.id + ".sh"
	s.cwdFile = temp + "/icebath-cwd-" + s.id + ".txt"
	s.cwdMarker = "__ICEBATH_CWD_" + s.id + "__"
	s.fallbackMarker = "__ICEBATH_CWDFB_" + s.id + "__"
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

// Cleanup stops every long-lived process the environment started, then removes its resources.
func (s *Shell) Cleanup(force bool) error {
	s.processes().stopAll(context.Background())
	return s.runner.Cleanup(force)
}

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
	cwd, snapshot, template, marker string
	// Quoted snapshots of the session's delegation ancestors and the environment's own, read in order while the session has none.
	seeds []string
}

// pathsOf returns wrapper paths scoped to the given session.
func (s *Shell) pathsOf(cwd, session string) scriptPaths {
	chain := s.chainOf(session)
	p := scriptPaths{cwd: s.quoteCwd(cwd), snapshot: s.quotePath(chain[0]), template: s.quotePath(chain[0] + snapTemplate), marker: s.cwdMarker}
	for _, seed := range chain[1:] {
		p.seeds = append(p.seeds, s.quotePath(seed))
	}
	return p
}

// mktemp template suffix for atomic snapshot updates.
const snapTemplate = ".tmp.XXXXXXXXXX"

// snapshotOf returns the snapshot path for session, using a per-session copy when running in another session's sandbox.
func (s *Shell) snapshotOf(session string) string {
	if session == "" || session == s.session {
		return s.snapshot
	}
	sum := sha256.Sum256([]byte(session))
	return strings.TrimSuffix(s.snapshot, ".sh") + "-" + hex.EncodeToString(sum[:6]) + ".sh"
}

// chainOf returns the snapshots a command of session reads, in source order: its own (the one it writes), then its delegation
// ancestors', then the environment's own. One environment serves a parent and its delegated children, so a child's export never becomes
// the parent's shell state, while a child without its own snapshot yet starts from its parent's.
func (s *Shell) chainOf(session string) []string {
	chain := []string{s.snapshotOf(session)}
	s.mu.Lock()
	seen := map[string]bool{session: true}
	for parent, ok := s.parents[session]; ok && !seen[parent]; parent, ok = s.parents[parent] {
		seen[parent] = true
		if path := s.snapshotOf(parent); !slices.Contains(chain, path) {
			chain = append(chain, path)
		}
	}
	s.mu.Unlock()
	if !slices.Contains(chain, s.snapshot) {
		chain = append(chain, s.snapshot)
	}
	return chain
}

// Seed makes session start from parent's shell state: until session writes its own snapshot, its commands read the first existing
// snapshot along its delegation chain.
func (s *Shell) Seed(_ context.Context, session, parent string) {
	if session == "" || parent == "" || session == parent {
		return
	}
	s.mu.Lock()
	if s.parents == nil {
		s.parents = map[string]string{}
	}
	s.parents[session] = parent
	s.mu.Unlock()
}

// Most bytes of a snapshot Carried reads, and how long it waits for a backend to print one.
const (
	snapshotRead    = 4 << 20
	snapshotTimeout = 10 * time.Second
)

// Carried returns the saved shell state text sourced before session's next command: the first existing snapshot along the session's
// delegation chain (export -p output plus login functions and aliases), followed by in-memory secret export declarations for local shells.
// Guards read this state alongside each command so prior variables, functions, and aliases carry the same meaning as in the shell.
// Returns "" when no snapshot exists yet. Unreadable or oversized snapshots return an error so commands never run with uninspected state.
func (s *Shell) Carried(ctx context.Context, session string) (string, error) {
	s.mu.Lock()
	ready := s.ready
	s.mu.Unlock()
	if !ready {
		return "", nil
	}
	chain := s.chainOf(session)
	if s.handoff == nil {
		return s.printedSnapshot(ctx, chain)
	}
	// Local shell snapshots live on disk with in-memory secrets matched by generation header, opening the first readable snapshot like openSource.
	for _, path := range chain {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		generation := fileGeneration(f)
		data, err := io.ReadAll(io.LimitReader(f, snapshotRead+1))
		f.Close()
		switch {
		case err != nil:
			return "", fmt.Errorf("could not read saved shell state (%w)", err)
		case len(data) > snapshotRead:
			return "", fmt.Errorf("saved shell state exceeds the %d-byte inspection limit", snapshotRead)
		}
		var text strings.Builder
		text.Write(data)
		s.handoff.mu.Lock()
		if kept := s.handoff.paths[path]; kept != nil && generation != "" {
			for _, d := range kept.by[generation] {
				text.WriteString("\n" + d.decl)
			}
		}
		s.handoff.mu.Unlock()
		return text.String(), nil
	}
	return "", nil
}

// Carried returns the shell state text env restores before a command of session (see Shell.Carried), or "" for an environment that
// restores none.
func Carried(ctx context.Context, env Environment, session string) (string, error) {
	if shell, ok := env.(interface {
		Carried(ctx context.Context, session string) (string, error)
	}); ok {
		return shell.Carried(ctx, session)
	}
	return "", nil
}

// snapshotMarker is the line printedSnapshot prints before the snapshot it found.
func (s *Shell) snapshotMarker() string {
	return "__ICEBATH_SNAPSHOT_" + s.id + "__"
}

// printedSnapshot returns the first snapshot along chain that exists, printed through the runner without the wrapper a command gets, so
// reading it sources and rewrites nothing, or "" when none exists. A computer that has to allow a command first allows the read as it
// would the command. A backend that cannot print it, one that does not allow it, and one larger than the guard reads, are errors.
func (s *Shell) printedSnapshot(ctx context.Context, chain []string) (string, error) {
	if a, ok := s.runner.(Admitter); ok {
		if refused := a.Admit(ctx); refused != nil {
			return "", fmt.Errorf("the target host denied reading the session's saved shell state (%s)",
				strings.TrimSpace(refused.Output))
		}
	}
	quoted := make([]string, len(chain))
	for i, path := range chain {
		quoted[i] = s.quotePath(path)
	}
	script := "for __icebath_s in " + strings.Join(quoted, " ") + `; do if [ -f "$__icebath_s" ]; then printf '%s\n' ` + s.snapshotMarker() +
		`; head -c ` + strconv.Itoa(snapshotRead+1) + ` < "$__icebath_s" || exit 1; break; fi; done`
	p, err := s.runner.Run(ctx, script, false, snapshotTimeout, nil)
	if err != nil {
		return "", fmt.Errorf("could not read saved shell state (%w)", err)
	}
	result := s.wait(ctx, p, wait{timeout: snapshotTimeout})
	if result.Code != 0 {
		return "", fmt.Errorf("could not read saved shell state (exit code %d)", result.Code)
	}
	_, text, found := strings.Cut(result.Output, s.snapshotMarker()+"\n")
	switch {
	case !found:
		return "", nil
	case len(text) > snapshotRead:
		return "", fmt.Errorf("saved shell state exceeds the %d-byte inspection limit", snapshotRead)
	}
	return text, nil
}

// Shell variable holding the temporary snapshot path from mktemp.
const snapTmp = `"$__icebath_snap_tmp"`

// exportDump writes export -p while excluding icebath internal and backend-forwarded variables. The variables are unset in a subshell
// before export -p, because a line-based filter cannot remove a multi-line declaration. Shell option mirrors are read-only, so sourcing
// them fails and an inherited errexit then ends every later command; they stay out. With a secret plan the secret exports leave through
// the channel instead of the file. The redirect is >| so a session with noclobber still replaces the mktemp file.
func exportDump(path string, forwarded []string, plan secretPlan) string {
	extra := ""
	if len(forwarded) > 0 {
		extra = " " + strs.Quote(forwarded...)
	}
	handoff := ""
	if plan.generation != "" {
		handoff = handoffSnippet(plan.names, plan.generation)
	}
	return "{ ( unset ${!ICEBATH_SESSION_*} ${!ICEBATH_CRON_AUTO_DELIVER_*} AI_AGENT ICEBATH_AGENT ICEBATH_DELEGATED_CHILD_CONTEXT " +
		"ICEBATH_CRON_SESSION ${!ICEBATH_RPC_*} ICEBATH_KERNEL_DIR ICEBATH_UI_SESSION_ID " + LineageEnv + extra + " 2>/dev/null; " +
		"builtin export -n SHELLOPTS BASHOPTS 2>/dev/null; " + handoff + "export -p; ) || true; } >| " + path
}

// scoped returns the sorted list of backend-forwarded variable names.
func (s *Shell) scoped() []string {
	var names []string
	if s.opts.Forwarded != nil {
		names = s.opts.Forwarded()
	}
	if s.terminal != nil && !s.opts.Foreign {
		// Per-session variables are resolved for each command, never baked into the shared snapshot. A foreign shell never gets them.
		names = append(names, s.terminal.SessionNames(s.config)...)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	named := envName()
	for _, name := range names {
		if named.MatchString(name) {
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

// cdWithFallback returns the wrapper's cd. Without a fallback marker a missing directory is refused with exit 126. With one, a working
// directory removed inside the sandbox walks up to the nearest existing ancestor, then $HOME, then /, and prints where it landed so the
// result reports the fallback.
func cdWithFallback(cwd, marker string) string {
	if marker == "" {
		return "builtin cd -- " + cwd + " || exit 126"
	}
	return "builtin cd -- " + cwd + " 2>/dev/null || { __icebath_d=" + cwd + "\n" +
		`while [ -n "$__icebath_d" ] && ! builtin cd -- "$__icebath_d" 2>/dev/null; do` + "\n" +
		`  case $__icebath_d in /*/*|[!/]*/*) __icebath_d=${__icebath_d%/*};; /?*) __icebath_d=/;; *) __icebath_d=;; esac` + "\n" +
		"done\n" +
		`[ -n "$__icebath_d" ] || builtin cd -- "$HOME" 2>/dev/null || builtin cd / || exit 126` + "\n" +
		fmt.Sprintf(`printf '\n%s%%s%s\n' "$(pwd -P)"; }`, marker, marker)
}

// bootstrapScript generates the login shell script that captures exports, functions, and aliases atomically.
func bootstrapScript(p scriptPaths, forwarded []string, plan secretPlan) string {
	return "umask 077\n" +
		"__icebath_snap_tmp=$(mktemp " + p.template + ") || exit 1\n" +
		exportDump(snapTmp, forwarded, plan) + "\n" +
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

// secretNames returns the names the dump keeps off disk besides the credential-shaped ones: the profile's .env names, the names a
// secret store or an administrator supplies, the managed names, and every name a dump of this environment ever handed off. A false
// positive costs nothing, since the export still reaches the next command through the channel.
func (s *Shell) secretNames() []string {
	names := map[string]bool{}
	if s.config != nil {
		for name := range s.config.Dotenv() {
			names[name] = true
		}
		for name := range s.config.Environ() {
			if s.config.EnvOrigin(name) != "" {
				names[name] = true
			}
		}
		if s.terminal != nil {
			for name := range s.terminal.secrets(s.config).names {
				names[name] = true
			}
		}
	}
	for _, name := range s.handoff.names() {
		names[name] = true
	}
	out := make([]string, 0, len(names))
	named := envName()
	for name := range names {
		if named.MatchString(name) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// spawn starts script through the runner, handing a secret-channel shell its descriptors: the channel the dump writes to, and when the
// script restores secrets, the snapshot opened for it and the pipe of its declarations. The returned function waits for the dump's
// declarations once the command ended.
func (s *Shell) spawn(ctx context.Context, script string, login bool, timeout time.Duration, stdin *string, plan secretPlan, write string,
	chain []string) (Proc, func(), error) {
	if plan.generation == "" {
		p, err := s.runner.Run(ctx, script, login, timeout, stdin)
		return p, func() {}, err
	}
	channel, done, err := s.handoff.startReader(write, plan.generation)
	if err != nil {
		return nil, nil, err
	}
	files := []*os.File{channel}
	if plan.restore {
		skip := map[string]bool{}
		for _, name := range s.scoped() {
			skip[name] = true
		}
		src, restore, err := s.handoff.openSource(chain, skip)
		if err != nil {
			channel.Close()
			return nil, nil, err
		}
		files = append(files, src, restore)
	}
	p, err := s.runner.(FileRunner).RunFiles(ctx, script, login, timeout, stdin, files)
	// The child holds its own copies; the reader sees EOF once the child and everything it started are gone.
	for _, f := range files {
		f.Close()
	}
	if err != nil {
		return nil, nil, err
	}
	return p, func() { joinHandoff(done) }, nil
}

// Init captures the login shell snapshot, falling back to per-command login or non-login shells on failure.
func (s *Shell) Init(ctx context.Context) {
	err := func() error {
		plan := secretPlan{}
		if s.handoff != nil {
			plan = secretPlan{generation: newGeneration(), names: s.secretNames()}
		}
		paths := s.pathsOf(s.Cwd(), "")
		p, joined, err := s.spawn(ctx, bootstrapScript(paths, s.scoped(), plan), true, s.opts.SnapshotTimeout, nil, plan, s.snapshot, nil)
		if err != nil {
			return err
		}
		result := s.wait(ctx, p, wait{timeout: s.opts.SnapshotTimeout})
		joined()
		if result.Code != 0 {
			return fmt.Errorf("snapshot bootstrap failed with exit code %d", result.Code)
		}
		s.mu.Lock()
		s.ready = true
		s.mu.Unlock()
		s.observe(result, true)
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
	named := envName()
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		switch {
		case !named.MatchString(name):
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

// wrap builds the wrapper script that sources the session snapshot, applies command variables, runs the command, updates the snapshot,
// and emits markers. With fallback the cd walks up from a missing working directory instead of refusing it.
func (s *Shell) wrap(command, cwd, session string, vars map[string]string, fallback bool, plan secretPlan) string {
	s.mu.Lock()
	ready := s.ready
	s.mu.Unlock()
	p := s.pathsOf(cwd, session)
	escaped := strings.ReplaceAll(command, "'", `'\''`)
	capture := capturesPipeline(command)
	forwarded := s.scoped()
	save, restore := keepForwarded(forwarded)
	parts := save
	switch {
	case ready && plan.restore:
		parts = append(parts, "source /dev/fd/"+sourceFd+" >/dev/null 2>&1 || true", restoreLines())
	case ready && len(p.seeds) > 0:
		parts = append(parts, "for __icebath_s in "+p.snapshot+" "+strings.Join(p.seeds, " ")+"; do "+
			`if [ -f "$__icebath_s" ]; then source "$__icebath_s" >/dev/null 2>&1 || true; break; fi; done`)
	case ready:
		parts = append(parts, "source "+p.snapshot+" >/dev/null 2>&1 || true")
	}
	parts = append(parts, restore...)
	parts = append(parts, commandVars(vars)...)
	marker := ""
	if fallback {
		marker = s.fallbackMarker
	}
	parts = append(parts,
		`export AI_AGENT="${AI_AGENT:-icebath}" ICEBATH_AGENT="${ICEBATH_AGENT:-true}"`,
		`export GIT_PAGER="${GIT_PAGER:-cat}" PAGER="${PAGER:-cat}"`,
		cdWithFallback(p.cwd, marker))
	run := "eval '" + escaped + "'"
	if capture {
		run = "eval '" + escaped + "\n\n__icebath_rc=$? __icebath_ps=(\"${PIPESTATUS[@]}\"); (exit $__icebath_rc) && :'"
	}
	// The channel descriptors are closed for the user's command, so nothing it starts in the background holds them open.
	if plan.generation != "" {
		run += " " + secretFd + ">&-"
		if plan.restore {
			run += " " + sourceFd + "<&- " + restoreFd + "<&-"
		}
	}
	parts = append(parts, run, "__icebath_ec=$?", "umask 077")
	if ready && s.opts.Persist {
		parts = append(parts, "__icebath_snap_tmp=$(mktemp "+p.template+") && { "+exportDump(snapTmp, forwarded, plan)+" && mv -f "+snapTmp+" "+
			p.snapshot+"; } 2>/dev/null || rm -f "+snapTmp+" 2>/dev/null || true")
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
	// Verbatim: a directory name may end in a space.
	payload := output[first+len(marker) : last]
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

// observe parses pipeline exit statuses and the working directory from control markers. Only a command that may move the session
// publishes the directory to the shell: the environment is shared, so housekeeping run from / (a background poller) or a one-off
// workdir never moves the session, even briefly.
func (s *Shell) observe(result *Result, move bool) {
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
	if move {
		s.SetCwd(cwd)
	}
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
	d := draining(p, output)
	trace := newWaitTrace(ctx, p, w.timeout)
	trace.enter()
	deadline := time.NewTimer(w.timeout)
	defer deadline.Stop()
	// A process that signals its exit on a channel is waited on directly; the wake timer then only serves yield checks and the trace
	// heartbeat. Any other process is polled on a schedule that starts fast and backs off toward 200 ms.
	var exited <-chan struct{}
	if doner, ok := p.(interface{ Done() <-chan struct{} }); ok {
		exited = doner.Done()
	}
	yielding := w.handoff != nil && w.yield != nil
	pause := 2 * time.Millisecond
	if exited != nil && !yielding {
		pause = waitHeartbeat
	}
	wake := time.NewTimer(pause)
	defer wake.Stop()
	for {
		if code, done := p.Poll(); done {
			d.join(2 * time.Second)
			if out := p.Output(); out != nil {
				out.Close()
			}
			stdinErr := ""
			if h, ok := p.(*HostProc); ok {
				stdinErr = h.joinStdin(5 * time.Second)
			}
			trace.exited(code)
			rendered := output.render("", true)
			result := output.result(rendered, code)
			if stdinErr != "" {
				result.StdinError = stdinErr
				result.Output = rendered + "\n[stdin write failed: " + stdinErr + "]"
			}
			return result
		}
		select {
		case <-exited:
			// The process ended; the next Poll reports it.
			exited = nil
			continue
		case <-ctx.Done():
			trace.interrupted()
			s.runner.Kill(p)
			d.join(2 * time.Second)
			result := output.result(output.render("\n[Command interrupted]", true), 130)
			result.Interrupted = true
			return result
		case <-deadline.C:
			trace.timedOut()
			s.runner.Kill(p)
			d.join(2 * time.Second)
			rendered := output.render(fmt.Sprintf("\n[Command timed out after %ds]", int(w.timeout.Seconds())), true)
			if output.count() == 0 {
				rendered = strings.TrimLeft(rendered, " \t\n\r")
			}
			result := output.result(rendered, 124)
			result.TimedOut = true
			return result
		case <-wake.C:
		}
		trace.woke()
		if yielding && w.yield() {
			d.stop()
			d.join(time.Second)
			if handed := handoff(w.handoff, p, output.render("", false), output.held()); handed != nil {
				output.closeSpill()
				return handed
			}
			d = draining(p, output)
		}
		if exited == nil || yielding {
			pause = min(time.Duration(float64(pause)*1.5), 200*time.Millisecond)
		}
		wake.Reset(pause)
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
	if a, ok := s.runner.(Admitter); ok {
		if refused := a.Admit(ctx); refused != nil {
			return refused, nil
		}
	}
	if !opts.Raw {
		command = RewriteCompoundBackground(command)
	}
	timeout := cmpDuration(opts.Timeout, s.opts.Timeout)
	command = FillAskpassTimeout(command, timeout)
	cwd := opts.Cwd
	if cwd == "" {
		cwd = s.Cwd()
	}
	moves := opts.CwdFallback || opts.Cwd == "" || opts.Cwd == s.Cwd()
	var fallback *Fallback
	if chooser, ok := s.runner.(CwdChooser); ok && opts.CwdFallback {
		if usable, moved := chooser.Usable(cwd); moved {
			fallback, cwd = &Fallback{Requested: cwd, Used: usable}, usable
		} else {
			cwd = usable
		}
	}
	stdin := opts.Stdin
	if stdin != nil && *stdin != "" && s.opts.Heredoc {
		command, stdin = embedStdin(command, *stdin), nil
	}
	s.mu.Lock()
	login, ready := !s.ready && !s.nonlogin, s.ready
	s.mu.Unlock()
	chain := s.chainOf(opts.Session)
	plan := secretPlan{}
	if s.handoff != nil {
		plan = secretPlan{generation: newGeneration(), names: s.secretNames(), restore: ready}
	}
	switch {
	case s.opts.Foreign:
		// Another person's computer takes the command as written: nothing this machine supplies travels with it.
		opts.Env = nil
	case s.terminal != nil:
		// Variables a registrant resolves for the session as each command starts.
		opts.Env = s.terminal.sessionVars(ctx, s.config, cmp.Or(opts.Session, s.session), opts.Env)
	}
	script := s.wrap(command, cwd, opts.Session, opts.Env, opts.CwdFallback, plan)
	// Trailing wrapper markers buffered raw by the collector so they can be stripped at the end.
	markers := []string{s.cwdMarker}
	if capturesPipeline(command) {
		markers = []string{s.pipeMarker, s.cwdMarker}
	}

	var mu sync.Mutex
	var spawned Proc
	var output *collector
	run := func() (*Result, error) {
		if !s.terminal.enter() {
			return &Result{Output: "[host is exiting: command not started]", Code: 130}, nil
		}
		write := chain[0]
		if login {
			write = s.snapshot
		}
		p, joined, err := s.spawn(ctx, script, login, timeout, stdin, plan, write, chain)
		fenced := s.terminal.leave(s.runner, p)
		if err != nil {
			return nil, err
		}
		defer s.terminal.forget(p)
		collected := newCollector(opts.Limit, opts.Spill, opts.Profile, markers, sudoWatch())
		if opts.CwdFallback {
			collected.leading(s.fallbackMarker)
		}
		mu.Lock()
		spawned, output = p, collected
		mu.Unlock()
		if fenced {
			s.runner.ForceKill(p)
		}
		result := s.wait(ctx, p, wait{timeout: timeout, output: collected, yield: opts.Yield, handoff: opts.Handoff})
		// The next command must see what this one exported.
		joined()
		return result, nil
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
	backstop := time.NewTimer(timeout + backstopGrace)
	defer backstop.Stop()
	var result *Result
	select {
	case out := <-done:
		if out.err != nil {
			return nil, out.err
		}
		result = out.result
	case <-backstop.C:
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
	s.observe(result, moves)
	if opts.CwdFallback {
		used := ""
		mu.Lock()
		if output != nil {
			used = output.fallback()
		}
		mu.Unlock()
		if used == "" {
			// Login-shell noise printed ahead of the wrapper's line kept it out of the leading cut.
			if value, cleaned, ok := cutMarker(result.Output, s.fallbackMarker); ok {
				used, result.Output = value, cleaned
			}
		}
		if used != "" && fallback == nil {
			fallback = &Fallback{Requested: cwd, Used: used}
		}
		result.Fallback = fallback
	}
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

// Head returns up to limit bytes of path in the environment (relative paths resolved from cwd), reading directly through the runner
// without restoring saved shell state so pre-execution script checks never trigger uninspected shell hooks. Synced files are pushed first
// and host admission checks apply. Returns ok=false if the file cannot be read.
func (s *Shell) Head(ctx context.Context, path, cwd string, limit int) (string, bool) {
	if p, ok := s.runner.(Preparer); ok && p.Prepare(ctx) != nil {
		return "", false
	}
	if a, ok := s.runner.(Admitter); ok && a.Admit(ctx) != nil {
		return "", false
	}
	script := "head -c " + strconv.Itoa(limit) + " < " + s.quotePath(path)
	if cwd != "" {
		script = "builtin cd -- " + s.quoteCwd(cwd) + " || exit 126\n" + script
	}
	p, err := s.runner.Run(ctx, script, false, snapshotTimeout, nil)
	if err != nil {
		return "", false
	}
	result := s.wait(ctx, p, wait{timeout: snapshotTimeout})
	if result.Code != 0 {
		return "", false
	}
	return result.Output, true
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
		return &FetchError{Reason: fmt.Sprintf("%q exceeds the %d MB delivery limit", remote, max/(1024*1024)), TooLarge: true}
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
