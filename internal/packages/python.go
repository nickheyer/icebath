package packages

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

var (
	simpleName     = lazyRegexp(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	generationName = lazyRegexp(`^gen-[0-9a-f]{32}$`)
	separators     = lazyRegexp(`[-_.]+`)
)

const (
	defaultUVTimeout = 30 * time.Minute
	// Maximum attempts to purge corrupt cached packages before aborting.
	cacheRounds = 3
)

// Display package name used for Python environment errors.
const pythonEnvironment = "Python environment"

// Standard remediation hints for uv failures.
const (
	retryDownloadRemedy = "Verify network and proxy access to the URL in the error, then try again."
	timeoutHint         = "If a package mirror is required, set index-url in pip.conf or UV_INDEX_URL. On slow connections, lower UV_CONCURRENT_DOWNLOADS (for example to 1) or increase UV_HTTP_TIMEOUT."
	undatedHint         = "The package index omitted upload timestamps, which icebath requires to skip releases newer than 3 days. " +
		"Set index-url in pip.conf or UV_INDEX_URL to https://pypi.org/simple or a compliant mirror, then try again."
	compilerRemedy = "%s. Install a C/C++ compiler (e.g., `sudo apt install build-essential` on Debian/Ubuntu/WSL, " +
		"`sudo dnf install gcc gcc-c++` on Fedora, or `xcode-select --install` on macOS), or set CC and CXX, then try again."
)

// extraKey normalizes an extra name to lowercase hyphen-separated form.
func extraKey(name string) string {
	return strings.ToLower(separators().ReplaceAllString(name, "-"))
}

// toolchain returns paths to uv and python, optionally installing them when realize is true.
func (h *Packages) toolchain(ctx context.Context, cfg *config.Config, realize, explicit bool, r Reporter) (string, string, bool, error) {
	if realize {
		for _, name := range []string{Python, UV} {
			bar := newProgress(r, name)
			_, err := h.Ensure(ctx, cfg, name, Ensuring{Explicit: explicit, Report: r, Step: func(_, stage string, done, total int64, label string) {
				bar.report(stage, done, total, label)
			}})
			bar.finish()
			if err != nil {
				return "", "", false, err
			}
			if bar.fetched {
				reporter(r).Line("Installed "+name+".", ToneGood)
			}
		}
	}
	binaries := map[string]string{}
	for _, name := range []string{UV, Python} {
		p, err := h.Package(name)
		if err != nil {
			return "", "", false, err
		}
		got, err := h.installed(p, false)
		if err != nil {
			return "", "", false, err
		}
		if got == nil || got.Binary == "" || !fsx.IsFile(got.Binary) {
			if !realize {
				return "", "", false, nil
			}
			return "", "", false, Failure(name, "Installed, but binary was not found at expected path.",
				"/programs check "+name+" reinstalls it.")
		}
		binaries[name] = got.Binary
	}
	return binaries[UV], binaries[Python], true, nil
}

// pyenv configures a uv-managed virtual environment under the managed toolchain.
type pyenv struct {
	uv     string
	python string
	dest   string
	cache  string
	env    map[string]string
	report Reporter
	// Directory for full failure logs.
	logs string
	// Enables verbose uv output captured in failure logs.
	verbose bool
}

// pyenv builds a pyenv targeting dest using the pinned toolchain and base environment.
func (h *Packages) pyenv(ctx context.Context, cfg *config.Config, dest string, base map[string]string, explicit bool, r Reporter) (*pyenv, error) {
	uvBin, python, _, err := h.toolchain(ctx, cfg, true, explicit, r)
	if err != nil {
		return nil, err
	}
	if base == nil {
		base = h.spawned(cfg)
	}
	env, err := uvBase(base, python)
	if err != nil {
		return nil, err
	}
	for k, v := range buildDefaults(python, env) {
		if _, set := env[k]; !set {
			env[k] = v
		}
	}
	h.prependGit(env)
	return &pyenv{uv: uvBin, python: python, dest: dest, cache: h.uvCache(), env: env, report: r, logs: h.logsDir(cfg), verbose: verbose(cfg)}, nil
}

// prependGit puts icebath's installed Git first on env's PATH without installing it, so uv can fetch git-sourced requirements on
// machines without a system Git. An environment that deliberately carries an empty PATH stays empty.
func (h *Packages) prependGit(env map[string]string) {
	key := pathKey(env)
	if env[key] == "" {
		return
	}
	var dirs []string
	for _, diff := range h.diffs([]string{Git}) {
		dirs = append(dirs, diff.Path...)
	}
	if len(dirs) == 0 {
		return
	}
	fold := func(dir string) string {
		if runtime.GOOS == "windows" {
			return strings.ToLower(filepath.Clean(dir))
		}
		return filepath.Clean(dir)
	}
	seen := map[string]bool{}
	var ordered []string
	for _, dir := range append(dirs, filepath.SplitList(env[key])...) {
		if dir != "" && !seen[fold(dir)] {
			seen[fold(dir)] = true
			ordered = append(ordered, dir)
		}
	}
	env[key] = strings.Join(ordered, string(os.PathListSeparator))
}

// uvBase strips conflicting Python and uv environment variables from base and bridges pip index settings, including the pip
// configuration inside the installation prefix of python.
func uvBase(base map[string]string, python string) (map[string]string, error) {
	env := map[string]string{}
	for k, v := range base {
		if !strings.HasPrefix(k, "PYTHON") && k != "VIRTUAL_ENV" && (!strings.HasPrefix(k, "UV_") || forwarded(k)) {
			env[k] = v
		}
	}
	bridged, err := bridgedIndex(base, pythonPrefix(python))
	if err != nil {
		return nil, err
	}
	maps.Copy(env, bridged)
	return env, nil
}

// uv environment variables forwarded to uv subprocesses.
var uvForwarded = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		"UV_INDEX_URL": true, "UV_EXTRA_INDEX_URL": true, "UV_DEFAULT_INDEX": true, "UV_INDEX": true, "UV_NO_INDEX": true, "UV_FIND_LINKS": true,
		"UV_INDEX_STRATEGY": true, "UV_KEYRING_PROVIDER": true, "UV_NATIVE_TLS": true, "UV_INSECURE_HOST": true, "UV_HTTP_TIMEOUT": true,
		"UV_CONCURRENT_DOWNLOADS": true, "UV_HTTP_RETRIES": true,
	}
})

func forwarded(key string) bool { return uvForwarded()[key] || strings.HasPrefix(key, "UV_INDEX_") }

// redirect reports whether key redirects package index resolution away from PyPI.
func redirect(key string) bool {
	switch key {
	case "UV_NATIVE_TLS", "UV_INSECURE_HOST", "UV_HTTP_TIMEOUT", "UV_CONCURRENT_DOWNLOADS", "UV_HTTP_RETRIES":
		return false
	}
	return forwarded(key)
}

// pythonPrefix returns the installation prefix (sys.prefix) of a standalone interpreter, or "" when python is unknown.
func pythonPrefix(python string) string {
	if python == "" {
		return ""
	}
	if runtime.GOOS == "windows" {
		return filepath.Dir(python)
	}
	return filepath.Dir(filepath.Dir(python))
}

// bridgedIndex translates PIP_INDEX_URL and pip.conf index-url settings into UV_* equivalents. prefix is the interpreter's
// installation prefix, whose own pip configuration pip reads after the user's.
func bridgedIndex(env map[string]string, prefix string) (map[string]string, error) {
	settings := map[string]string{}
	for k, v := range env {
		if forwarded(k) {
			settings[k] = v
		}
	}
	if settings["UV_INDEX_URL"] == "" && settings["UV_DEFAULT_INDEX"] == "" && settings["UV_INDEX"] == "" {
		index := strings.TrimSpace(env["PIP_INDEX_URL"])
		if index == "" {
			var err error
			if index, err = pipConfIndex(env, prefix); err != nil {
				return nil, err
			}
		}
		if index != "" {
			settings["UV_INDEX_URL"] = index
		}
	}
	for _, pair := range [][2]string{{"PIP_EXTRA_INDEX_URL", "UV_EXTRA_INDEX_URL"}, {"PIP_TRUSTED_HOST", "UV_INSECURE_HOST"}} {
		if value := strings.TrimSpace(env[pair[0]]); value != "" && settings[pair[1]] == "" {
			settings[pair[1]] = value
		}
	}
	return settings, nil
}

// pipConfIndex reads the global index-url setting from pip configuration files in pip's precedence order: global, user (skipped when
// PIP_CONFIG_FILE names an existing file), the interpreter prefix's own file, then PIP_CONFIG_FILE. The last file setting it wins.
func pipConfIndex(env map[string]string, prefix string) (string, error) {
	home, _ := os.UserHomeDir()
	explicit := env["PIP_CONFIG_FILE"]
	if explicit == os.DevNull {
		return "", nil
	}
	// System-wide config files, followed by user-level config files.
	var files, user []string
	switch runtime.GOOS {
	case "windows":
		programData := cmp.Or(env["ProgramData"], env["PROGRAMDATA"], `C:\ProgramData`)
		appData := cmp.Or(env["APPDATA"], filepath.Join(home, "AppData", "Roaming"))
		files = []string{filepath.Join(programData, "pip", "pip.ini")}
		user = []string{filepath.Join(home, "pip", "pip.ini"), filepath.Join(appData, "pip", "pip.ini")}
	case "darwin":
		support := filepath.Join(home, "Library", "Application Support", "pip")
		if !fsx.IsDir(support) {
			support = filepath.Join(home, ".config", "pip")
		}
		files = []string{"/Library/Application Support/pip/pip.conf"}
		user = []string{filepath.Join(home, ".pip", "pip.conf"), filepath.Join(support, "pip.conf")}
	default:
		for _, dir := range strings.Split(cmp.Or(env["XDG_CONFIG_DIRS"], "/etc/xdg"), ":") {
			if dir != "" {
				files = append(files, filepath.Join(dir, "pip", "pip.conf"))
			}
		}
		files = append(files, "/etc/pip.conf")
		user = []string{filepath.Join(home, ".pip", "pip.conf"), filepath.Join(cmp.Or(env["XDG_CONFIG_HOME"], filepath.Join(home, ".config")), "pip", "pip.conf")}
	}
	// pip skips user config files when PIP_CONFIG_FILE points to an existing file.
	if explicit == "" || !fsx.IsFile(explicit) {
		files = append(files, user...)
	}
	if prefix != "" {
		name := "pip.conf"
		if runtime.GOOS == "windows" {
			name = "pip.ini"
		}
		files = append(files, filepath.Join(prefix, name))
	}
	if explicit != "" {
		files = append(files, explicit)
	}
	index := ""
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		section := ""
		scanner := bufio.NewScanner(bytes.NewReader(data))
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			switch {
			case line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";"):
			case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
				section = line[1 : len(line)-1]
			case section == "global":
				// pip's configparser takes whichever of = and : comes first as the delimiter, so the URL's own colon never splits it.
				if cut := strings.IndexAny(line, "=:"); cut > 0 && strings.EqualFold(strings.TrimSpace(line[:cut]), "index-url") {
					index = strings.TrimSpace(line[cut+1:])
				}
			}
		}
	}
	return index, nil
}

var gccFamily = sync.OnceValue(func() map[string]string { return map[string]string{"clang": "gcc", "clang++": "g++"} })

// buildDefaults supplies fallback compiler and archiver variables when sysconfig references missing tools.
func buildDefaults(python string, env map[string]string) map[string]string {
	switch runtime.GOOS {
	case "darwin":
		return map[string]string{"AR": "/usr/bin/ar"}
	case "linux":
	default:
		return map[string]string{}
	}
	out, err := run(context.Background(), command{argv: []string{python, "-I", "-c", "import json, sysconfig; print(json.dumps({k: sysconfig.get_config_var(k) or '' " +
		"for k in ('CC', 'CXX', 'LDSHARED', 'LDCXXSHARED', 'AR')}))"}, env: proc.Machine(), timeout: 30 * time.Second})
	recorded := map[string]string{}
	if err != nil || out.code != 0 || json.Unmarshal([]byte(out.stdout), &recorded) != nil {
		return map[string]string{}
	}
	path := env[pathKey(env)]
	defaults := map[string]string{}
	family := gccFamily()
	for _, pair := range [][2]string{{"CC", "LDSHARED"}, {"CXX", "LDCXXSHARED"}} {
		compiler, linker := pair[0], pair[1]
		recordedCommand := recorded[compiler]
		program, _, _ := strings.Cut(recordedCommand, " ")
		substitute, known := family[program]
		if _, set := env[compiler]; set || !known || Which(program, path) != "" || Which(substitute, path) == "" {
			continue
		}
		defaults[compiler] = substitute + recordedCommand[len(program):]
		if first, _, _ := strings.Cut(recorded[linker], " "); first == program {
			if _, set := env[linker]; !set {
				defaults[linker] = substitute + recorded[linker][len(program):]
			}
		}
	}
	if ar := recorded["AR"]; ar != "" && Which(ar, path) == "" && Which("ar", path) != "" {
		defaults["AR"] = "ar"
	}
	return defaults
}

// uvResult stores exit status, truncated output for error classification, and optional log path.
type uvResult struct {
	code   int
	output string
	log    string
}

// In-progress status labels for uv subcommands.
var uvLabels = sync.OnceValue(func() map[string]string {
	return map[string]string{"sync": "Installing Python dependencies", "lock": "Working out Python dependencies", "pip install": "Installing Python packages",
		"venv": "Making the Python environment", "cache": "Clearing damaged Python downloads"}
})

// Completion labels for uv subcommands.
var uvDone = sync.OnceValue(func() map[string]string {
	return map[string]string{"sync": "Installed Python dependencies", "lock": "Worked out Python dependencies", "pip install": "Installed Python packages",
		"venv": "Made the Python environment", "cache": "Cleared the damaged Python downloads"}
})

// uvStep returns the display label for a uv subcommand stage.
func uvStep(stage string) string {
	if label, ok := uvLabels()[stage]; ok {
		return label
	}
	return "Running uv " + stage
}

// run executes a uv subcommand isolated from user uv config and saves full output to a log on failure.
func (e *pyenv) run(ctx context.Context, args []string, dir string, timeout time.Duration) (uvResult, error) {
	env := maps.Clone(e.env)
	if e.python != "" {
		env["UV_PYTHON"] = e.python
	} else {
		delete(env, "UV_PYTHON")
	}
	env["UV_PROJECT_ENVIRONMENT"], env["UV_CACHE_DIR"], env["UV_PYTHON_DOWNLOADS"] = e.dest, e.cache, "never"
	if _, set := env["CMAKE_POLICY_VERSION_MINIMUM"]; !set {
		env["CMAKE_POLICY_VERSION_MINIMUM"] = "3.5"
	}
	isolated, err := os.MkdirTemp("", "pm-uv-config-")
	if err != nil {
		return uvResult{}, err
	}
	defer os.RemoveAll(isolated)
	env["XDG_CONFIG_HOME"], env["XDG_CONFIG_DIRS"] = isolated, isolated
	argv := append([]string{e.uv}, args...)
	if e.verbose {
		argv = append(argv, "--verbose")
		if _, set := env["RUST_LOG"]; !set {
			env["RUST_LOG"] = "uv_build_frontend=debug"
		}
	}
	stage := args[0]
	if len(args) > 1 && uvLabels()[args[0]+" "+args[1]] != "" {
		stage = args[0] + " " + args[1]
	}
	var step *liveStep
	if e.report != nil {
		step = newLiveStep(e.report, uvLabels()[stage], uvDone()[stage])
	}
	r, err := run(ctx, command{argv: argv, dir: dir, env: env, timeout: timeout})
	output := r.stderr + r.stdout
	if err == errTimedOut {
		if step != nil {
			step.close(false)
		}
		return uvResult{}, &InstallError{Package: pythonEnvironment, Cause: fmt.Sprintf("%s did not finish within %s.", uvStep(stage), strs.Span(timeout)),
			Remedy: timeoutHint, Log: keepLog(e.logs, "uv-"+args[0], output)}
	}
	if err != nil {
		if step != nil {
			step.close(false)
		}
		return uvResult{}, err
	}
	// Only the last 20000 characters are kept for classify marker matching. The full output is written to the log file.
	result := uvResult{code: r.code, output: strs.Tail(output, 20000)}
	if r.code != 0 {
		result.log = keepLog(e.logs, "uv-"+args[0], output)
	}
	if step != nil {
		if slices.Contains(args, "--compile-bytecode") && bytecodeFailure(result) {
			step.discard()
		} else {
			step.close(r.code == 0)
		}
	}
	return result, nil
}

// bytecodeFailure reports whether r failed only during optional bytecode compilation.
func bytecodeFailure(r uvResult) bool {
	return r.code != 0 && strings.Contains(strings.ToLower(r.output), "failed to bytecode-compile")
}

// executable returns the Python interpreter path inside the venv.
func (e *pyenv) executable() string { return venvPython(e.dest) }

// venvPython returns the expected Python executable path inside venv.
func venvPython(venv string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(venv, "Scripts", "python.exe")
	}
	return filepath.Join(venv, "bin", "python")
}

// create initializes the virtual environment at e.dest.
func (e *pyenv) create(ctx context.Context) error {
	if err := os.MkdirAll(filepath.Dir(e.dest), 0o777); err != nil {
		return err
	}
	r, err := e.run(ctx, []string{"venv", "--relocatable", "--no-project", "--no-config", "--python", e.python, e.dest}, filepath.Dir(e.dest), 120*time.Second)
	if err != nil {
		return err
	}
	if r.code != 0 {
		return classify("venv", r)
	}
	return nil
}

// lock resolves uv.lock for project, optionally upgrading all pins.
func (e *pyenv) lock(ctx context.Context, project string, upgrade bool, timeout time.Duration) error {
	args := []string{"lock", "--python", e.python}
	if upgrade {
		args = append(args, "--upgrade")
	}
	r, err := e.run(ctx, args, project, cmp.Or(timeout, defaultUVTimeout))
	if err != nil {
		return err
	}
	if r.code != 0 {
		return classify("lock", r)
	}
	return nil
}

// compileBytecode reports whether uv sync should byte-compile every installed package up front. On POSIX that avoids a stall on
// first import. On Windows eager compilation writes tens of thousands of .pyc files under real-time antivirus scanning, which costs far
// more than Python compiling the modules it imports lazily.
func compileBytecode() bool {
	return runtime.GOOS != "windows"
}

// sync installs the locked project into the venv, retrying without bytecode compilation if that step fails.
func (e *pyenv) sync(ctx context.Context, project string, timeout time.Duration) error {
	args := []string{"sync", "--frozen", "--all-packages", "--python", e.python}
	if compileBytecode() {
		args = append(args, "--compile-bytecode")
	}
	r, err := e.recovering(ctx, "sync", func() (uvResult, error) {
		r, err := e.run(ctx, args, project, cmp.Or(timeout, defaultUVTimeout))
		if err != nil || !bytecodeFailure(r) {
			return r, err
		}
		reporter(e.report).Line("Bytecode compilation failed, so the install is retried without it. Modules compile on first import.", ToneDetail)
		return e.run(ctx, slices.DeleteFunc(slices.Clone(args), func(a string) bool { return a == "--compile-bytecode" }), project, cmp.Or(timeout, defaultUVTimeout))
	})
	if err != nil {
		return err
	}
	if r.code != 0 {
		return classify("sync", r)
	}
	return nil
}

// check runs uv pip check to verify dependency consistency.
func (e *pyenv) check(ctx context.Context) error {
	quiet := *e
	quiet.report = nil
	r, err := quiet.run(ctx, []string{"pip", "check", "--no-config", "--color", "never", "--python", e.executable()}, filepath.Dir(e.dest), 60*time.Second)
	if err != nil {
		return err
	}
	if r.code != 0 {
		return &InstallError{Package: pythonEnvironment, Cause: "Installed Python packages have dependency conflicts.", Remedy: usualRemedy, Log: r.log}
	}
	return nil
}

var (
	resolverMarkers = []string{"no solution found", "conflicting requirements", "conflicting urls", "because only the following versions",
		"and your pyproject depends on"}
	networkMarkers   = []string{"failed to fetch", "error sending request"}
	missingCompilers = sync.OnceValue(func() []*regexp.Regexp {
		return []*regexp.Regexp{
			regexp.MustCompile(`No such file or directory: '([^']+)'`),
			regexp.MustCompile(`command '([^']+)' failed: No such file or directory`),
			regexp.MustCompile(`No CMAKE_(?:C|CXX)_COMPILER could be found`),
		}
	})
	compilerName = lazyRegexp(`^(?:clang(?:\+\+)?|g?cc|g\+\+|c\+\+)(?:-[0-9.]+)?$`)
)

// ConflictError indicates an unresolvable Python dependency conflict.
type ConflictError struct{ *InstallError }

func (e *ConflictError) Unwrap() error { return e.InstallError }

// classify converts a failed uv run into an InstallError with a specific cause and remedy.
func classify(stage string, r uvResult) error {
	lowered := strings.ToLower(r.output)
	contains := func(markers []string) bool {
		return slices.ContainsFunc(markers, func(m string) bool { return strings.Contains(lowered, m) })
	}
	failure := func(cause, remedy string) *InstallError {
		ie := Failure(pythonEnvironment, cause, remedy)
		ie.Log = r.log
		return ie
	}
	failed := uvStep(stage) + " failed."
	switch {
	case strings.Contains(lowered, "has no publish time") ||
		(strings.Contains(lowered, "is missing an upload date") && strings.Contains(lowered, "was filtered by `exclude-newer")):
		return failure(failed+" The package index omitted package upload timestamps.", undatedHint)
	case contains(resolverMarkers):
		return &ConflictError{failure(uvStep(stage)+" failed due to conflicting Python package requirements.", "")}
	case strings.Contains(lowered, "the build backend returned an error"):
		return failure(failed+" Failed to build a package from source.", compilerHint(r.output))
	case contains(networkMarkers):
		return failure(failed+" Failed to download a package.", retryDownloadRemedy)
	}
	return failure(fmt.Sprintf("%s Exited with code %d.", failed, r.code), "")
}

// compilerHint returns a compiler installation remedy if output indicates a missing C/C++ compiler.
func compilerHint(output string) string {
	compilers := compilerName()
	for _, pattern := range missingCompilers() {
		for _, m := range pattern.FindAllStringSubmatch(output, -1) {
			if len(m) == 1 {
				return fmt.Sprintf(compilerRemedy, "This package compiles native code, and no compiler was found")
			}
			if compilers.MatchString(filepath.Base(m[1])) {
				return fmt.Sprintf(compilerRemedy, "The build requires `"+m[1]+"`, which is not on PATH")
			}
		}
	}
	return ""
}

// recovering runs a uv command and retries after purging corrupt cached wheels if needed.
func (e *pyenv) recovering(ctx context.Context, stage string, attempt func() (uvResult, error)) (uvResult, error) {
	purged := map[string]bool{}
	r, err := attempt()
	if err != nil {
		return r, err
	}
	for range cacheRounds {
		if r.code == 0 {
			return r, nil
		}
		failed := failedCached(r.output)
		if len(failed) == 0 || subset(failed, purged) {
			break
		}
		union := maps.Clone(failed)
		for name := range corruptCached(e.cache) {
			union[name] = true
		}
		for name := range purged {
			delete(union, name)
		}
		names := slices.Sorted(maps.Keys(union))
		reporter(e.report).Line(fmt.Sprintf("Cached download for %s is corrupt, so it is deleted and downloaded again.", strs.And(names)), ToneDetail)
		if err := e.purge(ctx, names); err != nil {
			if ie, ok := errors.AsType[*InstallError](err); ok {
				return r, &InstallError{Package: ie.Package, Cause: fmt.Sprintf("%s (while %s failed).", sentenceAbout(ie.Cause, ie.Package),
					strings.ToLower(uvStep(stage))), Remedy: ie.Remedy, Log: r.log}
			}
			return r, err
		}
		for _, name := range names {
			purged[name] = true
		}
		if r, err = attempt(); err != nil {
			return r, err
		}
	}
	if r.code == 0 || len(purged) == 0 {
		return r, nil
	}
	if still := failedCached(r.output); len(still) > 0 {
		remedy := "Run /programs check to clear corrupt downloads, then try again."
		if subset(still, purged) {
			remedy = "The package source is serving a corrupt file. Try again later."
		}
		return r, &InstallError{Package: pythonEnvironment, Cause: fmt.Sprintf("%s failed: cached download for %s remains corrupt after deleting %s.",
			uvStep(stage), strs.And(slices.Sorted(maps.Keys(still))), strs.And(slices.Sorted(maps.Keys(purged)))), Remedy: remedy, Log: r.log}
	}
	return r, nil
}

func subset(a, b map[string]bool) bool {
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

// purge cleans packages from the uv cache and deletes any remaining corrupt archive entries.
func (e *pyenv) purge(ctx context.Context, names []string) error {
	quiet := *e
	quiet.report = nil
	r, err := quiet.run(ctx, append([]string{"cache", "clean"}, names...), filepath.Dir(e.cache), 900*time.Second)
	if err != nil {
		if ie, ok := errors.AsType[*InstallError](err); ok {
			return &InstallError{Package: pythonEnvironment, Cause: "Failed to delete corrupt Python downloads. " + sentenceAbout(ie.Cause, ""),
				Remedy: "Stop other icebath installs and try again.", Log: ie.Log}
		}
		return err
	}
	if r.code != 0 {
		return &InstallError{Package: pythonEnvironment, Cause: fmt.Sprintf("Failed to delete corrupt downloads for %s.", strs.And(names)),
			Remedy: usualRemedy, Log: r.log}
	}
	return removeCorrupt(ctx, e.cache, names)
}

// selection stores active.json metadata for a generational Python environment.
type selection map[string]any

// selected reads active.json from root, returning an empty map if absent or an error if invalid.
func selected(root string) (selection, error) {
	data, err := os.ReadFile(filepath.Join(root, "active.json"))
	if os.IsNotExist(err) {
		return selection{}, nil
	}
	unreadable := Failure(pythonEnvironment, "Could not read active environment record in "+root+".", "")
	if err != nil {
		return nil, unreadable
	}
	var record selection
	if json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &record) != nil {
		return nil, unreadable
	}
	if generation, ok := record["generation"].(string); !ok || !generationName().MatchString(generation) {
		return nil, Failure(pythonEnvironment, "Invalid active environment record in "+root+".", "")
	}
	return record, nil
}

// selectedPython returns the interpreter path of the active generation under root.
func selectedPython(name, root string) (string, bool, error) {
	record, err := selected(root)
	if err != nil || len(record) == 0 {
		return "", false, err
	}
	return pythonOf(name, root, record)
}

// pythonOf validates the generation path in record and returns its Python binary path and existence.
func pythonOf(name, root string, record selection) (string, bool, error) {
	venv := filepath.Join(root, record["generation"].(string), "venv")
	if !fsx.Inside(venv, root) {
		return "", false, Failure(name, "Active environment points outside its root directory.", "")
	}
	python := venvPython(venv)
	return python, fsx.IsFile(python) && fsx.IsFile(filepath.Join(venv, "pyvenv.cfg")), nil
}

// PythonTool returns the executable path inside an existing side environment without installing.
func (h *Packages) PythonTool(cfg *config.Config, name, executable string) (string, bool, error) {
	root, err := environmentRoot(cfg, name)
	if err != nil {
		return "", false, err
	}
	python, found, err := selectedPython(name, root)
	if err != nil || !found {
		return "", false, err
	}
	return tool(python, executable)
}

// tool locates an executable beside the environment's Python interpreter.
func tool(python, name string) (string, bool, error) {
	if !simpleName().MatchString(name) {
		return "", false, invalid("tool executable must be a filename, not a path")
	}
	suffixes := []string{""}
	if runtime.GOOS == "windows" {
		suffixes = []string{".exe", ".cmd", ""}
	}
	for _, suffix := range suffixes {
		if candidate := filepath.Join(filepath.Dir(python), name+suffix); fsx.IsFile(candidate) {
			return candidate, true, nil
		}
	}
	return "", false, nil
}

// generation reuses or builds a matching venv generation under root and updates active.json.
func (h *Packages) generation(ctx context.Context, cfg *config.Config, name, root string, inputs, record map[string]any,
	build func(generation, python string) (string, error), explicit bool, executable string, r Reporter) (string, error) {
	l := h.lock()
	target := CurrentTarget()
	full := maps.Clone(inputs)
	full["python"], _ = l.version(Python)
	full["target"] = target
	var digests []string
	for _, a := range l.artifacts(Python, target) {
		digests = append(digests, a.SHA256)
	}
	full["artifacts"] = digests
	identity := func(python string) string {
		withInterpreter := maps.Clone(full)
		withInterpreter["interpreter"] = python
		data, _ := json.Marshal(withInterpreter)
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:])
	}
	current := func(python string) (string, bool, error) {
		if python == "" {
			return "", false, nil
		}
		record, err := selected(root)
		if err != nil {
			return "", false, err
		}
		got, ok, err := selectedPython(name, root)
		if err != nil || !ok || record["inputs"] != identity(python) {
			return "", false, err
		}
		if executable != "" {
			if _, has, err := tool(got, executable); err != nil || !has {
				return "", false, err
			}
		}
		return got, true, nil
	}
	base := func() (string, error) {
		_, python, found, err := h.toolchain(ctx, cfg, false, false, nil)
		if err != nil || !found {
			return "", err
		}
		return fsx.Resolved(python), nil
	}
	python, err := base()
	if err != nil {
		return "", err
	}
	if existing, ok, err := current(python); err != nil || ok {
		return existing, err
	}
	if !explicit && !h.LazyAllowed(cfg) {
		return "", refuseLazy(ctx, name, "a missing or outdated Python environment", false)
	}
	if !explicit {
		if err := agreeTo(ctx, name, name, name+": Python environment"); err != nil {
			return "", err
		}
	}
	release, err := fsx.Lock(ctx, filepath.Join(root, installLock), -1)
	if err != nil {
		return "", err
	}
	defer release()
	if python, err = base(); err != nil {
		return "", err
	}
	if existing, ok, err := current(python); err != nil || ok {
		return existing, err
	}
	if python == "" {
		_, bin, _, err := h.toolchain(ctx, cfg, true, explicit, r)
		if err != nil {
			return "", err
		}
		python = fsx.Resolved(bin)
	}
	if err := h.headroom(root, name, reporter(r)); err != nil {
		return "", err
	}
	generation := filepath.Join(root, "gen-"+strs.Random(16))
	if err := os.Mkdir(generation, 0o777); err != nil {
		return "", err
	}
	got, err := func() (string, error) {
		got, err := build(generation, python)
		if err != nil {
			return "", err
		}
		if executable != "" {
			if _, has, err := tool(got, executable); err != nil {
				return "", err
			} else if !has {
				return "", Failure(name, "installed requirements do not provide "+executable, "")
			}
		}
		selection := map[string]any{"generation": filepath.Base(generation), "inputs": identity(python)}
		maps.Copy(selection, record)
		return got, writeJSON(filepath.Join(root, "active.json"), selection)
	}()
	if err != nil {
		removeQuiet(generation)
		return "", err
	}
	return got, nil
}

// rebuildHeadroom is the free space a new environment generation needs beyond what the shared uv cache already holds: its bytecode,
// the build's temporary files, and the first writes of whatever runs from it.
const rebuildHeadroom = 256 << 20

// headroom refuses to start a generation build on a volume too full to finish it. When the volume is that full, the shared uv cache
// is deleted first: nothing reads it outside a build, every generation holds its own copies of its files, and it refills on demand.
func (h *Packages) headroom(root, name string, r Reporter) error {
	free, _, ok := fsx.Disk(filepath.Dir(root))
	if !ok || free >= rebuildHeadroom {
		return nil
	}
	if fsx.IsDir(h.uvCache()) {
		r.Line(fmt.Sprintf("Only %s is free, so the Python package cache is deleted to make room.", strs.Size(float64(free))), ToneWarn)
		if err := removeTree(h.uvCache()); err != nil {
			return err
		}
		if free, _, ok = fsx.Disk(filepath.Dir(root)); !ok || free >= rebuildHeadroom {
			return nil
		}
	}
	return Failure(name, fmt.Sprintf("Only %s is free on the disk holding %s, and building a Python environment needs at least %s.",
		strs.Size(float64(free)), root, strs.Size(rebuildHeadroom)), "Free disk space, then try again.")
}

// probeImports imports each module in the interpreter, isolated from the caller's environment, so a set whose packages installed but
// cannot load (a missing shared library, a broken native extension) is caught before it is selected.
func probeImports(ctx context.Context, python string, modules []string, env map[string]string) error {
	if len(modules) == 0 {
		return nil
	}
	quoted, _ := json.Marshal(modules)
	script := "import importlib, json, sys\nfor name in json.loads(sys.argv[1]):\n    importlib.import_module(name)\n"
	out, err := run(ctx, command{argv: []string{python, "-I", "-c", script, string(quoted)}, env: env, timeout: 2 * time.Minute})
	if err != nil {
		return err
	}
	if out.code != 0 {
		said := strings.TrimSpace(out.stderr)
		if lines := strings.Split(said, "\n"); len(lines) > 0 {
			said = lines[len(lines)-1]
		}
		return fmt.Errorf("importing %s failed: %s", strs.And(modules), said)
	}
	return nil
}

// invalid represents an invalid environment request error.
type invalid string

func (e invalid) Error() string { return string(e) }

// EnvironmentOptions configures an isolated side Python environment.
type EnvironmentOptions struct {
	// Simple directory name under the profile's environments folder.
	Name string
	// Pinned or bounded PEP 508 requirement specifiers.
	Requirements []string
	// Python sets whose requirements the environment also installs.
	Sets []string
	// Directory of a project whose locked dependencies (pyproject.toml and uv.lock) the environment installs instead, without the
	// project itself. Any edit to either file selects a fresh generation.
	Project string
	// Optional dependency extras and dependency groups of Project installed as well.
	Extras, Groups []string
	// Bypasses LazyInstalls when user-initiated.
	Explicit bool
	// Overall resolution and install timeout (defaults to 30m).
	Timeout time.Duration
	// Optional executable expected alongside the interpreter.
	Executable string
	Report     Reporter
}

// environmentsDir returns the directory for the active profile's side environments.
func environmentsDir(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "environments")
}

// environmentRoot returns the directory path for a named side environment.
func environmentRoot(cfg *config.Config, name string) (string, error) {
	if !simpleName().MatchString(name) {
		return "", invalid("environment name must be a simple package name")
	}
	return filepath.Join(environmentsDir(cfg), name), nil
}

// Environment ensures an isolated side environment for the active profile and returns its Python path.
func (h *Packages) Environment(ctx context.Context, cfg *config.Config, opts EnvironmentOptions) (string, error) {
	root, err := environmentRoot(cfg, opts.Name)
	if err != nil {
		return "", err
	}
	if opts.Project != "" {
		if len(opts.Sets) > 0 || len(opts.Requirements) > 0 {
			return "", invalid("a locked project environment installs only the project's locked dependencies, so it takes no sets or requirements")
		}
		return h.projectEnvironment(ctx, cfg, root, opts)
	}
	if len(opts.Extras) > 0 || len(opts.Groups) > 0 {
		return "", invalid("extras and dependency groups belong to a locked project, so give the project they come from")
	}
	for _, name := range opts.Sets {
		e, ok := h.extra(name)
		if !ok {
			return "", h.unknownExtra(name)
		}
		opts.Requirements = append(slices.Clone(opts.Requirements), e.Requires...)
	}
	return h.environmentAt(ctx, cfg, root, opts)
}

// environmentAt creates or reuses an isolated venv generation at root.
func (h *Packages) environmentAt(ctx context.Context, cfg *config.Config, root string, opts EnvironmentOptions) (string, error) {
	if len(opts.Requirements) == 0 {
		return "", invalid("an isolated environment needs a nonempty sequence of requirements")
	}
	var requirements []string
	for _, req := range opts.Requirements {
		if req = strs.Line(req); req != "" && !slices.Contains(requirements, req) {
			requirements = append(requirements, req)
		}
	}
	slices.Sort(requirements)
	if opts.Executable != "" {
		if _, _, err := tool(filepath.Join("unused", "python"), opts.Executable); err != nil {
			return "", err
		}
	}
	build := func(generation, python string) (string, error) {
		if err := os.WriteFile(filepath.Join(generation, "pyproject.toml"), sideProject(requirements), 0o666); err != nil {
			return "", err
		}
		if previous, err := selected(root); err == nil && len(previous) > 0 {
			if seed := filepath.Join(root, previous["generation"].(string), "uv.lock"); fsx.IsFile(seed) {
				if data, err := os.ReadFile(seed); err == nil {
					_ = os.WriteFile(filepath.Join(generation, "uv.lock"), data, 0o666)
				}
			}
		}
		return h.buildProject(ctx, cfg, generation, python, opts.Explicit, opts.Timeout, false, opts.Report)
	}
	inputs := map[string]any{"requirements": requirements}
	return h.generation(ctx, cfg, opts.Name, root, inputs, maps.Clone(inputs), build, opts.Explicit, opts.Executable, opts.Report)
}

// projectEnvironment makes an isolated environment of a project's locked dependencies current at root. The project is never
// installed or modified, and the identity covers the bytes of its manifest and lock.
func (h *Packages) projectEnvironment(ctx context.Context, cfg *config.Config, root string, opts EnvironmentOptions) (string, error) {
	project, err := filepath.Abs(opts.Project)
	if err != nil {
		return "", err
	}
	manifests := map[string]any{}
	var manifest []byte
	for _, name := range []string{"pyproject.toml", "uv.lock"} {
		data, err := os.ReadFile(filepath.Join(project, name))
		if err != nil {
			return "", invalid("a locked project environment needs " + filepath.Join(project, name))
		}
		if name == "pyproject.toml" {
			manifest = data
		}
		sum := sha256.Sum256(data)
		manifests[name] = hex.EncodeToString(sum[:])
	}
	var doc struct {
		Project struct {
			Name string `toml:"name"`
		} `toml:"project"`
	}
	if err := toml.Unmarshal(manifest, &doc); err != nil || strings.TrimSpace(doc.Project.Name) == "" {
		return "", invalid("the locked project's pyproject.toml in " + project + " names no project")
	}
	extras, groups := slices.Sorted(slices.Values(strs.Unique(opts.Extras))), slices.Sorted(slices.Values(strs.Unique(opts.Groups)))
	build := func(generation, python string) (string, error) {
		e, err := h.pyenv(ctx, cfg, filepath.Join(generation, "venv"), nil, opts.Explicit, opts.Report)
		if err != nil {
			return "", err
		}
		e.python = python
		if err := e.create(ctx); err != nil {
			return "", err
		}
		// With every workspace member selected, uv has no single project for --no-install-project to drop, so the root is also named
		// explicitly. The members and every dependency still install.
		args := []string{"sync", "--frozen", "--all-packages", "--python", e.python, "--no-install-project", "--no-install-package",
			doc.Project.Name}
		if compileBytecode() {
			args = append(args, "--compile-bytecode")
		}
		for _, extra := range extras {
			args = append(args, "--extra", extra)
		}
		for _, group := range groups {
			args = append(args, "--group", group)
		}
		r, err := e.recovering(ctx, "sync", func() (uvResult, error) { return e.run(ctx, args, project, cmp.Or(opts.Timeout, defaultUVTimeout)) })
		if err != nil {
			return "", err
		}
		if r.code != 0 {
			return "", classify("sync", r)
		}
		if err := e.check(ctx); err != nil {
			return "", err
		}
		return e.executable(), nil
	}
	inputs := map[string]any{"project": project, "manifests": manifests, "extras": extras, "groups": groups}
	return h.generation(ctx, cfg, opts.Name, root, inputs, maps.Clone(inputs), build, opts.Explicit, opts.Executable, opts.Report)
}

// sideProject generates a minimal pyproject.toml for resolving side environment requirements.
func sideProject(requirements []string) []byte {
	deps, _ := json.Marshal(requirements)
	return []byte("[project]\nname = \"icebath-side-environment\"\nversion = \"0\"\nrequires-python = \">=3.11\"\ndependencies = " + string(deps) +
		"\n[tool.uv]\npackage = false\n")
}

// buildProject initializes, locks, syncs, and checks a generation venv, removing it on failure.
func (h *Packages) buildProject(ctx context.Context, cfg *config.Config, project, python string, explicit bool, timeout time.Duration, upgrade bool,
	r Reporter) (string, error) {
	venv := filepath.Join(project, "venv")
	if fsx.Lexists(venv) {
		return "", fmt.Errorf("environment directory %s already exists", venv)
	}
	e, err := h.pyenv(ctx, cfg, venv, nil, explicit, r)
	if err != nil {
		return "", err
	}
	e.python = python
	err = func() error {
		if err := e.create(ctx); err != nil {
			return err
		}
		if err := e.lock(ctx, project, upgrade, timeout); err != nil {
			return err
		}
		if err := e.sync(ctx, project, timeout); err != nil {
			return err
		}
		return e.check(ctx)
	}()
	if err != nil {
		removeQuiet(venv)
		return "", err
	}
	return e.executable(), nil
}

// healthy reports whether venv has a valid Python binary, pyvenv.cfg, and base Python directory.
func healthy(venv string) bool {
	if !fsx.IsFile(venvPython(venv)) {
		return false
	}
	data, err := os.ReadFile(filepath.Join(venv, "pyvenv.cfg"))
	if err != nil {
		return false
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		if key, value, ok := strings.Cut(scanner.Text(), "="); ok && strings.TrimSpace(key) == "home" {
			return fsx.IsDir(strings.TrimSpace(value))
		}
	}
	return true
}
