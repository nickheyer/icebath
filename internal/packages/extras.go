package packages

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum timeout for provisioning a Python extra, including source builds.
const extraTimeout = 90 * time.Minute

// Extra defines a named Python dependency set and its hash-pinned lock resolution.
type Extra struct {
	// Canonical name key.
	Name string `json:"-"`
	// User-facing title, description, owning feature, and the key of the settings section that configures that feature.
	Title   string   `json:"-"`
	About   string   `json:"-"`
	Feature string   `json:"-"`
	Section string   `json:"-"`
	Aliases []string `json:"aliases,omitempty"`
	// Module names used to verify installation.
	Anchors []string `json:"anchors"`
	// Top-level requirement specifiers.
	Requires []string `json:"requires"`
	// Custom package indexes mapped by package name.
	Sources map[string]Index `json:"sources,omitempty"`
	// Build tools required for source builds on this target.
	Tools []string `json:"tools,omitempty"`
	// Target-specific incompatibility reasons.
	Unsupported map[string]string `json:"unsupported,omitempty"`
	// Packages compiled from source on each target.
	Build map[string][]string `json:"build,omitempty"`
	// Resolved packages and build dependencies with pinned hashes.
	Packages  []Locked `json:"packages"`
	BuildDeps []Locked `json:"build_requires,omitempty"`
	// Target Python minor version for this resolution.
	Python string `json:"-"`
}

// Index is a package index a Python set takes a package from, and the environment marker that limits it.
type Index struct {
	Index  string `json:"index"`
	Marker string `json:"marker,omitempty"`
}

// Locked represents a single hash-pinned package in an extra resolution.
type Locked struct {
	Name    string       `json:"name"`
	Version string       `json:"version"`
	Marker  string       `json:"marker,omitempty"`
	Index   string       `json:"index,omitempty"`
	Wheels  []LockedFile `json:"wheels,omitempty"`
	Sdist   *LockedFile  `json:"sdist,omitempty"`
}

// LockedFile is one pinned wheel or source archive of a locked package, with its digest.
type LockedFile struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}

// extrasDoc stores embedded or user-updated extra resolutions for a Python minor version.
type extrasDoc struct {
	Schema int               `json:"schema"`
	Python string            `json:"python"`
	Extras map[string]*Extra `json:"extras"`
}

// Shown stores user-facing metadata for an extra.
type Shown struct {
	Title, About, Feature string
	// Section is the key of the settings section that configures the set's feature, or empty when none does.
	Section string
}

// Extras parses embedded extra resolutions and attaches user-facing metadata, panicking on mismatch.
func Extras(data []byte, shown map[string]Shown) []Extra {
	var doc extrasDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		panic("packages: embedded extras are invalid: " + err.Error())
	}
	var out []Extra
	for _, name := range slices.Sorted(maps.Keys(doc.Extras)) {
		words, ok := shown[name]
		if !ok {
			panic("packages: missing metadata for extra " + name)
		}
		e := *doc.Extras[name]
		e.Name, e.Python, e.Title, e.About, e.Feature, e.Section = name, doc.Python, words.Title, words.About, words.Feature, words.Section
		out = append(out, e)
	}
	if len(out) != len(shown) {
		panic("packages: metadata provided for unknown extra")
	}
	return out
}

// extrasPath returns the shared path to extras.json containing user-updated extra resolutions.
func (h *Packages) extrasPath() string {
	return filepath.Join(h.stateDir(), "extras.json")
}

// Memoized extras.json contents.
var keptRelocked kept[extrasDoc]

// relocked returns cached user-updated extra resolutions from extras.json.
func (h *Packages) relocked() extrasDoc {
	path := h.extrasPath()
	doc, err := keptRelocked.of(path, func() (extrasDoc, error) {
		var doc extrasDoc
		data, err := os.ReadFile(path)
		if err != nil {
			return extrasDoc{}, err
		}
		if json.Unmarshal(data, &doc) != nil {
			return extrasDoc{}, nil
		}
		return doc, nil
	})
	if err != nil {
		return extrasDoc{}
	}
	doc.Extras = maps.Clone(doc.Extras)
	return doc
}

// allExtras merges user-updated extra resolutions over embedded defaults.
func (h *Packages) allExtras() map[string]*Extra {
	return h.extrasOver(h.relocked())
}

// extrasOver overlays user extra resolutions onto declared embedded extras.
func (h *Packages) extrasOver(user extrasDoc) map[string]*Extra {
	_, declared := h.index()
	out := map[string]*Extra{}
	for name, e := range declared {
		merged := *e
		if got, ok := user.Extras[name]; ok && user.Python != "" {
			merged.Packages, merged.BuildDeps, merged.Build, merged.Unsupported, merged.Python = got.Packages, got.BuildDeps, got.Build, got.Unsupported,
				user.Python
		}
		out[name] = &merged
	}
	return out
}

// extra looks up an Extra by canonical name or alias.
func (h *Packages) extra(name string) (*Extra, bool) {
	key := extraKey(name)
	all := h.allExtras()
	if e, ok := all[key]; ok {
		return e, true
	}
	for _, canonical := range slices.Sorted(maps.Keys(all)) {
		if slices.ContainsFunc(all[canonical].Aliases, func(a string) bool { return extraKey(a) == key }) {
			return all[canonical], true
		}
	}
	return nil, false
}

// extraNames returns sorted canonical names of all registered extras.
func (h *Packages) extraNames() []string {
	return slices.Sorted(maps.Keys(h.allExtras()))
}

// unknownExtra returns a user-facing error for an unrecognized extra name.
func (h *Packages) unknownExtra(name string) *InstallError {
	return Failure(name, "Unknown program or Python set.", "/programs lists the programs.")
}

// pinnedPython returns the minor and full version strings of the pinned Python package.
func pinnedPython(l *lockfile) (string, string, error) {
	version, ok := l.version(Python)
	if !ok {
		return "", "", errors.New("No Python version is pinned. /programs pin " + Python + " <version> pins one.")
	}
	full, _, _ := strings.Cut(version, "+")
	// On Termux, strip the Debian epoch/revision to get the upstream Python version.
	if OnAndroid(CurrentTarget()) {
		full = termuxUpstream(full)
	}
	minor, ok := strs.MinorVersion(full)
	if !ok {
		return "", "", fmt.Errorf("The pinned Python version %s is invalid. /programs pin %s <version> pins another.", version, Python)
	}
	return minor, full, nil
}

// serving filters packages and wheel URLs to those compatible with target and Python version.
func (e *Extra) serving(packages []Locked, target, short, full string) ([]Locked, error) {
	env, err := markerEnv(target, short, full)
	if err != nil {
		return nil, err
	}
	var out []Locked
	for _, p := range packages {
		admitted, err := evalMarker(p.Marker, env)
		if err != nil {
			return nil, err
		}
		if !admitted {
			continue
		}
		kept := p
		kept.Wheels = nil
		for _, w := range p.Wheels {
			if slices.Contains(wheelTargets(w.URL, short), target) {
				kept.Wheels = append(kept.Wheels, w)
			}
		}
		out = append(out, kept)
	}
	return out, nil
}

// tomlQuote formats s as a TOML basic string.
func tomlQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s) + `"`
}

// pylock generates a target-specific pylock.toml document for uv.
func pylock(short string, packages []Locked) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "lock-version = \"1.0\"\ncreated-by = \"icebath\"\nrequires-python = %s\n", tomlQuote("=="+short+".*"))
	file := func(f LockedFile) string {
		return "{ url = " + tomlQuote(f.URL) + ", hashes = { sha256 = " + tomlQuote(f.SHA256) + " } }"
	}
	for _, p := range packages {
		fmt.Fprintf(&b, "\n[[packages]]\nname = %s\nversion = %s\n", tomlQuote(p.Name), tomlQuote(p.Version))
		if p.Marker != "" {
			fmt.Fprintf(&b, "marker = %s\n", tomlQuote(p.Marker))
		}
		if p.Index != "" {
			fmt.Fprintf(&b, "index = %s\n", tomlQuote(p.Index))
		}
		if p.Sdist != nil {
			fmt.Fprintf(&b, "sdist = %s\n", file(*p.Sdist))
		}
		if len(p.Wheels) > 0 {
			rows := make([]string, len(p.Wheels))
			for i, w := range p.Wheels {
				rows[i] = "    " + file(w)
			}
			fmt.Fprintf(&b, "wheels = [\n%s,\n]\n", strings.Join(rows, ",\n"))
		}
	}
	return []byte(b.String())
}

// constraints generates a pip build-constraints file with SHA-256 hashes.
func constraints(packages []Locked) []byte {
	var b strings.Builder
	for _, p := range packages {
		fmt.Fprintf(&b, "%s==%s", p.Name, p.Version)
		files := slices.Clone(p.Wheels)
		if p.Sdist != nil {
			files = append(files, *p.Sdist)
		}
		for _, f := range files {
			fmt.Fprintf(&b, " \\\n    --hash=sha256:%s", f.SHA256)
		}
		b.WriteString("\n")
	}
	return []byte(b.String())
}

// Compiler install commands shown when a source build requires a missing C/C++ compiler.
var compilerInstall = []string{
	"Debian or Ubuntu   sudo apt install build-essential",
	"Fedora or RHEL     sudo dnf install gcc gcc-c++ make",
	"Arch               sudo pacman -S base-devel",
	"openSUSE           sudo zypper install gcc gcc-c++ make",
	"Alpine             sudo apk add build-base",
	"Termux             pkg install clang make",
	"macOS              xcode-select --install",
	"Windows            winget install --id Microsoft.VisualStudio.2022.BuildTools --override \"--add Microsoft.VisualStudio.Workload.VCTools --includeRecommended --passive\"",
}

// Git install commands shown on non-Windows systems when git is missing.
var gitInstall = []string{
	"Debian or Ubuntu   sudo apt install git",
	"Fedora or RHEL     sudo dnf install git",
	"Arch               sudo pacman -S git",
	"openSUSE           sudo zypper install git",
	"Alpine             sudo apk add git",
	"Termux             pkg install git",
	"macOS              xcode-select --install",
}

// Rust toolchain install commands shown when a Rust-based source build is missing cargo.
var rustInstall = []string{
	"Linux or macOS     curl --proto '=https' --tlsv1.2 -sSf https://sh.rustup.rs | sh",
	"Termux             pkg install rust",
	"Windows            winget install --id Rustlang.Rustup",
}

// rusty reports whether buildDeps includes a Rust build backend.
func rusty(buildDeps []Locked) bool {
	return slices.ContainsFunc(buildDeps, func(p Locked) bool { return p.Name == "maturin" || p.Name == "setuptools-rust" })
}

func installLines(lines []string) string { return "\n      " + strings.Join(lines, "\n      ") }

// compilerPresent checks whether a C and C++ compiler is available in env or system toolchains.
func compilerPresent(ctx context.Context, env map[string]string) bool {
	path := env[pathKey(env)]
	switch runtime.GOOS {
	case "windows":
		if Which("cl.exe", path) != "" {
			return true
		}
		component := "Microsoft.VisualStudio.Component.VC.Tools.x86.x64"
		if runtime.GOARCH == "arm64" {
			component = "Microsoft.VisualStudio.Component.VC.Tools.ARM64"
		}
		locator := vswhere()
		if locator == "" {
			return false
		}
		out, err := proc.Helper(ctx, nil, locator, "-latest", "-products", "*", "-requires", component, "-property", "installationPath").Output()
		return err == nil && strings.TrimSpace(string(out)) != ""
	case "darwin":
		return proc.Helper(ctx, nil, "xcode-select", "-p").Run() == nil
	}
	has := func(names ...string) bool {
		return slices.ContainsFunc(names, func(n string) bool { return n != "" && Which(n, path) != "" })
	}
	return has(env["CC"], "cc", "gcc", "clang") && has(env["CXX"], "c++", "g++", "clang++")
}

// preflight verifies target support and required compilers, Rust, or git before provisioning an extra.
func preflight(ctx context.Context, e *Extra, target string, env map[string]string, r Reporter) error {
	r = reporter(r)
	if reason, ok := e.Unsupported[target]; ok {
		return Failure(e.Title, "Unsupported on this system: "+reason, "none")
	}
	if builds := slices.Sorted(slices.Values(e.Build[target])); len(builds) > 0 {
		if !compilerPresent(ctx, env) {
			return Failure(e.Title, fmt.Sprintf("Building %s from source requires a C/C++ compiler, which was not found.", strs.And(builds)),
				"Install a C/C++ compiler, then reinstall "+e.Title+" with /programs install "+e.Name+":"+installLines(compilerInstall))
		}
		r.Line(fmt.Sprintf("%s builds %s from source using the system compiler.", e.Title, strs.And(builds)), ToneDetail)
		if rusty(e.BuildDeps) {
			cargo := Which("cargo", env[pathKey(env)])
			if cargo == "" {
				return Failure(e.Title, fmt.Sprintf("Building %s from Rust source requires cargo on PATH.", strs.And(builds)),
					"Install Rust with cargo on PATH, then reinstall "+e.Title+" with /programs install "+e.Name+":"+installLines(rustInstall))
			}
			r.Line(fmt.Sprintf("%s builds using Rust at %s.", e.Title, cargo), ToneDetail)
		}
	}
	for _, t := range e.Tools {
		if !(t == Git && runtime.GOOS != "windows") {
			r.Line(fmt.Sprintf("%s builds using managed %s.", e.Title, t), ToneDetail)
			continue
		}
		found := Which(t, env[pathKey(env)])
		if found == "" {
			return Failure(e.Title, fmt.Sprintf("Building from source requires %s, which was not found.", t),
				"Install "+t+", then reinstall "+e.Title+" with /programs install "+e.Name+":"+installLines(gitInstall))
		}
		r.Line(fmt.Sprintf("%s builds using %s.", e.Title, found), ToneDetail)
	}
	return nil
}

// merged returns the target-filtered pylock bytes and build dependencies for e.
func (h *Packages) merged(e *Extra, target string) ([]byte, []Locked, error) {
	return mergedWith(h.lock(), e, target)
}

// mergedWith resolves pylock bytes and build dependencies for e under lockfile l.
func mergedWith(l *lockfile, e *Extra, target string) ([]byte, []Locked, error) {
	short, full, err := pinnedPython(l)
	if err != nil {
		return nil, nil, err
	}
	if e.Python != "" && e.Python != short {
		return nil, nil, Failure(e.Title, fmt.Sprintf("Resolved for Python %s, but Python %s is pinned.", e.Python, short),
			"/programs pin "+Python+" <version> pins Python again and resolves the Python packages for that version.")
	}
	packages, err := e.serving(e.Packages, target, short, full)
	if err != nil {
		return nil, nil, err
	}
	buildDeps, err := e.serving(e.BuildDeps, target, short, full)
	if err != nil {
		return nil, nil, err
	}
	return pylock(short, packages), buildDeps, nil
}

// pinInputs hashes pylock bytes and build constraints to detect pin changes across generations.
func pinInputs(pins []byte, buildDeps []Locked) map[string]any {
	digest := func(data []byte) string {
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:])
	}
	inputs := map[string]any{"pins": digest(pins)}
	if len(buildDeps) > 0 {
		inputs["build"] = digest(constraints(buildDeps))
	}
	return inputs
}

// pinnedGeneration creates or reuses a venv generation matching pins and buildDeps.
func (h *Packages) pinnedGeneration(ctx context.Context, cfg *config.Config, env map[string]string, name, root string, pins []byte, buildDeps []Locked,
	record map[string]any, tools, anchors []string, r Reporter) (string, error) {
	inputs := pinInputs(pins, buildDeps)
	selection := maps.Clone(inputs)
	maps.Copy(inputs, record)
	maps.Copy(selection, record)
	build := func(generation, python string) (string, error) {
		built, err := h.buildTools(ctx, cfg, env, tools, r)
		if err != nil {
			return "", err
		}
		e, err := h.pyenv(ctx, cfg, filepath.Join(generation, "venv"), built, true, r)
		if err != nil {
			return "", err
		}
		e.python = python
		if err := e.create(ctx); err != nil {
			return "", err
		}
		if err := h.installLocked(ctx, cfg.Getenv, e, pins, buildDeps, r); err != nil {
			return "", err
		}
		if err := probeImports(ctx, e.executable(), anchors, proc.Machine()); err != nil {
			return "", Failure(name, "Python packages were installed, but "+err.Error()+".", "")
		}
		return e.executable(), nil
	}
	return h.generation(ctx, cfg, name, root, inputs, selection, build, true, "", r)
}

// buildTools ensures managed build tools are installed and returns an environment with them on PATH.
func (h *Packages) buildTools(ctx context.Context, cfg *config.Config, base map[string]string, tools []string, r Reporter) (map[string]string, error) {
	var names []string
	for _, name := range tools {
		if name == Git && runtime.GOOS != "windows" {
			continue
		}
		bar := newProgress(r, name)
		_, err := h.Ensure(ctx, cfg, name, Ensuring{Base: base, Explicit: true, Report: r, Step: func(_, stage string, done, total int64, label string) {
			bar.report(stage, done, total, label)
		}})
		bar.finish()
		if err != nil {
			return nil, err
		}
		if bar.fetched {
			reporter(r).Line("Installed "+name+".", ToneGood)
		}
		names = append(names, name)
	}
	return h.EnvFor(names, base), nil
}

// installLocked installs pinned pylock.toml dependencies with hash verification using pre-fetched build requirements.
func (h *Packages) installLocked(ctx context.Context, env httpx.Env, e *pyenv, pins []byte, buildDeps []Locked, r Reporter) error {
	temporary, err := os.MkdirTemp("", "pm-extra-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temporary)
	lockPath, buildPath, links := filepath.Join(temporary, "pylock.toml"), filepath.Join(temporary, "build-constraints.txt"),
		filepath.Join(temporary, "build-requirements")
	if err := os.WriteFile(lockPath, pins, 0o666); err != nil {
		return err
	}
	if err := os.WriteFile(buildPath, constraints(buildDeps), 0o666); err != nil {
		return err
	}
	if err := os.Mkdir(links, 0o777); err != nil {
		return err
	}
	for _, p := range buildDeps {
		files := slices.Clone(p.Wheels)
		if len(files) == 0 && p.Sdist != nil {
			files = append(files, *p.Sdist)
		}
		for _, f := range files {
			dest := filepath.Join(links, filepath.Base(strings.SplitN(f.URL, "?", 2)[0]))
			if _, err := h.Download(env, []Source{{URL: f.URL, Dest: dest, SHA256: f.SHA256}}).Run(ctx, nil); err != nil {
				remedy := retryDownloadRemedy
				if IsDownload(err, HashMismatch) {
					remedy = "Downloaded file does not match the pinned hash. Check any proxy or mirror configuration and try again."
				}
				return Failure(p.Name, fmt.Sprintf("Could not download build requirement %s %s: %s", p.Name, p.Version, err), remedy)
			}
			reporter(r).Status(fmt.Sprintf("Downloaded build requirement %s %s", p.Name, p.Version))
		}
	}
	args := []string{"pip", "install", "--no-config", "--python", e.executable(), "--preview-features", "pylock,build-dependency-hashes", "--requirements",
		lockPath, "--require-build-hashes", "--no-index", "--find-links", links}
	if len(buildDeps) > 0 {
		args = append(args, "--build-constraints", buildPath)
	}
	result, err := e.recovering(ctx, "pip", func() (uvResult, error) { return e.run(ctx, args, temporary, extraTimeout) })
	if err != nil {
		return err
	}
	if result.code != 0 {
		return classify("pip install", result)
	}
	return nil
}

// extrasRoot returns the directory storing provisioned extra environments.
func (h *Packages) extrasRoot() string {
	return filepath.Join(h.stateDir(), "extras")
}

// ProvisionExtra creates or reuses the isolated Python environment for extra name and returns its interpreter path.
func (h *Packages) ProvisionExtra(ctx context.Context, cfg *config.Config, name string, r Reporter) (string, error) {
	e, ok := h.extra(name)
	if !ok {
		return "", h.unknownExtra(name)
	}
	target := CurrentTarget()
	// A Nix package's Python environment is immutable, so a set is admitted against it instead of built.
	if closure := pythonClosure(); closure != nil {
		return closure.admit(e, target)
	}
	env := h.spawned(cfg)
	if e.Unsupported[target] == "" {
		// Native build tools the target lacks are prepared before preflight judges the toolchain.
		prepared, err := h.nativeEnvironment(ctx, cfg, e, target, env, r)
		if err != nil {
			return "", err
		}
		env = prepared
	}
	if err := preflight(ctx, e, target, env, r); err != nil {
		return "", err
	}
	// On Termux, ensure Python is installed from the repository and reconcile extra resolutions to its version.
	if OnAndroid(target) {
		if _, _, _, err := h.toolchain(ctx, cfg, true, true, r); err != nil {
			return "", err
		}
		worked, err := h.reconcile(ctx, cfg, reporter(r))
		if err != nil {
			return "", err
		}
		if !worked {
			return "", Failure(e.Title, "Could not resolve Python packages for the Termux Python version.", "")
		}
	}
	pins, buildDeps, err := h.merged(e, target)
	if err != nil {
		return "", err
	}
	python, err := h.pinnedGeneration(ctx, cfg, env, e.Title, filepath.Join(h.extrasRoot(), e.Name), pins, buildDeps, map[string]any{"extra": e.Name},
		e.Tools, e.Anchors, r)
	if err != nil {
		if ie, ok := errors.AsType[*InstallError](err); ok {
			return "", provisioningFailure(e, ie)
		}
		return "", err
	}
	h.extraMoved(e.Name)
	return python, nil
}

// provisioningFailure rewrites generic install remedies with reinstall instructions for the extra e.
func provisioningFailure(e *Extra, ie *InstallError) *InstallError {
	remedy := ie.Remedy
	switch remedy {
	case retryDownloadRemedy:
		remedy = "Verify network and proxy access to the URL in the error, then reinstall " + e.Title + " with /programs install " + e.Name + "."
	case usualRemedy:
		remedy = "Reinstall " + e.Title + " with /programs install " + e.Name + ", or diagnose it with /programs check " + e.Name + "."
	}
	return &InstallError{Package: e.Title, Cause: ie.Cause, Remedy: remedy, Err: ie.Err, Log: ie.Log}
}

// ExtraPython returns the interpreter path for a provisioned extra, or false if not provisioned.
func (h *Packages) ExtraPython(name string) (string, bool) {
	e, ok := h.extra(name)
	if !ok {
		return "", false
	}
	if closure := pythonClosure(); closure != nil {
		return closure.python, closure.admitted(e, CurrentTarget())
	}
	python, found, err := selectedPython(e.Name, filepath.Join(h.extrasRoot(), e.Name))
	return python, err == nil && found
}

// RemoveExtra removes a provisioned extra's environment under its install lock, preserving the lock file.
func (h *Packages) RemoveExtra(ctx context.Context, name string) error {
	e, ok := h.extra(name)
	if !ok {
		return h.unknownExtra(name)
	}
	root := filepath.Join(h.extrasRoot(), e.Name)
	if !fsx.IsDir(root) {
		return nil
	}
	release, err := fsx.Lock(ctx, filepath.Join(root, installLock), -1)
	if err != nil {
		return err
	}
	defer release()
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		if entry.Name() != installLock {
			errs = append(errs, os.RemoveAll(filepath.Join(root, entry.Name())))
		}
	}
	h.extraMoved(e.Name)
	return errors.Join(errs...)
}

// ListenExtras calls fn with the name of an extra each time its Python environment is installed, updated or removed, and returns the
// function that stops the calls. fn runs on the goroutine that changed the environment and must return at once.
func (h *Packages) ListenExtras(fn func(name string)) (stop func()) {
	h.hearing.Lock()
	defer h.hearing.Unlock()
	if h.hearers == nil {
		h.hearers = map[int]func(name string){}
	}
	h.listened++
	id := h.listened
	h.hearers[id] = fn
	return func() {
		h.hearing.Lock()
		defer h.hearing.Unlock()
		delete(h.hearers, id)
	}
}

// extraMoved tells every ListenExtras function that the Python environment of the extra named name changed.
func (h *Packages) extraMoved(name string) {
	h.hearing.Lock()
	hearers := make([]func(name string), 0, len(h.hearers))
	for _, fn := range h.hearers {
		hearers = append(hearers, fn)
	}
	h.hearing.Unlock()
	for _, fn := range hearers {
		fn(name)
	}
}

// ExtraState describes the installation status of an extra on the current system.
type ExtraState struct {
	Name, Title, About, Feature string
	// Key of the settings section that configures the set's feature, or empty
	Section  string
	Standing Standing
	// Incompatibility reason for the current target, empty if supported.
	Unsupported string
	// True if re-resolved to newer package versions than the built-in pins.
	Updated bool
}

// ExtraStates returns the status of all registered extras without mutating state or running subprocesses.
func (h *Packages) ExtraStates() ([]ExtraState, error) {
	target := CurrentTarget()
	_, declared := h.index()
	user := h.relocked()
	all := h.extrasOver(user)
	l := h.lock()
	var out []ExtraState
	for _, name := range slices.Sorted(maps.Keys(all)) {
		e := all[name]
		// Use the active resolution (user override or built-in) to compute expected pin inputs.
		source := declared[name]
		if got, ok := user.Extras[name]; ok && user.Python != "" {
			source = got
		}
		standing, err := h.standingOf(e, target, func() (map[string]any, bool) { return h.wantedOf(e, source, target, l) })
		if err != nil {
			return nil, err
		}
		_, reworked := user.Extras[name]
		out = append(out, ExtraState{Name: name, Title: e.Title, About: e.About, Feature: e.Feature, Section: e.Section, Standing: standing,
			Unsupported: e.Unsupported[target], Updated: reworked && user.Python == declared[name].Python})
	}
	return out, nil
}

// extraStanding determines the Standing of extra e on target.
func (h *Packages) extraStanding(e *Extra, target string) (Standing, error) {
	return h.standingOf(e, target, func() (map[string]any, bool) {
		pins, buildDeps, err := h.merged(e, target)
		if err != nil {
			return nil, false
		}
		return pinInputs(pins, buildDeps), true
	})
}

// standingOf evaluates an extra's Standing against the expected pin inputs returned by want.
func (h *Packages) standingOf(e *Extra, target string, want func() (map[string]any, bool)) (Standing, error) {
	if e.Unsupported[target] != "" {
		return Unsupported, nil
	}
	if closure := pythonClosure(); closure != nil {
		if closure.admitted(e, target) {
			return Current, nil
		}
		return Absent, nil
	}
	root := filepath.Join(h.extrasRoot(), e.Name)
	record, err := selected(root)
	if err != nil || len(record) == 0 {
		return Absent, err
	}
	_, found, err := pythonOf(e.Title, root, record)
	if err != nil {
		return Absent, err
	}
	if !found || !healthy(filepath.Join(root, record["generation"].(string), "venv")) {
		return Broken, nil
	}
	inputs, ok := want()
	if !ok {
		return Outdated, nil
	}
	if record["pins"] == inputs["pins"] && record["build"] == inputs["build"] {
		return Current, nil
	}
	return Outdated, nil
}

// wantedOf computes and caches expected pin inputs for an extra given the current Python pin.
func (h *Packages) wantedOf(e, source *Extra, target string, l *lockfile) (map[string]any, bool) {
	python, _ := l.version(Python)
	h.wanting.Lock()
	found, ok := h.wanted[e.Name]
	h.wanting.Unlock()
	if ok && found.python == python && found.source == source {
		return found.inputs, found.ok
	}
	w := wanted{python: python, source: source}
	if pins, buildDeps, err := mergedWith(l, e, target); err == nil {
		w.inputs, w.ok = pinInputs(pins, buildDeps), true
	}
	h.wanting.Lock()
	defer h.wanting.Unlock()
	if h.wanted == nil {
		h.wanted = map[string]wanted{}
	}
	h.wanted[e.Name] = w
	return w.inputs, w.ok
}

// wanted caches expected pin inputs for one Python version and extra resolution.
type wanted struct {
	python string
	source *Extra
	inputs map[string]any
	ok     bool
}
