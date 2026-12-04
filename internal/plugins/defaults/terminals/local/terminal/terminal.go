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

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	localconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/local/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const windows = runtime.GOOS == "windows"

// Terminal temp files idle this long are pruned
const tempIdle = 24 * time.Hour

type registrant struct {
	// Host whose environment of a profile commands run in
	host *terminal.Terminal
	bash *bash
	// Skills of the sessions, whose variables commands get
	skills *skills.Registry
	// Package manager, whose tools commands find behind the user's own and whose Git Bash commands run with on Windows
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
			return lacking(err)
		},
		Doctor: r.doctor,
		Create: func(ctx context.Context, spec *terminal.Spec) (terminal.Environment, error) {
			return create(ctx, spec, r.bash, r.skills, r.packages)
		},
	}}
}

// PATH the profile's commands find programs on: that of its environment, the package manager's tools behind the user's own
func (r registrant) search(cfg *config.Config) string {
	env := r.host.ChildEnv(cfg, nil)
	if key, ok := terminal.PathKey(env); ok {
		return r.packages.Path(env[key])
	}
	return ""
}

// Why commands can't run here when no Bash was found, as what this computer lacks. nil when one was
func lacking(err error) error {
	if err != nil {
		return &terminal.MissingError{Reason: err.Error()}
	}
	return nil
}

// The Bash that commands run with, and why commands can't run here as the check says it, from the same look for it
func (r registrant) doctor(cfg *config.Config, _ string, _ bool) ([]terminal.Check, error) {
	path, err := r.bash.find(cfg, r.search(cfg))
	if err != nil {
		fix := "Install Bash so it is on your PATH."
		if windows {
			fix = "Install Git in /programs, or install Git for Windows."
		}
		return []terminal.Check{{Label: "Bash", State: "Not found", Detail: "This computer has no Bash, which icebath runs commands with.",
			Fix: fix}}, lacking(err)
	}
	return []terminal.Check{{OK: true, Label: "Bash", State: "Found", Detail: "Commands run with " + path + "."}}, nil
}

// Bash commands run with, looked for again only once it is gone
type bash struct {
	mu sync.Mutex
	// Bash found by the override a profile sets and the PATH it was looked for on
	paths    map[string]string
	packages *packages.Packages
}

// Bash the profile's commands run with, looked for on the PATH they run with
func (b *bash) find(cfg *config.Config, path string) (string, error) {
	override := strings.TrimSpace(cfg.Getenv("ICEBATH_GIT_BASH_PATH"))
	key := override + "\x00" + path
	b.mu.Lock()
	defer b.mu.Unlock()
	if found := b.paths[key]; found != "" && fsx.IsFile(found) {
		return found, nil
	}
	found, err := findBash(b.packages.GitBash(), override, path)
	if err == nil {
		b.paths[key] = found
	}
	return found, err
}

// Commands run straight on this machine, a fresh bash per command sourcing the session's snapshot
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
	})
	r.shell.Init(ctx)
	return &environment{Shell: r.shell, runner: r}, nil
}

// Background jobs run under the user's own shell as a login shell, with the environment commands get and unbuffered Python output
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

type runner struct {
	terminal.HostProcs
	spec     *terminal.Spec
	shell    *terminal.Shell
	bash     *bash
	skills   *skills.Registry
	packages *packages.Packages
	pruned   sync.Once
}

// Environment of a command and the Bash it runs with, found on its PATH: the host's child environment over the session's client
// toolchain with the variables its skills need, the package manager's tools behind the user's own, Git Bash's folders first on Windows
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

// Starts bash in a session of its own with the command's environment, its group owned so it dies with icebath
func (r *runner) Run(_ context.Context, script string, login bool, _ time.Duration, stdin *string) (terminal.Proc, error) {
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
	r.recoverCwd()
	cmd := exec.Command(bash, append(args, script)...)
	cmd.Env, cmd.Dir = proc.Environ(env), r.shell.Cwd()
	terminal.NewSession(cmd)
	p, err := terminal.Start(cmd, stdin)
	if err != nil {
		return nil, err
	}
	p.Own(r.spec.Terminal.Supervisor)
	return p, nil
}

// Removes the snapshot, the cwd file and temp files an interrupted rewrite of the snapshot left
func (r *runner) Cleanup(bool) error {
	snapshot, cwd := r.shell.Snapshot()
	stale, _ := filepath.Glob(snapshot + ".tmp.*")
	for _, path := range append([]string{snapshot, cwd}, stale...) {
		os.Remove(path)
	}
	return nil
}

// A writable temp folder safe to name in a shell: the temp folder setting, then TMPDIR, TMP and TEMP of the profile's environment, then
// the profile's own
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

// Prunes the profile's terminal temp folder once per environment
func (r *runner) prune(dir string) {
	r.pruned.Do(func() { go terminal.PruneTemp(dir, tempIdle) })
}

// A cd target Git Bash understands on Windows
func (r *runner) QuoteCwd(cwd string) string { return terminal.QuoteCwd(windowsToMsys(cwd)) }

func (r *runner) QuotePath(path string) string {
	return strs.Quote(strings.ReplaceAll(windowsToMsys(path), `\`, "/"))
}

// Keeps a folder a command ended in when it exists, in its Windows form, otherwise the previous one
func (r *runner) Observe(_ string, cwd string) (string, bool) {
	native := msysToWindows(cwd)
	if native != "" && fsx.IsDir(native) {
		return native, true
	}
	return "", false
}

// A folder as a user is told it: the folder setting as it writes it, every ${NAME} kept, while the folder is the one it names, otherwise
// the folder as it is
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

// Moves to a usable folder when the current one vanished or can't be entered
func (r *runner) recoverCwd() {
	current := r.shell.Cwd()
	safe := safeCwd(current, r.told(current))
	if safe == current {
		return
	}
	if safe != msysToWindows(current) {
		log.Warn().Msgf("LocalEnvironment cwd %q is missing on disk, so commands start in %q to keep working.", r.told(current), safe)
	}
	r.shell.SetCwd(safe)
}

// Files sourced before a login snapshot: those the settings name, otherwise the usual profile and bashrc files, the ones that exist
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

// Script preceded by quiet guarded sources of the files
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

// Script preceded by a line putting back the parent PATH's folders a login profile dropped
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

// The folder when it can be entered, otherwise its nearest ancestor that can, otherwise the system temp folder. Shown is the folder as a
// user is told it, which the log names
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

// The folder a new environment starts in as an absolute path, a relative one that names the tail of the working folder meaning it
func initialCwd(cwd string) string {
	expanded := fsx.ExpandHome(cwd)
	if cwd == "" {
		expanded, _ = os.Getwd()
	}
	if windows {
		if expanded = msysToWindows(expanded); windowsDrive.MatchString(expanded) || strings.HasPrefix(expanded, `\\`) {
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

var (
	windowsDrive = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
	nativeDrive  = regexp.MustCompile(`^([a-zA-Z]):[\\/]*(.*)$`)
	msysDrive    = regexp.MustCompile(`^/(?:(?:cygdrive|mnt)/)?([a-zA-Z])(/.*)?$`)
)

// A native drive path in Git Bash's form on Windows, unchanged elsewhere
func windowsToMsys(path string) string {
	if !windows || path == "" {
		return path
	}
	m := nativeDrive.FindStringSubmatch(path)
	if m == nil {
		return path
	}
	return "/" + strings.ToLower(m[1]) + "/" + strings.TrimLeft(strings.ReplaceAll(m[2], `\`, "/"), "/")
}

// A Git Bash drive path in its native form on Windows, unchanged elsewhere
func msysToWindows(path string) string {
	if !windows || path == "" {
		return path
	}
	m := msysDrive.FindStringSubmatch(path)
	if m == nil {
		return path
	}
	tail := strings.ReplaceAll(m[2], "/", `\`)
	if tail == "" {
		tail = `\`
	}
	return strings.ToUpper(m[1]) + ":" + tail
}

// Bash commands run with: the one on their PATH, otherwise the usual places. On Windows the package manager's Git Bash, otherwise the
// override a profile sets, otherwise Git for Windows'
func findBash(managed, override, path string) (string, error) {
	onPath := packages.Which("bash", path)
	if windows {
		if managed != "" {
			return managed, nil
		}
		for _, candidate := range windowsBash(override, onPath) {
			if fsx.Executable(candidate) && starts(candidate) {
				return candidate, nil
			}
		}
	} else {
		if onPath != "" {
			return onPath, nil
		}
		for _, candidate := range []string{"/usr/bin/bash", "/bin/bash", os.Getenv("SHELL"), proc.Shell()} {
			if candidate != "" && fsx.Executable(candidate) {
				return candidate, nil
			}
		}
	}
	if windows {
		return "", errors.New("This computer has no Bash, which icebath runs commands with. Install Git in /programs, or install Git for Windows.")
	}
	return "", errors.New("This computer has no Bash, which icebath runs commands with. Install Bash so it is on your PATH.")
}

// Places Git Bash lives on Windows, the override first, a PATH bash that is the WSL or Store launcher never
func windowsBash(override, onPath string) []string {
	var candidates []string
	if override != "" {
		candidates = append(candidates, override)
	}
	programFiles := os.Getenv("ProgramFiles")
	if programFiles == "" {
		programFiles = `C:\Program Files`
	}
	roots := []string{filepath.Join(programFiles, "Git")}
	if x86 := os.Getenv("ProgramFiles(x86)"); x86 != "" {
		roots = append(roots, filepath.Join(x86, "Git"))
	}
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		roots = append(roots, filepath.Join(local, "icebath", "git"), filepath.Join(local, "Programs", "Git"))
	}
	for _, root := range roots {
		candidates = append(candidates, filepath.Join(root, "bin", "bash.exe"), filepath.Join(root, "usr", "bin", "bash.exe"))
	}
	if lower := strings.ToLower(onPath); onPath != "" && !strings.Contains(lower, "system32") && !strings.Contains(lower, "windowsapps") {
		candidates = append(candidates, onPath)
	}
	return strs.Unique(candidates)
}

// Whether a bash really starts, a broken install or a launcher failing here
func starts(bash string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return proc.Helper(ctx, nil, bash, "-c", "exit 0").Run() == nil
}

// Shells that understand how background jobs are started
var compatible = []string{"bash", "zsh", "sh", "dash", "ksh", "mksh"}

// The user's login shell for background jobs, as the SHELL of the commands' environment names it, when it is of the sh family, otherwise
// bash, or why there is none when missing says
func userShell(shell, bash string, missing error) (string, error) {
	if !windows && shell != "" && slices.Contains(compatible, filepath.Base(shell)) && fsx.Executable(shell) {
		return shell, nil
	}
	return bash, missing
}

// PATH with the folders of the Git Bash at bash first, so its coreutils win over System32's lookalikes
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
