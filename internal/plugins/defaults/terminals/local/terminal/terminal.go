package terminal

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	localconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/local/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

const windows = runtime.GOOS == "windows"

// Age threshold for pruning unused terminal temp files.
const tempIdle = 24 * time.Hour

type registrant struct {
	// Host terminal environment manager.
	host *terminal.Terminal
	bash *bash
	// Skills registry providing command environment variables.
	skills *skills.Registry
	// Package manager providing bundled tools and Git Bash on Windows.
	packages *packages.Packages
}

func Register(registry *terminal.Registry, skillset *skills.Registry, pm *packages.Packages) {
	registry.Register(registrant{host: registry.Host(), bash: &bash{packages: pm, paths: map[string]string{}}, skills: skillset, packages: pm})
}

func (r registrant) Backends() []terminal.Backend {
	return []terminal.Backend{{
		Name:  "local",
		Title: "This computer",
		About: "Commands run right on this computer",
		Where: "the local machine",
		Check: func(cfg *config.Config) error {
			_, err := r.bash.find(cfg, r.search(cfg))
			return missingBash(err)
		},
		Doctor: r.doctor,
		Create: func(ctx context.Context, spec *terminal.Spec) (terminal.Environment, error) {
			return create(ctx, spec, r.bash, r.skills, r.packages)
		},
	}}
}

// search returns the profile PATH augmented with managed package binaries.
func (r registrant) search(cfg *config.Config) string {
	env := r.host.ChildEnv(cfg, nil)
	if key, ok := terminal.PathKey(env); ok {
		return r.packages.Path(env[key])
	}
	return ""
}

// missingBash wraps a bash lookup error as a MissingError.
func missingBash(err error) error {
	if err != nil {
		return &terminal.MissingError{Reason: err.Error()}
	}
	return nil
}

// doctor checks that Bash is available on the host.
func (r registrant) doctor(cfg *config.Config, _ string, _ bool) ([]terminal.Check, error) {
	path, err := r.bash.find(cfg, r.search(cfg))
	if err != nil {
		fix := "Install Bash so it is on your PATH."
		if windows {
			fix = "Install Git with /programs install git, or install Git for Windows."
		}
		return []terminal.Check{{Label: "Bash", State: "Not found", Detail: "Bash is missing, which icebath requires to run commands.",
			Fix: fix}}, missingBash(err)
	}
	return []terminal.Check{{OK: true, Label: "Bash", State: "Found", Detail: "Commands run with " + path + "."}}, nil
}

// bash caches the resolved Bash executable path.
type bash struct {
	mu sync.Mutex
	// Resolved Bash paths keyed by override and PATH.
	paths    map[string]string
	packages *packages.Packages
}

// find locates and caches the Bash executable for the configured PATH.
func (b *bash) find(cfg *config.Config, path string) (string, error) {
	override := strings.TrimSpace(cfg.Getenv(packages.GitBashEnv))
	key := override + "\x00" + path
	b.mu.Lock()
	defer b.mu.Unlock()
	if found := b.paths[key]; found != "" && fsx.IsFile(found) {
		return found, nil
	}
	found := b.packages.Bash(override, path)
	if found == "" {
		return "", errMissingBash()
	}
	b.paths[key] = found
	return found, nil
}

// environment runs commands directly on the host using a fresh bash process per command.
type environment struct {
	*terminal.Shell
	runner *runner
}

func create(ctx context.Context, spec *terminal.Spec, bash *bash, skillset *skills.Registry, pm *packages.Packages) (terminal.Environment, error) {
	r := &runner{spec: spec, bash: bash, skills: skillset, packages: pm}
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	r.shell = terminal.NewShell(spec, r, terminal.ShellOptions{
		Backend:   "local",
		Cwd:       initialCwd(spec.Cwd),
		Timeout:   timeout,
		Persist:   spec.Config.GetBool(localconfig.Persistent),
		SudoProbe: true,
		HostFiles: true,
		// Platform-entitled credentials reach each command from its own session, never through the shared snapshot.
		Forwarded: func() []string { return spec.Terminal.Entitles(spec.Config) },
	})
	r.shell.Init(ctx)
	return &environment{Shell: r.shell, runner: r}, nil
}

// Command prepares a background job command using the user's login shell and unbuffered Python output.
func (e *environment) Command(_ context.Context, script, dir string) (terminal.Command, error) {
	env, bash, missing := e.runner.env()
	shell, err := userShell(env["SHELL"], bash, missing)
	if err != nil {
		return terminal.Command{}, err
	}
	env["PYTHONUNBUFFERED"] = "1"
	key, _ := terminal.PathKey(env)
	return terminal.Command{Argv: []string{shell, "-lic", restorePath(script, env[key])}, Dir: safeCwd(dir, e.runner.told(dir)),
		Env: proc.Environ(env)}, nil
}

// Launch returns the host command for a long-lived process: argv with the same environment commands get plus vars, found through that
// environment's PATH, started in the session folder.
func (e *environment) Launch(argv []string, vars map[string]string) (terminal.Command, error) {
	env, _, _ := e.runner.env()
	for name, value := range vars {
		env[name] = value
	}
	program := argv[0]
	if !strings.ContainsAny(program, `/\`) {
		key, _ := terminal.PathKey(env)
		if found := packages.Which(program, env[key]); found != "" {
			program = found
		}
	}
	return terminal.Command{Argv: append([]string{program}, argv[1:]...), Dir: e.runner.spawnCwd(), Env: proc.Environ(env)}, nil
}

type runner struct {
	terminal.HostProcs
	spec     *terminal.Spec
	shell    *terminal.Shell
	bash     *bash
	skills   *skills.Registry
	packages *packages.Packages
	pruned   sync.Once
}

// env builds the command environment and locates the Bash binary.
func (r *runner) env() (map[string]string, string, error) {
	env := r.spec.ChildEnv(r.skills)
	key, ok := terminal.PathKey(env)
	if ok {
		env[key] = r.packages.Path(env[key])
	}
	bash, err := r.bash.find(r.spec.Config, env[key])
	if ok && windows && err == nil {
		env[key] = gitBashFirst(bash, env[key])
	}
	return env, bash, err
}

// Run starts bash in its own process group supervised by icebath.
func (r *runner) Run(ctx context.Context, script string, login bool, timeout time.Duration, stdin *string) (terminal.Proc, error) {
	return r.RunFiles(ctx, script, login, timeout, stdin, nil)
}

// RunFiles starts bash in its own process group supervised by icebath, handing it files as descriptors 3 and up. On a systemd-managed
// server the command runs in its own transient scope, so a memory-heavy one cannot take the server's cgroup down with it.
func (r *runner) RunFiles(ctx context.Context, script string, login bool, _ time.Duration, stdin *string, files []*os.File) (terminal.Proc, error) {
	env, bash, err := r.env()
	if err != nil {
		return nil, err
	}
	args := []string{"-c"}
	if login {
		key, _ := terminal.PathKey(env)
		script = prependInit(restorePath(script, env[key]), r.initFiles())
		args = []string{"-l", "-c"}
	}
	staged := ""
	if windows && utf8.RuneCountInString(script) > stagedLimit {
		if staged, script, err = stage(script, r.TempDir()); err != nil {
			return nil, err
		}
	}
	cmd := exec.Command(bash, append(args, script)...)
	// The spawn directory is never stored: the wrapper's cd decides where the command runs.
	cmd.Env, cmd.Dir, cmd.ExtraFiles = proc.Environ(env), r.spawnCwd(), files
	terminal.NewSession(cmd)
	unit := r.spec.Terminal.ForegroundScope(cmd)
	p, err := terminal.StartIn(ctx, cmd, stdin)
	if err != nil {
		if staged != "" {
			os.Remove(staged)
		}
		return nil, err
	}
	p.Scoped(unit)
	p.Own(r.spec.Terminal.Supervisor)
	if staged != "" {
		// A shell that failed to start may never have evaluated the staged file's own unlink.
		go func() {
			<-p.Done()
			os.Remove(staged)
		}()
	}
	return p, nil
}

// Git Bash can silently truncate a -c script at 8,186 code points, so a longer one runs from a staged file.
const stagedLimit = 8000

// stagedVar holds a staged script's text while the wrapper evaluates it.
const stagedVar = "__icebath_staged_command"

// stage writes script to a file in temp and returns its path and a short wrapper that runs it with stdin, positional parameters and
// status intact. The file unlinks itself before the script runs, and a file bash cannot read fails the command with 126 and says so.
func stage(script, temp string) (string, string, error) {
	f, err := os.CreateTemp(temp, "icebath-command-*.sh")
	if err != nil {
		return "", "", err
	}
	quoted := strs.Quote(strings.ReplaceAll(windowsToMsys(f.Name()), `\`, "/"))
	if _, err := f.WriteString("unset " + stagedVar + "; command rm -f -- " + quoted + "\n" + script); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", "", err
	}
	unreadable := strs.Quote("icebath: staged command " + f.Name() + " is missing or unreadable")
	return f.Name(), "if " + stagedVar + `="$(< ` + quoted + `)"; then eval "$` + stagedVar + `"; ` +
		"else printf '%s\\n' " + unreadable + " >&2; (exit 126); fi", nil
}

// Usable returns the directory a terminal command may start in: cwd when enterable, else the nearest usable ancestor, reporting the
// fallback because relative paths now resolve somewhere the model did not ask for. A relative or ~ cwd is checked where bash's cd
// resolves it and kept as written when usable.
func (r *runner) Usable(cwd string) (string, bool) {
	resolved := fsx.ExpandHome(cwd)
	if resolved != "" && !filepath.IsAbs(msysToWindows(resolved)) {
		resolved = filepath.Join(r.shell.Cwd(), resolved)
	}
	safe := safeCwd(resolved, r.told(resolved))
	if safe == resolved || safe == msysToWindows(resolved) {
		if resolved != cwd {
			return cwd, false
		}
		return safe, false
	}
	return safe, true
}

// spawnCwd returns a directory bash can be spawned in: the shell's cwd, or a usable ancestor if it vanished, so starting the process
// never fails before bash runs.
func (r *runner) spawnCwd() string {
	current := r.shell.Cwd()
	safe := safeCwd(current, r.told(current))
	if safe != current && safe != msysToWindows(current) {
		log.Warn().Msgf("LocalEnvironment cwd %q is missing on disk, so the shell starts in %q and the command reports where it ran.",
			r.told(current), safe)
	}
	return safe
}

// Cleanup removes the snapshot file, cwd file, and stale temporary snapshot files.
func (r *runner) Cleanup(bool) error {
	snapshot, cwd := r.shell.Snapshot()
	stale, _ := filepath.Glob(snapshot + ".tmp.*")
	for _, path := range append([]string{snapshot, cwd}, stale...) {
		os.Remove(path)
	}
	return nil
}

// TempDir returns a writable temporary directory for shell commands.
func (r *runner) TempDir() string {
	cfg := r.spec.Config
	configured := cfg.GetPath(terminalconfig.TempDir)
	cache := filepath.Join(r.spec.Dir, "cache", "terminal")
	if windows {
		for _, candidate := range []string{configured, cfg.Getenv("TMPDIR")} {
			if candidate != "" && filepath.IsAbs(candidate) && fsx.IsDir(candidate) {
				return filepath.ToSlash(candidate)
			}
		}
		os.MkdirAll(cache, 0o755)
		r.prune(cache)
		return filepath.ToSlash(cache)
	}
	trimmed := func(p string) string {
		if t := strings.TrimRight(p, "/"); t != "" {
			return t
		}
		return "/"
	}
	if strings.HasPrefix(configured, "/") && fsx.IsDir(configured) {
		return trimmed(configured)
	}
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		if value := cfg.Getenv(name); strings.HasPrefix(value, "/") {
			return trimmed(value)
		}
	}
	if err := os.MkdirAll(cache, 0o755); err == nil && strings.HasPrefix(cache, "/") && terminal.Writable(cache) {
		r.prune(cache)
		return trimmed(cache)
	}
	fallback, _ := filepath.Abs(os.TempDir())
	return trimmed(fallback)
}

// prune triggers background temp file cleanup once per environment, as work the terminal host waits for when it closes.
func (r *runner) prune(dir string) {
	r.pruned.Do(func() { r.spec.Terminal.Background(func() { terminal.PruneTemp(dir, tempIdle) }) })
}

// QuoteCwd formats cwd for Git Bash on Windows.
func (r *runner) QuoteCwd(cwd string) string { return terminal.QuoteCwd(windowsToMsys(cwd)) }

func (r *runner) QuotePath(path string) string {
	return strs.Quote(strings.ReplaceAll(windowsToMsys(path), `\`, "/"))
}

// Observe normalizes and validates an updated working directory path.
func (r *runner) Observe(_ string, cwd string) (string, bool) {
	native := msysToWindows(cwd)
	if native != "" && fsx.IsDir(native) {
		return native, true
	}
	return "", false
}

// told returns the unexpanded Cwd config expression when cwd matches the configured path.
func (r *runner) told(cwd string) string {
	cfg := r.spec.Config
	configured := strings.TrimSpace(cfg.GetString(terminalconfig.Cwd))
	if configured == "" || cwd == "" {
		return cwd
	}
	if expanded := fsx.ExpandHome(configured); cwd == configured || cwd == expanded || cwd == msysToWindows(expanded) {
		return terminal.Written(cfg, terminalconfig.Cwd)
	}
	return cwd
}

// initFiles returns existing shell startup files configured via InitFiles or default dotfiles.
func (r *runner) initFiles() []string {
	cfg := r.spec.Config
	_, setting, _ := cfg.Setting(localconfig.InitFiles)
	var candidates []string
	for _, written := range cfg.GetStringSlice(localconfig.InitFiles) {
		if path := cfg.PathOf(setting, written); path != "" {
			candidates = append(candidates, path)
		}
	}
	if len(candidates) == 0 && cfg.GetBool(localconfig.SourceBashrc) && !windows {
		candidates = []string{fsx.ExpandHome("~/.profile"), fsx.ExpandHome("~/.bash_profile"), fsx.ExpandHome("~/.bashrc")}
	}
	var files []string
	for _, path := range candidates {
		if fsx.IsFile(path) {
			files = append(files, path)
		}
	}
	return files
}

// prependInit prepends guarded source commands for startup files.
func prependInit(script string, files []string) string {
	if len(files) == 0 {
		return script
	}
	prelude := []string{"set +e"}
	for _, file := range files {
		safe := strings.ReplaceAll(file, "'", `'\''`)
		prelude = append(prelude, "[ -r '"+safe+"' ] && . '"+safe+"' 2>/dev/null || true")
	}
	return strings.Join(prelude, "\n") + "\n" + script
}

// restorePath ensures parent PATH entries remain after login shell startup.
func restorePath(script, parent string) string {
	if windows {
		return script
	}
	var entries []string
	for _, dir := range strings.Split(parent, ":") {
		if dir == "" || slices.Contains(entries, strs.Quote(dir)) {
			continue
		}
		if filepath.IsAbs(dir) && !fsx.IsDir(dir) {
			continue
		}
		entries = append(entries, strs.Quote(dir))
	}
	if len(entries) == 0 {
		return script
	}
	return "for __icebath_p in " + strings.Join(entries, " ") + "; do " +
		`case ":$PATH:" in *":$__icebath_p:"*) ;; *) PATH="${PATH:+$PATH:}$__icebath_p" ;; esac; ` +
		"done; unset __icebath_p; export PATH\n" + script
}

// safeCwd returns cwd if accessible, otherwise the nearest accessible parent or os.TempDir().
func safeCwd(cwd, shown string) string {
	cwd = msysToWindows(cwd)
	usable := func(path string) bool { return fsx.IsDir(path) && terminal.Searchable(path) }
	if cwd != "" && usable(cwd) {
		return cwd
	}
	if cwd != "" && fsx.IsDir(cwd) {
		log.Warn().Msgf("Configured terminal cwd %q exists but is not accessible to this user (uid=%s), so the nearest usable directory "+
			"is used.", shown, uid())
	}
	if cwd == "" {
		return os.TempDir()
	}
	for parent := filepath.Dir(cwd); ; {
		if usable(parent) {
			return parent
		}
		next := filepath.Dir(parent)
		if next == parent {
			return os.TempDir()
		}
		parent = next
	}
}

func uid() string {
	if windows {
		return os.Getenv("USERNAME")
	}
	return fmt.Sprint(os.Getuid())
}

// initialCwd resolves the starting working directory to an absolute path.
func initialCwd(cwd string) string {
	expanded := fsx.ExpandHome(cwd)
	if cwd == "" {
		expanded, _ = os.Getwd()
	}
	if windows {
		if expanded = msysToWindows(expanded); windowsDrive().MatchString(expanded) || strings.HasPrefix(expanded, `\\`) {
			return expanded
		}
	}
	if filepath.IsAbs(expanded) {
		return expanded
	}
	candidate, err := filepath.Abs(expanded)
	if err != nil {
		candidate = expanded
	}
	if !fsx.IsDir(candidate) {
		current, _ := os.Getwd()
		wanted, have := parts(expanded), parts(current)
		if len(wanted) > 0 && len(wanted) <= len(have) && slices.Equal(have[len(have)-len(wanted):], wanted) {
			return current
		}
	}
	return candidate
}

func parts(path string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part != "." {
			out = append(out, part)
		}
	}
	return out
}

// Windows, native and MSYS drive path patterns, compiled on first use.
var (
	windowsDrive = lazyRegexp(`^[A-Za-z]:[\\/]`)
	nativeDrive  = lazyRegexp(`^([a-zA-Z]):[\\/]*(.*)$`)
	msysDrive    = lazyRegexp(`^/(?:(?:cygdrive|mnt)/)?([a-zA-Z])(/.*)?$`)
)

// windowsToMsys converts a Windows drive path to a Git Bash path on Windows.
func windowsToMsys(path string) string {
	if !windows || path == "" {
		return path
	}
	m := nativeDrive().FindStringSubmatch(path)
	if m == nil {
		return path
	}
	return "/" + strings.ToLower(m[1]) + "/" + strings.TrimLeft(strings.ReplaceAll(m[2], `\`, "/"), "/")
}

// msysToWindows converts a Git Bash drive path to a Windows path on Windows.
func msysToWindows(path string) string {
	if !windows || path == "" {
		return path
	}
	m := msysDrive().FindStringSubmatch(path)
	if m == nil {
		return path
	}
	tail := strings.ReplaceAll(m[2], "/", `\`)
	if tail == "" {
		tail = `\`
	}
	return strings.ToUpper(m[1]) + ":" + tail
}

// errMissingBash explains that no usable Bash was found and how to install one.
func errMissingBash() error {
	if windows {
		return errors.New("Bash is missing, which icebath requires to run commands. Install Git with /programs install git, or install Git for Windows.")
	}
	return errors.New("Bash is missing, which icebath requires to run commands. Install Bash so it is on your PATH.")
}

// Shells compatible with background job invocation.
var compatible = []string{"bash", "zsh", "sh", "dash", "ksh", "mksh"}

// userShell returns the user's login shell if compatible and executable, otherwise falls back to bash.
func userShell(shell, bash string, missing error) (string, error) {
	if !windows && shell != "" && slices.Contains(compatible, filepath.Base(shell)) && fsx.Executable(shell) {
		return shell, nil
	}
	return bash, missing
}

// gitBashFirst prepends Git Bash binary directories to PATH so its coreutils take precedence over System32.
func gitBashFirst(bash, path string) string {
	parent := filepath.Dir(filepath.Dir(bash))
	root := parent
	if strings.EqualFold(filepath.Base(parent), "usr") {
		root = filepath.Dir(parent)
	}
	var dirs []string
	for _, sub := range []string{"ucrt64/bin", "clangarm64/bin", "mingw64/bin", "mingw32/bin", "usr/local/bin", "usr/bin", "bin"} {
		dir := filepath.Join(root, filepath.FromSlash(sub))
		if fsx.IsDir(dir) && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	var rest []string
	for _, entry := range strings.Split(path, string(os.PathListSeparator)) {
		if entry != "" && !slices.ContainsFunc(dirs, func(dir string) bool { return strings.EqualFold(dir, entry) }) {
			rest = append(rest, entry)
		}
	}
	return strings.Join(append(dirs, rest...), string(os.PathListSeparator))
}
