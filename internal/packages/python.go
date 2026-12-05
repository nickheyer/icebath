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
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

var (
	simpleName     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	generationName = regexp.MustCompile(`^gen-[0-9a-f]{32}$`)
	separators     = regexp.MustCompile(`[-_.]+`)
)

const (
	defaultUVTimeout = 30 * time.Minute
	// Rounds of removing corrupt cached packages before an install gives up
	cacheRounds = 3
)

// Name failures of the Python environments are given
const pythonEnvironment = "Python environment"

// Remedies the uv failures name
const (
	retryDownloadRemedy = "Check that this computer can reach the address in the error, including through any proxy it uses, then try again."
	timeoutHint         = "If your network needs a package mirror, set index-url in pip.conf. On a slow connection, raise UV_HTTP_TIMEOUT."
	undatedHint         = "The package index did not say when packages were uploaded, and icebath needs that to skip releases younger than 3 days. " +
		"Use https://pypi.org/simple, or a mirror that says when packages were uploaded, in pip.conf index-url or UV_INDEX_URL, then try again."
	compilerRemedy = "%s. Install a C and C++ compiler, such as with `sudo apt install build-essential` on Debian, Ubuntu or WSL, " +
		"`sudo dnf install gcc gcc-c++` on Fedora or `xcode-select --install` on macOS, or point CC and CXX at one, then try again."
)

// Name a dependency set or extra is matched by: separator runs folded to one dash, lower case
func extraKey(name string) string {
	return strings.ToLower(separators.ReplaceAllString(name, "-"))
}

// Pinned uv and Python, installed first when realize is set. Found false when they are not there and realize is not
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
			return "", "", false, Failure(name, "It installed, but its program is not where icebath looks for it.", "Choose Check in /programs, which installs it again.")
		}
		binaries[name] = got.Binary
	}
	return binaries[UV], binaries[Python], true, nil
}

// One environment uv builds and installs into on the package manager's toolchain
type pyenv struct {
	uv     string
	python string
	dest   string
	cache  string
	env    map[string]string
	report Reporter
	// Folder the whole output of a failed step is kept in
	logs string
	// Its uv runs say all they do, which the log of a failure keeps
	verbose bool
}

// Environment at dest on the pinned toolchain, installed first when it is not, its uv runs taking base, the profile's own environment as its
// commands get it when nil, and the pinned interpreter given build defaults this machine can run
func (h *Packages) pyenv(ctx context.Context, cfg *config.Config, dest string, base map[string]string, explicit bool, r Reporter) (*pyenv, error) {
	uvBin, python, _, err := h.toolchain(ctx, cfg, true, explicit, r)
	if err != nil {
		return nil, err
	}
	if base == nil {
		base = h.spawned(cfg)
	}
	env, err := uvBase(base)
	if err != nil {
		return nil, err
	}
	for k, v := range buildDefaults(python, env) {
		if _, set := env[k]; !set {
			env[k] = v
		}
	}
	return &pyenv{uv: uvBin, python: python, dest: dest, cache: h.uvCache(), env: env, report: r, logs: h.logsDir(cfg), verbose: verbose(cfg)}, nil
}

// Environment of a uv child from base: none of its interpreter, project or cache choices, its index and transport settings kept and its pip
// ones translated
func uvBase(base map[string]string) (map[string]string, error) {
	env := map[string]string{}
	for k, v := range base {
		if !strings.HasPrefix(k, "PYTHON") && k != "VIRTUAL_ENV" && (!strings.HasPrefix(k, "UV_") || forwarded(k)) {
			env[k] = v
		}
	}
	bridged, err := bridgedIndex(base)
	if err != nil {
		return nil, err
	}
	maps.Copy(env, bridged)
	return env, nil
}

// uv settings that reach uv: where packages come from and how they travel
var uvForwarded = map[string]bool{
	"UV_INDEX_URL": true, "UV_EXTRA_INDEX_URL": true, "UV_DEFAULT_INDEX": true, "UV_INDEX": true, "UV_NO_INDEX": true, "UV_FIND_LINKS": true,
	"UV_INDEX_STRATEGY": true, "UV_KEYRING_PROVIDER": true, "UV_NATIVE_TLS": true, "UV_INSECURE_HOST": true, "UV_HTTP_TIMEOUT": true,
}

func forwarded(key string) bool { return uvForwarded[key] || strings.HasPrefix(key, "UV_INDEX_") }

// Settings that redirect where packages resolve from, left out of a relock so it resolves from the public index
func redirect(key string) bool {
	switch key {
	case "UV_NATIVE_TLS", "UV_INSECURE_HOST", "UV_HTTP_TIMEOUT":
		return false
	}
	return forwarded(key)
}

// uv's index settings from those of the environment, its pip PIP_INDEX_URL and pip.conf index-url standing in when it sets none for uv
func bridgedIndex(env map[string]string) (map[string]string, error) {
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
			if index, err = pipConfIndex(env); err != nil {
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

// index-url of the global section of pip's config files, later files winning
func pipConfIndex(env map[string]string) (string, error) {
	home, _ := os.UserHomeDir()
	explicit := env["PIP_CONFIG_FILE"]
	if explicit == os.DevNull {
		return "", nil
	}
	// The machine's files, then the user's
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
	// pip reads none of the user's files once the file its variable names is there
	if explicit == "" || !fsx.IsFile(explicit) {
		files = append(files, user...)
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
				if key, value, ok := strings.Cut(line, "="); ok && strings.EqualFold(strings.TrimSpace(key), "index-url") {
					index = strings.TrimSpace(value)
				} else if key, value, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(key), "index-url") {
					index = strings.TrimSpace(value)
				}
			}
		}
	}
	return index, nil
}

var gccFamily = map[string]string{"clang": "gcc", "clang++": "g++"}

// Build variables the pinned interpreter recorded at its own build that this machine lacks, replaced by what it has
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
	for _, pair := range [][2]string{{"CC", "LDSHARED"}, {"CXX", "LDCXXSHARED"}} {
		compiler, linker := pair[0], pair[1]
		recordedCommand := recorded[compiler]
		program, _, _ := strings.Cut(recordedCommand, " ")
		substitute, known := gccFamily[program]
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

// What a uv run said and how it ended, and the file keeping all it said when it failed
type uvResult struct {
	code   int
	output string
	log    string
}

// Labels of the uv steps a user watches
var uvLabels = map[string]string{"sync": "Installing Python dependencies", "lock": "Working out Python dependencies", "pip install": "Installing Python packages",
	"venv": "Making the Python environment", "cache": "Clearing damaged Python downloads"}

// What the uv steps a user watches say once they succeed
var uvDone = map[string]string{"sync": "Installed Python dependencies", "lock": "Worked out Python dependencies", "pip install": "Installed Python packages",
	"venv": "Made the Python environment", "cache": "Cleared the damaged Python downloads"}

// What a failed uv step is called in the sentence that says so, the step itself when it has no label
func uvStep(stage string) string {
	if label, ok := uvLabels[stage]; ok {
		return label
	}
	return "Running uv " + stage
}

// Runs one uv command isolated from the user's uv config, a status naming its step while it runs. All it said is kept in a log when it
// fails
func (e *pyenv) run(ctx context.Context, args []string, dir string, timeout time.Duration) (uvResult, error) {
	env := maps.Clone(e.env)
	env["UV_PYTHON"], env["UV_PROJECT_ENVIRONMENT"], env["UV_CACHE_DIR"], env["UV_PYTHON_DOWNLOADS"] = e.python, e.dest, e.cache, "never"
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
	if len(args) > 1 && uvLabels[args[0]+" "+args[1]] != "" {
		stage = args[0] + " " + args[1]
	}
	var step *liveStep
	if e.report != nil {
		step = newLiveStep(e.report, uvLabels[stage], uvDone[stage])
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
	// The result keeps the last 20000 characters only for classify's marker matching. They are not shown, and the log keeps the full
	// output.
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

// A failure only of the optional bytecode compile after an install
func bytecodeFailure(r uvResult) bool {
	return r.code != 0 && strings.Contains(strings.ToLower(r.output), "failed to bytecode-compile")
}

// Interpreter inside the environment
func (e *pyenv) executable() string { return venvPython(e.dest) }

// Interpreter of a venv laid out for this platform
func venvPython(venv string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(venv, "Scripts", "python.exe")
	}
	return filepath.Join(venv, "bin", "python")
}

// Creates the venv at its final place, which nothing moves later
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

// Resolves a project's lock, every pin moved to its newest allowed when upgrading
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

// Installs a locked project into the environment, once more without bytecode compiling when only that failed
func (e *pyenv) sync(ctx context.Context, project string, timeout time.Duration) error {
	args := []string{"sync", "--frozen", "--all-packages", "--python", e.python, "--compile-bytecode"}
	r, err := e.recovering(ctx, "sync", func() (uvResult, error) {
		r, err := e.run(ctx, args, project, cmp.Or(timeout, defaultUVTimeout))
		if err != nil || !bytecodeFailure(r) {
			return r, err
		}
		reporter(e.report).Line("Compiling Python bytecode failed, so the install runs again without it. Modules compile the first time they are imported.", ToneDim)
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

// Checks the installed dependencies agree with each other
func (e *pyenv) check(ctx context.Context) error {
	quiet := *e
	quiet.report = nil
	r, err := quiet.run(ctx, []string{"pip", "check", "--no-config", "--color", "never", "--python", e.executable()}, filepath.Dir(e.dest), 60*time.Second)
	if err != nil {
		return err
	}
	if r.code != 0 {
		return &InstallError{Package: pythonEnvironment, Cause: "The installed Python packages do not agree with each other.", Remedy: usualRemedy, Log: r.log}
	}
	return nil
}

var (
	resolverMarkers = []string{"no solution found", "conflicting requirements", "conflicting urls", "because only the following versions",
		"and your pyproject depends on"}
	networkMarkers   = []string{"failed to fetch", "error sending request"}
	missingCompilers = []*regexp.Regexp{
		regexp.MustCompile(`No such file or directory: '([^']+)'`),
		regexp.MustCompile(`command '([^']+)' failed: No such file or directory`),
		regexp.MustCompile(`No CMAKE_(?:C|CXX)_COMPILER could be found`),
	}
	compilerName = regexp.MustCompile(`^(?:clang(?:\+\+)?|g?cc|g\+\+|c\+\+)(?:-[0-9.]+)?$`)
)

// A resolution that has no solution
type ConflictError struct{ *InstallError }

func (e *ConflictError) Unwrap() error { return e.InstallError }

// Install error of a failed uv step said plainly, its whole output in its log: no solution, a build that failed, the network, or the index
// missing upload times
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
		return failure(failed+" The package index did not say when packages were uploaded.", undatedHint)
	case contains(resolverMarkers):
		return &ConflictError{failure(uvStep(stage)+" failed, because the Python packages it needs can't all be installed together.", "")}
	case strings.Contains(lowered, "the build backend returned an error"):
		return failure(failed+" A package could not be built from its source.", compilerHint(r.output))
	case contains(networkMarkers):
		return failure(failed+" A download did not arrive.", retryDownloadRemedy)
	}
	return failure(fmt.Sprintf("%s It ended with exit code %d.", failed, r.code), "")
}

// Remedy of a build that found no compiler, empty when that is not what failed
func compilerHint(output string) string {
	for _, pattern := range missingCompilers {
		for _, m := range pattern.FindAllStringSubmatch(output, -1) {
			if len(m) == 1 {
				return fmt.Sprintf(compilerRemedy, "This package compiles native code, and no compiler was found")
			}
			if compilerName.MatchString(filepath.Base(m[1])) {
				return fmt.Sprintf(compilerRemedy, "The build needs `"+m[1]+"`, which is not on your PATH")
			}
		}
	}
	return ""
}

// Runs an install and again after removing from the cache the packages whose cached copy it found corrupt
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
		reporter(e.report).Line(fmt.Sprintf("The downloaded copy of %s is damaged, so it is deleted and the install runs again.", strs.And(names)), ToneDim)
		if err := e.purge(ctx, names); err != nil {
			if ie, ok := errors.AsType[*InstallError](err); ok {
				return r, &InstallError{Package: ie.Package, Cause: fmt.Sprintf("%s Before that, %s failed.", sentenceAbout(ie.Cause, ie.Package),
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
		remedy := "Choose Check in /programs, which deletes damaged downloads, then try again."
		if subset(still, purged) {
			remedy = "The package source serves a broken file. Try again later."
		}
		return r, &InstallError{Package: pythonEnvironment, Cause: fmt.Sprintf("%s failed, because the downloaded copy of %s is still damaged after %s "+
			"was deleted.", uvStep(stage), strs.And(slices.Sorted(maps.Keys(still))), strs.And(slices.Sorted(maps.Keys(purged)))), Remedy: remedy, Log: r.log}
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

// Removes packages from the uv cache through uv, then deletes what uv left that still fails its checks
func (e *pyenv) purge(ctx context.Context, names []string) error {
	quiet := *e
	quiet.report = nil
	r, err := quiet.run(ctx, append([]string{"cache", "clean"}, names...), filepath.Dir(e.cache), 900*time.Second)
	if err != nil {
		if ie, ok := errors.AsType[*InstallError](err); ok {
			return &InstallError{Package: pythonEnvironment, Cause: "The damaged Python downloads could not be deleted. " + sentenceAbout(ie.Cause, ""),
				Remedy: "Stop other icebath installs, then try again.", Log: ie.Log}
		}
		return err
	}
	if r.code != 0 {
		return &InstallError{Package: pythonEnvironment, Cause: fmt.Sprintf("The damaged downloads for %s could not be deleted.", strs.And(names)),
			Remedy: usualRemedy, Log: r.log}
	}
	return removeCorrupt(e.cache, names)
}

// Selection of a generation root: the generation in use, the digest of what built it, and what it holds
type selection map[string]any

// Selection of a root, empty when none was made, refusing a damaged one
func selected(root string) (selection, error) {
	data, err := os.ReadFile(filepath.Join(root, "active.json"))
	if os.IsNotExist(err) {
		return selection{}, nil
	}
	unreadable := Failure(pythonEnvironment, "The record of which environment is in use in "+root+" cannot be read.", "")
	if err != nil {
		return nil, unreadable
	}
	var record selection
	if json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &record) != nil {
		return nil, unreadable
	}
	if generation, ok := record["generation"].(string); !ok || !generationName.MatchString(generation) {
		return nil, Failure(pythonEnvironment, "The record of which environment is in use in "+root+" is not valid.", "")
	}
	return record, nil
}

// Interpreter of the selected generation of a root, false when none is selected or it is gone
func selectedPython(name, root string) (string, bool, error) {
	record, err := selected(root)
	if err != nil || len(record) == 0 {
		return "", false, err
	}
	return pythonOf(name, root, record)
}

// Interpreter of the generation of a root the record read of it selects, false when it is gone
func pythonOf(name, root string, record selection) (string, bool, error) {
	venv := filepath.Join(root, record["generation"].(string), "venv")
	if !fsx.Inside(venv, root) {
		return "", false, Failure(name, "The environment in use points outside its folder.", "")
	}
	python := venvPython(venv)
	return python, fsx.IsFile(python) && fsx.IsFile(filepath.Join(venv, "pyvenv.cfg")), nil
}

// Program a named side environment of the profile installed beside the interpreter of its selected generation, never installing; false
// when the environment or the program is not there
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

// Program an environment installed beside its interpreter, false when it has none of the name
func tool(python, name string) (string, bool, error) {
	if !simpleName.MatchString(name) {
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

// Selects the generation of a root whose inputs match, building one at its final place only when none does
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
		return "", refuseLazy(ctx, name, "its own Python environment, which is missing or out of date", false)
	}
	if !explicit {
		if err := agreeTo(ctx, name, name, name+": its own Python environment"); err != nil {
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

// A request for an environment that can't be made as asked
type invalid string

func (e invalid) Error() string { return string(e) }

// What a side environment is to hold and where
type EnvironmentOptions struct {
	// Simple name of the environment, a folder under the profile's environments
	Name string
	// Bounded requirements to install, such as "pypdf==6.21.2"
	Requirements []string
	// A user asked for it, so the lazy install setting does not apply
	Explicit bool
	// Longest the resolution and install may take, half an hour when zero
	Timeout time.Duration
	// Program the requirements must install beside the interpreter, checked before the generation is selected
	Executable string
	Report     Reporter
}

// Folder of a profile's side environments
func environmentsDir(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "environments")
}

// Root of a named side environment
func environmentRoot(cfg *config.Config, name string) (string, error) {
	if !simpleName.MatchString(name) {
		return "", invalid("environment name must be a simple package name")
	}
	return filepath.Join(environmentsDir(cfg), name), nil
}

// Makes a named isolated environment of the profile hold the requirements, reusing the generation that already does, and returns its
// interpreter
func (h *Packages) Environment(ctx context.Context, cfg *config.Config, opts EnvironmentOptions) (string, error) {
	root, err := environmentRoot(cfg, opts.Name)
	if err != nil {
		return "", err
	}
	return h.environmentAt(ctx, cfg, root, opts)
}

// Makes the side environment at root hold the requirements, reusing the generation that already does, and returns its interpreter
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

// Project file of a side environment holding the requirements, which uv resolves and installs without building a package of its own
func sideProject(requirements []string) []byte {
	deps, _ := json.Marshal(requirements)
	return []byte("[project]\nname = \"icebath-side-environment\"\nversion = \"0\"\nrequires-python = \">=3.11\"\ndependencies = " + string(deps) +
		"\n[tool.uv]\npackage = false\n")
}

// Builds the project of a generation into its venv: resolved, synced and checked, the venv removed again when any step fails
func (h *Packages) buildProject(ctx context.Context, cfg *config.Config, project, python string, explicit bool, timeout time.Duration, upgrade bool,
	r Reporter) (string, error) {
	venv := filepath.Join(project, "venv")
	if fsx.Lexists(venv) {
		return "", fmt.Errorf("The environment folder %s already exists.", venv)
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

// Whether a venv still runs: its interpreter, its config and the interpreter it was made from are there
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
