package packages

import (
	"archive/tar"
	"archive/zip"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
	"github.com/pelletier/go-toml/v2"
)

// releaseEnvironment maps a uv marker string to matching icebath targets.
type releaseEnvironment struct {
	marker  string
	targets []string
}

// Supported targets in uv marker syntax.
var releaseEnvironments = []releaseEnvironment{
	{"platform_machine == 'x86_64' and sys_platform == 'linux'", []string{"linux-x64", "linux-x64-musl"}},
	{"platform_machine == 'aarch64' and sys_platform == 'linux'", []string{"linux-arm64", "linux-arm64-musl", Bionic}},
	{"platform_machine == 'x86_64' and sys_platform == 'darwin'", []string{"darwin-x64"}},
	{"platform_machine == 'arm64' and sys_platform == 'darwin'", []string{"darwin-arm64"}},
	{"platform_machine == 'AMD64' and sys_platform == 'win32'", []string{"win32-x64"}},
	{"platform_machine == 'ARM64' and sys_platform == 'win32'", []string{"win32-arm64"}},
}

var (
	failedSplit  = lazyRegexp(`for split \(markers: ([^)]*)\)`)
	missingWheel = lazyRegexp("([A-Za-z0-9][A-Za-z0-9_.-]*)(?:\\{[^}]*\\})?((?:[<>=!~][^ ]*)?) has no (?:`[^`]*`-compatible wheels|wheels with a matching [a-zA-Z ]+tag)")
)

// Build tools fetched from PyPI when missing locally, hidden from build-dependency introspection.
var indexBuildTools = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"cmake": true, "cmake3": true, "ninja": true, "ninja-build": true, "patchelf": true}
})

// File extensions and manifests indicating native code compilation in an sdist.
var (
	nativeSuffixes = []string{".c", ".cc", ".cpp", ".cxx", ".pyx", ".rs", ".cu", ".f", ".f90"}
	nativeFiles    = sync.OnceValue(func() map[string]bool {
		return map[string]bool{"Cargo.toml": true, "CMakeLists.txt": true, "meson.build": true}
	})
)

// relocking stores shared state while re-resolving Python extras across all platforms.
type relocking struct {
	h      *Packages
	ctx    context.Context
	uv     string
	python string
	// Profile environment with index redirects stripped.
	env map[string]string
	// Profile environment used for sdist downloads.
	network  httpx.Env
	short    string
	dir      string
	sdists   map[string]string
	requires map[string][]string
	shadow   string
	// Directory for failure logs.
	logs string
}

// relock re-resolves Python sets across all targets using pinned uv and updates extras.json.
func (h *Packages) relock(ctx context.Context, cfg *config.Config, names []string, r Reporter) ([]string, error) {
	uvBin, python, _, err := h.toolchain(ctx, cfg, true, true, r)
	if err != nil {
		return nil, err
	}
	short, _, err := pinnedPython(h.lock())
	if err != nil {
		return nil, err
	}
	env, err := uvBase(h.spawned(cfg), python)
	if err != nil {
		return nil, err
	}
	maps.DeleteFunc(env, func(k, _ string) bool { return redirect(k) })
	env["UV_PYTHON"], env["UV_CACHE_DIR"], env["UV_PYTHON_DOWNLOADS"] = python, h.uvCache(), "never"
	scratch, err := os.MkdirTemp("", "pm-extras-lock-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(scratch)
	path := h.extrasPath()
	release, err := lockDocument(ctx, path)
	if err != nil {
		return nil, err
	}
	defer release()
	run := &relocking{h: h, ctx: ctx, uv: uvBin, python: python, env: env, network: cfg.Getenv, short: short, dir: scratch, sdists: map[string]string{},
		requires: map[string][]string{}, logs: h.logsDir(cfg)}
	doc := extrasDoc{Schema: 1, Python: short, Extras: map[string]*Extra{}}
	if before := h.relocked(); before.Python == short {
		maps.Copy(doc.Extras, before.Extras)
	}
	_, declared := h.index()
	all := slices.Sorted(maps.Keys(declared))
	if len(names) == 0 || slices.ContainsFunc(all, func(name string) bool {
		_, kept := doc.Extras[name]
		return !kept && declared[name].Python != short
	}) {
		names = all
	}
	var moved []string
	for _, name := range names {
		entry := *declared[name]
		r.Status(fmt.Sprintf("Resolving the Python packages for %s...", entry.Title))
		if err := run.lockExtra(name, &entry); err != nil {
			failure := Failure(entry.Title, fmt.Sprintf("Could not resolve Python packages for Python %s. %s", short, sentenceAbout(err.Error(), "")), "none")
			if ie, ok := errors.AsType[*InstallError](err); ok {
				failure.Cause, failure.Log = fmt.Sprintf("Could not resolve Python packages for Python %s. %s", short, sentenceAbout(ie.Cause, "")), ie.Log
			}
			return nil, failure
		}
		line := fmt.Sprintf("%s resolved to %s", entry.Title, strs.Count(len(entry.Packages), "Python package"))
		if len(entry.BuildDeps) > 0 {
			line += fmt.Sprintf(" and %s", strs.Count(len(entry.BuildDeps), "build requirement"))
		}
		line += "."
		if len(entry.Unsupported) > 0 {
			line += " Unsupported on " + strs.Or(slices.Sorted(maps.Keys(entry.Unsupported))) + "."
		}
		r.Line(line, ToneDetail)
		previous := declared[name]
		if got, ok := doc.Extras[name]; ok {
			previous = got
		}
		if !reflect.DeepEqual(previous.Packages, entry.Packages) || !reflect.DeepEqual(previous.BuildDeps, entry.BuildDeps) {
			moved = append(moved, name)
		}
		doc.Extras[name] = &entry
	}
	r.Status("")
	encoded, err := json.MarshalIndent(doc, "", " ")
	if err != nil {
		return nil, err
	}
	encoded = append(encoded, '\n')
	if current, err := os.ReadFile(path); err == nil && string(current) == string(encoded) {
		return moved, nil
	}
	if err := fsx.Write(path, encoded, 0o600); err != nil {
		return nil, err
	}
	return moved, nil
}

// resetExtra removes a user override from extras.json if present for the built-in Python version. A relock holds the file's lock while
// it resolves, so the wait for that lock ends when ctx ends.
func (h *Packages) resetExtra(ctx context.Context, name string) (bool, error) {
	path := h.extrasPath()
	release, err := lockDocument(ctx, path)
	if err != nil {
		return false, err
	}
	defer release()
	doc := h.relocked()
	_, declared := h.index()
	e, ok := declared[name]
	if _, reworked := doc.Extras[name]; !ok || !reworked || doc.Python != e.Python {
		return false, nil
	}
	delete(doc.Extras, name)
	if len(doc.Extras) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return false, err
		}
		return true, nil
	}
	encoded, err := json.MarshalIndent(doc, "", " ")
	if err != nil {
		return false, err
	}
	return true, fsx.Write(path, append(encoded, '\n'), 0o600)
}

// extraProject generates a temporary pyproject.toml for multi-platform uv lock.
func extraProject(name, short string, e *Extra, environments []releaseEnvironment) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[project]\nname = %s\nversion = \"0\"\nrequires-python = %s\ndependencies = [\n", tomlQuote("icebath-extra-"+name), tomlQuote("=="+short+".*"))
	for _, req := range e.Requires {
		fmt.Fprintf(&b, "  %s,\n", tomlQuote(req))
	}
	b.WriteString("]\n\n[tool.uv]\npackage = false\nenvironments = [\n")
	for _, env := range environments {
		fmt.Fprintf(&b, "  %s,\n", tomlQuote(env.marker))
	}
	b.WriteString("]\n")
	indexes := map[string]string{}
	urls := map[string]bool{}
	for _, s := range e.Sources {
		urls[s.Index] = true
	}
	for i, index := range slices.Sorted(maps.Keys(urls)) {
		indexes[index] = fmt.Sprintf("extra-index-%d", i)
		fmt.Fprintf(&b, "\n[[tool.uv.index]]\nname = %s\nurl = %s\nexplicit = true\n", tomlQuote(indexes[index]), tomlQuote(index))
	}
	if len(e.Sources) > 0 {
		b.WriteString("\n[tool.uv.sources]\n")
		for _, pkg := range slices.Sorted(maps.Keys(e.Sources)) {
			s := e.Sources[pkg]
			fmt.Fprintf(&b, "%s = [{ index = %s", tomlQuote(pkg), tomlQuote(indexes[s.Index]))
			if s.Marker != "" {
				fmt.Fprintf(&b, ", marker = %s", tomlQuote(s.Marker))
			}
			b.WriteString(" }]\n")
		}
	}
	return b.String()
}

// uvRun executes uv in dir with user configuration disabled.
func (r *relocking) uvRun(dir string, timeout time.Duration, args ...string) (result, error) {
	return run(r.ctx, command{argv: append(append([]string{r.uv}, args...), "--no-config"), dir: dir, env: r.env, timeout: timeout})
}

// failed wraps a relock step failure as an InstallError with a saved log.
func (r *relocking) failed(step, said string) error {
	return &InstallError{Package: pythonEnvironment, Cause: step + " failed.", Remedy: "none", Log: keepLog(r.logs, "relock", said)}
}

// resolve locks e across all supported platforms, dropping incompatible splits with reasons.
func (r *relocking) resolve(name string, e *Extra) ([]Locked, map[string]string, error) {
	scratch, err := os.MkdirTemp(r.dir, "resolve-")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(scratch)
	environments := slices.Clone(releaseEnvironments)
	unsupported := map[string]string{}
	splitPattern, wheelPattern := failedSplit(), missingWheel()
	for {
		if err := os.WriteFile(filepath.Join(scratch, "pyproject.toml"), []byte(extraProject(name, r.short, e, environments)), 0o666); err != nil {
			return nil, nil, err
		}
		out, err := r.uvRun(scratch, 30*time.Minute, "lock")
		if err != nil {
			return nil, nil, err
		}
		if out.code == 0 {
			break
		}
		stderr := strs.Line(out.stderr)
		m := splitPattern.FindStringSubmatch(stderr)
		if m == nil {
			return nil, nil, r.failed("Resolving Python packages", out.stderr+out.stdout)
		}
		kept := environments[:0]
		dropped := false
		for _, env := range environments {
			if env.marker != m[1] {
				kept = append(kept, env)
				continue
			}
			dropped = true
			reason := "no version of its requirements installs on this platform"
			if all := wheelPattern.FindAllStringSubmatch(stderr, -1); len(all) > 0 {
				last := all[len(all)-1]
				reason = last[1] + last[2] + " has no wheel for this platform under Python " + r.short
			}
			for _, target := range env.targets {
				unsupported[target] = reason
			}
		}
		if !dropped || len(kept) == 0 {
			return nil, nil, r.failed("Resolving Python packages", out.stderr+out.stdout)
		}
		environments = kept
	}
	out, err := r.uvRun(scratch, 30*time.Minute, "export", "--frozen", "--format", "pylock.toml", "--no-emit-project", "--no-header", "-o", "pylock.toml")
	if err != nil {
		return nil, nil, err
	}
	if out.code != 0 {
		return nil, nil, r.failed("Exporting Python packages", out.stderr+out.stdout)
	}
	text, err := os.ReadFile(filepath.Join(scratch, "pylock.toml"))
	if err != nil {
		return nil, nil, err
	}
	packages, err := readPylock(text, r.short)
	return packages, unsupported, err
}

// sourceBuilds returns packages requiring sdist compilation on target and marks missing ones unsupported.
func (r *relocking) sourceBuilds(packages []Locked, target string, unsupported map[string]string) ([]Locked, error) {
	_, full, err := pinnedPython(r.h.lock())
	if err != nil {
		return nil, err
	}
	env, err := markerEnv(target, r.short, full)
	if err != nil {
		return nil, err
	}
	var built []Locked
	for _, p := range packages {
		admitted, err := evalMarker(p.Marker, env)
		if err != nil {
			return nil, err
		}
		if !admitted {
			continue
		}
		served := slices.ContainsFunc(p.Wheels, func(w LockedFile) bool { return slices.Contains(wheelTargets(w.URL, r.short), target) })
		switch {
		case served:
		case p.Sdist != nil:
			built = append(built, p)
		default:
			unsupported[target] = p.Name + " " + p.Version + " has no wheel or source for this platform"
		}
	}
	return built, nil
}

// lockExtra resolves e, detects native source builds per target, and locks build dependencies.
func (r *relocking) lockExtra(name string, e *Extra) error {
	packages, unsupported, err := r.resolve(name, e)
	if err != nil {
		return err
	}
	e.Packages, e.Build = packages, map[string][]string{}
	compiled := map[string]bool{}
	built := map[string]Locked{}
	builtOn := map[string][]string{}
	for _, target := range Targets {
		if _, gone := unsupported[target]; gone {
			continue
		}
		sources, err := r.sourceBuilds(packages, target, unsupported)
		if err != nil {
			return err
		}
		if _, gone := unsupported[target]; gone {
			continue
		}
		for _, p := range sources {
			built[p.Name] = p
			builtOn[target] = append(builtOn[target], p.Name)
			native, seen := compiled[p.Name]
			if !seen {
				archive, err := r.fetchSdist(*p.Sdist)
				if err != nil {
					return err
				}
				if native, err = sdistCompiles(archive); err != nil {
					return err
				}
				compiled[p.Name] = native
			}
			if native {
				e.Build[target] = append(e.Build[target], p.Name)
			}
		}
	}
	e.BuildDeps = nil
	if len(built) > 0 {
		deps, gone, err := r.lockBuildDeps(name, built)
		if err != nil {
			return err
		}
		e.BuildDeps = deps
		for target, reason := range gone {
			if len(builtOn[target]) > 0 {
				unsupported[target] = "building " + strings.Join(builtOn[target], ", ") + " from source requires " + reason
			}
		}
	}
	for target := range unsupported {
		delete(e.Build, target)
	}
	e.Unsupported = unsupported
	if len(e.Build) == 0 {
		e.Build = nil
	}
	if len(e.Unsupported) == 0 {
		e.Unsupported = nil
	}
	return nil
}

// lockBuildDeps iteratively resolves transitive build dependencies for all source-built packages.
func (r *relocking) lockBuildDeps(name string, built map[string]Locked) ([]Locked, map[string]string, error) {
	requires, probed := map[string]bool{}, map[string]bool{}
	pending := built
	for {
		for _, key := range slices.Sorted(maps.Keys(pending)) {
			p := pending[key]
			probed[p.Name+"=="+p.Version] = true
			reqs, err := r.sdistBuildRequires(*p.Sdist)
			if err != nil {
				return nil, nil, fmt.Errorf("could not resolve build requirements for %s %s: %w", p.Name, p.Version, err)
			}
			for _, req := range reqs {
				requires[req] = true
			}
		}
		closure, unsupported, err := r.resolve(name+"-build", &Extra{Requires: slices.Sorted(maps.Keys(requires))})
		if err != nil {
			return nil, nil, err
		}
		pending = map[string]Locked{}
		for _, target := range Targets {
			if _, gone := unsupported[target]; gone {
				continue
			}
			sources, err := r.sourceBuilds(closure, target, unsupported)
			if err != nil {
				return nil, nil, err
			}
			for _, p := range sources {
				if !probed[p.Name+"=="+p.Version] {
					pending[p.Name] = p
				}
			}
		}
		if len(pending) == 0 {
			return closure, unsupported, nil
		}
	}
}

// Python helper querying PEP 517 get_requires_for_build_wheel.
const buildRequiresScript = `import importlib, json, sys
sys.path[:0] = sys.argv[2:]
module, _, attrs = sys.argv[1].partition(":")
backend = importlib.import_module(module)
for attr in filter(None, attrs.split(".")):
    backend = getattr(backend, attr)
hook = getattr(backend, "get_requires_for_build_wheel", None)
print(json.dumps(list(hook({}) if hook else [])))
`

// sdistBuildRequires extracts static and PEP 517 dynamic build requirements for an sdist.
func (r *relocking) sdistBuildRequires(f LockedFile) ([]string, error) {
	if cached, ok := r.requires[f.URL]; ok {
		return cached, nil
	}
	archive, err := r.fetchSdist(f)
	if err != nil {
		return nil, err
	}
	work, err := os.MkdirTemp(r.dir, "build-requires-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)
	source := filepath.Join(work, "source")
	if err := Extract(archive, source); err != nil {
		return nil, err
	}
	if entries, err := os.ReadDir(source); err == nil && len(entries) == 1 && entries[0].IsDir() {
		source = filepath.Join(source, entries[0].Name())
	}
	requires := []string{"setuptools>=40.8.0"}
	backend := "setuptools.build_meta:__legacy__"
	var backendPath []string
	if text, err := os.ReadFile(filepath.Join(source, "pyproject.toml")); err == nil {
		var project struct {
			BuildSystem struct {
				Requires    *[]string `toml:"requires"`
				Backend     string    `toml:"build-backend"`
				BackendPath []string  `toml:"backend-path"`
			} `toml:"build-system"`
		}
		if err := toml.Unmarshal(text, &project); err != nil {
			return nil, err
		}
		if project.BuildSystem.Requires != nil {
			requires = *project.BuildSystem.Requires
		}
		backend = cmp.Or(project.BuildSystem.Backend, backend)
		for _, rel := range project.BuildSystem.BackendPath {
			backendPath = append(backendPath, filepath.Join(source, filepath.FromSlash(rel)))
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	venv := filepath.Join(work, "venv")
	runUV := func(args ...string) error {
		out, err := r.uvRun(work, 30*time.Minute, args...)
		if err != nil {
			return err
		}
		if out.code != 0 {
			return r.failed(uvStep(args[0]), out.stderr+out.stdout)
		}
		return nil
	}
	if err := runUV("venv", "--python", r.python, venv); err != nil {
		return nil, err
	}
	if len(requires) > 0 {
		if err := runUV(append([]string{"pip", "install", "--python", venvPython(venv)}, requires...)...); err != nil {
			return nil, err
		}
	}
	shadow, err := r.shadowPath()
	if err != nil {
		return nil, err
	}
	hookEnv := maps.Clone(r.env)
	hookEnv[pathKey(hookEnv)] = filepath.Dir(venvPython(venv)) + string(os.PathListSeparator) + shadow
	out, err := run(r.ctx, command{argv: append([]string{venvPython(venv), "-I", "-c", buildRequiresScript, backend}, backendPath...), dir: source, env: hookEnv,
		timeout: 10 * time.Minute})
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSpace(out.stdout), "\n")
	var dynamic []string
	if out.code != 0 || json.Unmarshal([]byte(lines[len(lines)-1]), &dynamic) != nil {
		return nil, r.failed("Querying build backend "+backend, out.stdout+"\n"+out.stderr)
	}
	all := append(slices.Clone(requires), dynamic...)
	r.requires[f.URL] = all
	return all, nil
}

// shadowPath creates a symlinked PATH directory excluding index-provided build tools.
func (r *relocking) shadowPath() (string, error) {
	if r.shadow != "" {
		return r.shadow, nil
	}
	dir := filepath.Join(r.dir, "shadow-path")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return "", err
	}
	buildTools := indexBuildTools()
	for _, bin := range filepath.SplitList(r.env[pathKey(r.env)]) {
		entries, err := os.ReadDir(bin)
		if err != nil {
			continue
		}
		for _, e := range entries {
			link := filepath.Join(dir, e.Name())
			if buildTools[strings.TrimSuffix(strings.ToLower(e.Name()), ".exe")] || e.IsDir() || fsx.Lexists(link) {
				continue
			}
			if err := os.Symlink(filepath.Join(bin, e.Name()), link); err != nil {
				return "", err
			}
		}
	}
	r.shadow = dir
	return dir, nil
}

// fetchSdist downloads and caches an sdist archive once per relock.
func (r *relocking) fetchSdist(f LockedFile) (string, error) {
	if path, ok := r.sdists[f.URL]; ok {
		return path, nil
	}
	path := filepath.Join(r.dir, fmt.Sprintf("sdist-%d-%s", len(r.sdists), filepath.Base(strings.SplitN(f.URL, "?", 2)[0])))
	if _, err := r.h.Download(r.network, []Source{{URL: f.URL, Dest: path, SHA256: f.SHA256}}).Run(r.ctx, nil); err != nil {
		return "", err
	}
	r.sdists[f.URL] = path
	return path, nil
}

// sdistCompiles reports whether an sdist archive contains native code or build manifests.
func sdistCompiles(path string) (bool, error) {
	native := func(name string) bool {
		base := filepath.Base(name)
		return nativeFiles()[base] || slices.ContainsFunc(nativeSuffixes, func(s string) bool { return strings.HasSuffix(strings.ToLower(base), s) })
	}
	if strings.HasSuffix(path, ".zip") {
		zr, err := zip.OpenReader(path)
		if err != nil {
			return false, err
		}
		defer zr.Close()
		return slices.ContainsFunc(zr.File, func(f *zip.File) bool { return native(f.Name) }), nil
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return false, err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if native(h.Name) {
			return true, nil
		}
	}
}

// readPylock parses exported pylock.toml entries, filtering wheels to supported targets.
func readPylock(text []byte, short string) ([]Locked, error) {
	type artifact struct {
		URL    string            `toml:"url"`
		Hashes map[string]string `toml:"hashes"`
	}
	var doc struct {
		Packages []struct {
			Name    string     `toml:"name"`
			Version string     `toml:"version"`
			Marker  string     `toml:"marker"`
			Index   string     `toml:"index"`
			Sdist   *artifact  `toml:"sdist"`
			Archive *artifact  `toml:"archive"`
			Wheels  []artifact `toml:"wheels"`
		} `toml:"packages"`
	}
	if err := toml.Unmarshal(text, &doc); err != nil {
		return nil, err
	}
	file := func(a *artifact) (*LockedFile, error) {
		if a.Hashes["sha256"] == "" {
			return nil, fmt.Errorf("locked file %s is missing a SHA-256 hash", a.URL)
		}
		return &LockedFile{URL: a.URL, SHA256: a.Hashes["sha256"]}, nil
	}
	var out []Locked
	for _, row := range doc.Packages {
		p := Locked{Name: row.Name, Version: row.Version, Marker: row.Marker}
		if row.Index != "https://pypi.org/simple" {
			p.Index = row.Index
		}
		if row.Sdist != nil {
			sdist, err := file(row.Sdist)
			if err != nil {
				return nil, err
			}
			p.Sdist = sdist
		}
		if row.Archive != nil {
			f, err := file(row.Archive)
			if err != nil {
				return nil, err
			}
			if strings.HasSuffix(f.URL, ".whl") {
				p.Wheels = append(p.Wheels, *f)
			} else {
				p.Sdist = f
			}
		}
		for i := range row.Wheels {
			f, err := file(&row.Wheels[i])
			if err != nil {
				return nil, err
			}
			if len(wheelTargets(f.URL, short)) > 0 {
				p.Wheels = append(p.Wheels, *f)
			}
		}
		slices.SortFunc(p.Wheels, func(a, b LockedFile) int { return strings.Compare(a.URL, b.URL) })
		out = append(out, p)
	}
	slices.SortStableFunc(out, func(a, b Locked) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}
