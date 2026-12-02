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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Longest one extra's install may take, a source build on a slow machine included
const extraTimeout = 90 * time.Minute

// A Python dependency set a feature installs on request, its requirements and the hash pinned resolution of them for every target
type Extra struct {
	// Canonical name, the key of its entry
	Name string `json:"-"`
	// What a person calls it, what it does and the feature that needs it, which the declaring package gives
	Title   string   `json:"-"`
	About   string   `json:"-"`
	Feature string   `json:"-"`
	Aliases []string `json:"aliases,omitempty"`
	// Modules whose presence proves it installed
	Anchors []string `json:"anchors"`
	// Requirements it is resolved from
	Requires []string `json:"requires"`
	// Package indexes some requirements come from, on the platforms their marker admits
	Sources map[string]Index `json:"sources,omitempty"`
	// Programs its source builds call, the package manager's own unless the system's on that platform
	Tools []string `json:"tools,omitempty"`
	// Why it can't be installed on a target
	Unsupported map[string]string `json:"unsupported,omitempty"`
	// Packages each target compiles from source
	Build map[string][]string `json:"build,omitempty"`
	// The resolution: every package with the targets its marker admits and every artifact the lock allows
	Packages  []Locked `json:"packages"`
	BuildDeps []Locked `json:"build_requires,omitempty"`
	// Python minor the resolution is for
	Python string `json:"-"`
}

type Index struct {
	Index  string `json:"index"`
	Marker string `json:"marker,omitempty"`
}

// One locked package of a resolution
type Locked struct {
	Name    string       `json:"name"`
	Version string       `json:"version"`
	Marker  string       `json:"marker,omitempty"`
	Index   string       `json:"index,omitempty"`
	Wheels  []LockedFile `json:"wheels,omitempty"`
	Sdist   *LockedFile  `json:"sdist,omitempty"`
}

type LockedFile struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}

// Document of extras and their resolutions for one Python minor
type extrasDoc struct {
	Schema int               `json:"schema"`
	Python string            `json:"python"`
	Extras map[string]*Extra `json:"extras"`
}

// What a person calls a Python set, what it does and the feature that needs it, the heading it is listed under
type Shown struct {
	Title, About, Feature string
}

// Extras of a document a declaring package embeds, each with how a person knows it; a document that does not read, or an extra of it with
// none, is a mistake of the code
func Extras(data []byte, shown map[string]Shown) []Extra {
	var doc extrasDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		panic("packages: embedded extras do not read: " + err.Error())
	}
	var out []Extra
	for _, name := range slices.Sorted(maps.Keys(doc.Extras)) {
		words, ok := shown[name]
		if !ok {
			panic("packages: extra " + name + " is not said how a person knows it")
		}
		e := *doc.Extras[name]
		e.Name, e.Python, e.Title, e.About, e.Feature = name, doc.Python, words.Title, words.About, words.Feature
		out = append(out, e)
	}
	if len(out) != len(shown) {
		panic("packages: words are given for an extra the document does not have")
	}
	return out
}

// File of the extras worked out again, for newer packages or for the Python the person pinned, which every profile of this computer shares
// as it shares their environments
func (h *Packages) extrasPath() string {
	return filepath.Join(h.stateDir(), "extras.json")
}

// Documents of extras worked out again, kept until the file changes; every caller only reads the extras they hold
var keptRelocked kept[extrasDoc]

// Extras worked out again, for newer packages or for the Python the person pinned, over the declared resolutions; the map of the document the
// caller's own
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

// Every extra by canonical name, the user's resolution over the declared one
func (h *Packages) allExtras() map[string]*Extra {
	return h.extrasOver(h.relocked())
}

// Every extra by canonical name, the resolution of the document given over the declared one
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

// Canonical extra a name or alias selects, false for a name no feature declares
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

// Canonical names of every extra, sorted
func (h *Packages) extraNames() []string {
	return slices.Sorted(maps.Keys(h.allExtras()))
}

// Refusal of an extra no feature declares
func (h *Packages) unknownExtra(name string) *InstallError {
	return Failure(name, "No feature of icebath needs a program of that name.", "Pick one in /programs.")
}

// Python minor and full version the pinned interpreter is
func pinnedPython(l *lockfile) (string, string, error) {
	version, ok := l.version(Python)
	if !ok {
		return "", "", errors.New("No version of Python is pinned. Pin one on the page of python in /programs.")
	}
	full, _, _ := strings.Cut(version, "+")
	// A phone's Python is Termux's build, whose Debian version names the release of Python by its upstream part
	if OnAndroid(CurrentTarget()) {
		full = termuxUpstream(full)
	}
	minor, ok := strs.MinorVersion(full)
	if !ok {
		return "", "", fmt.Errorf("Python is pinned at %s, which is not a version icebath can use. Pin another on the page of python in /programs.", version)
	}
	return minor, full, nil
}

// Packages of the extra a target installs, each with the wheels serving that target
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

// TOML basic string
func tomlQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s) + `"`
}

// Lock document uv installs exactly, each package with only the artifacts serving this target
func pylock(short string, packages []Locked) []byte {
	var b strings.Builder
	b.WriteString("lock-version = \"1.0\"\ncreated-by = \"icebath\"\nrequires-python = " + tomlQuote("=="+short+".*") + "\n")
	file := func(f LockedFile) string {
		return "{ url = " + tomlQuote(f.URL) + ", hashes = { sha256 = " + tomlQuote(f.SHA256) + " } }"
	}
	for _, p := range packages {
		b.WriteString("\n[[packages]]\nname = " + tomlQuote(p.Name) + "\nversion = " + tomlQuote(p.Version) + "\n")
		if p.Marker != "" {
			b.WriteString("marker = " + tomlQuote(p.Marker) + "\n")
		}
		if p.Index != "" {
			b.WriteString("index = " + tomlQuote(p.Index) + "\n")
		}
		if p.Sdist != nil {
			b.WriteString("sdist = " + file(*p.Sdist) + "\n")
		}
		if len(p.Wheels) > 0 {
			rows := make([]string, len(p.Wheels))
			for i, w := range p.Wheels {
				rows[i] = "    " + file(w)
			}
			b.WriteString("wheels = [\n" + strings.Join(rows, ",\n") + ",\n]\n")
		}
	}
	return []byte(b.String())
}

// Build constraints pinning every build requirement by version and the hashes of its artifacts
func constraints(packages []Locked) []byte {
	var b strings.Builder
	for _, p := range packages {
		b.WriteString(p.Name + "==" + p.Version)
		files := slices.Clone(p.Wheels)
		if p.Sdist != nil {
			files = append(files, *p.Sdist)
		}
		for _, f := range files {
			b.WriteString(" \\\n    --hash=sha256:" + f.SHA256)
		}
		b.WriteString("\n")
	}
	return []byte(b.String())
}

// Compiler suites per system, what an extra built from source needs first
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

// Git per system, the one build tool left to the system outside Windows
var gitInstall = []string{
	"Debian or Ubuntu   sudo apt install git",
	"Fedora or RHEL     sudo dnf install git",
	"Arch               sudo pacman -S git",
	"openSUSE           sudo zypper install git",
	"Alpine             sudo apk add git",
	"Termux             pkg install git",
	"macOS              xcode-select --install",
}

// Rust per system, what a package built from its Rust source needs besides a C compiler
var rustInstall = []string{
	"Linux or macOS     curl --proto '=https' --tlsv1.2 -sSf https://sh.rustup.rs | sh",
	"Termux             pkg install rust",
	"Windows            winget install --id Rustlang.Rustup",
}

// Whether a source build takes a build requirement that compiles Rust, which calls cargo
func rusty(buildDeps []Locked) bool {
	return slices.ContainsFunc(buildDeps, func(p Locked) bool { return p.Name == "maturin" || p.Name == "setuptools-rust" })
}

func installLines(lines []string) string { return "\n      " + strings.Join(lines, "\n      ") }

// Whether a source build run in the environment can call a C and a C++ compiler: the ones its CC and CXX name or its search path holds, the
// Visual Studio build tools on Windows and the command line tools on macOS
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
		vswhere := filepath.Join(os.Getenv("ProgramFiles(x86)"), "Microsoft Visual Studio", "Installer", "vswhere.exe")
		out, err := proc.Helper(ctx, nil, vswhere, "-latest", "-products", "*", "-requires", component, "-property", "installationPath").Output()
		return err == nil && strings.TrimSpace(string(out)) != ""
	case "darwin":
		return proc.Helper(ctx, nil, "xcode-select", "-p").Run() == nil
	}
	has := func(names ...string) bool {
		return slices.ContainsFunc(names, func(n string) bool { return n != "" && Which(n, path) != "" })
	}
	return has(env["CC"], "cc", "gcc", "clang") && has(env["CXX"], "c++", "g++", "clang++")
}

// Refuses an extra the target can't carry, or whose source builds need a compiler or git the environment they run in lacks, before anything
// downloads
func preflight(ctx context.Context, e *Extra, target string, env map[string]string, r Reporter) error {
	r = reporter(r)
	if reason, ok := e.Unsupported[target]; ok {
		return Failure(e.Title, "It can't be installed on this computer: "+reason, "none")
	}
	if builds := slices.Sorted(slices.Values(e.Build[target])); len(builds) > 0 {
		if !compilerPresent(ctx, env) {
			return Failure(e.Title, fmt.Sprintf("It compiles %s from source here, and this computer has no C and C++ compiler.", strs.And(builds)),
				"Install a compiler, then install "+e.Title+" again in /programs. The usual commands:"+installLines(compilerInstall))
		}
		r.Line(fmt.Sprintf("%s builds %s from source with the compiler of this computer.", e.Title, strs.And(builds)), ToneDim)
		if rusty(e.BuildDeps) {
			cargo := Which("cargo", env[pathKey(env)])
			if cargo == "" {
				return Failure(e.Title, fmt.Sprintf("It compiles %s from its Rust source here, and this computer has no Rust toolchain on its "+
					"search path.", strs.And(builds)), "Install Rust and put its cargo on PATH, then install "+e.Title+
					" again in /programs. The usual commands:"+installLines(rustInstall))
			}
			r.Line(fmt.Sprintf("%s builds with the Rust toolchain at %s.", e.Title, cargo), ToneDim)
		}
	}
	for _, t := range e.Tools {
		if !(t == Git && runtime.GOOS != "windows") {
			r.Line(fmt.Sprintf("%s builds with the %s that comes with icebath.", e.Title, t), ToneDim)
			continue
		}
		found := Which(t, env[pathKey(env)])
		if found == "" {
			return Failure(e.Title, fmt.Sprintf("It fetches sources with %s while it builds, and this computer has no %s.", t, t),
				"Install it, then install "+e.Title+" again in /programs. The usual commands:"+installLines(gitInstall))
		}
		r.Line(fmt.Sprintf("%s builds with %s.", e.Title, found), ToneDim)
	}
	return nil
}

// Pinned packages and build requirements of an extra for a target
func (h *Packages) merged(e *Extra, target string) ([]byte, []Locked, error) {
	return mergedWith(h.lock(), e, target)
}

// Pinned packages and build requirements of an extra for a target under the pins given
func mergedWith(l *lockfile, e *Extra, target string) ([]byte, []Locked, error) {
	short, full, err := pinnedPython(l)
	if err != nil {
		return nil, nil, err
	}
	if e.Python != "" && e.Python != short {
		return nil, nil, Failure(e.Title, fmt.Sprintf("Its packages were worked out for Python %s, but the pinned Python is %s.", e.Python, short),
			"Pin python again on its page in /programs, which works them out for that version.")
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

// Digests of pins and build constraints a generation records, to know when its pins change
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

// Builds or reuses a generation of root holding exactly the pins, built with exactly the build constraints in the environment given
func (h *Packages) pinnedGeneration(ctx context.Context, cfg *config.Config, env map[string]string, name, root string, pins []byte, buildDeps []Locked,
	record map[string]any, tools []string, r Reporter) (string, error) {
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
		return e.executable(), nil
	}
	return h.generation(ctx, cfg, name, root, inputs, selection, build, true, "", r)
}

// Environment over base putting the package manager's build tools on PATH, installed first when they are not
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

// Installs a lock document exactly as locked, source builds taking their requirements only from hash checked locked files, which are
// fetched in the environment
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
					remedy = "The file that arrived is not the one icebath pins, so nothing was built with it. Check which proxy or mirror sits " +
						"between this computer and the address, then try again."
				}
				return Failure(p.Name, fmt.Sprintf("The build requirement %s %s could not be downloaded: %s", p.Name, p.Version, err), remedy)
			}
			reporter(r).Status(fmt.Sprintf("Downloaded the build requirement %s %s", p.Name, p.Version))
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

// Folder of the provisioned extras' environments
func (h *Packages) extrasRoot() string {
	return filepath.Join(h.stateDir(), "extras")
}

// Provisions an extra in its own environment, the steps told to the person, and returns its interpreter; a feature switched on runs it
func (h *Packages) ProvisionExtra(ctx context.Context, cfg *config.Config, name string, r Reporter) (string, error) {
	e, ok := h.extra(name)
	if !ok {
		return "", h.unknownExtra(name)
	}
	target := CurrentTarget()
	env := h.spawned(cfg)
	if err := preflight(ctx, e, target, env, r); err != nil {
		return "", err
	}
	// A phone's Python is the build Termux's repository serves, whose version is pinned once its closure is planned: it installs first, and
	// the sets are worked out again for it when they were worked out for another, as pinning Python does
	if OnAndroid(target) {
		if _, _, _, err := h.toolchain(ctx, cfg, true, true, r); err != nil {
			return "", err
		}
		worked, err := h.reconcile(ctx, cfg, reporter(r))
		if err != nil {
			return "", err
		}
		if !worked {
			return "", Failure(e.Title, "Its Python packages could not be worked out for the Python Termux's repository serves.", "")
		}
	}
	pins, buildDeps, err := h.merged(e, target)
	if err != nil {
		return "", err
	}
	python, err := h.pinnedGeneration(ctx, cfg, env, e.Title, filepath.Join(h.extrasRoot(), e.Name), pins, buildDeps, map[string]any{"extra": e.Name},
		e.Tools, r)
	if err != nil {
		if ie, ok := errors.AsType[*InstallError](err); ok {
			return "", provisioningFailure(e.Title, ie)
		}
		return "", err
	}
	return python, nil
}

// Install error of a failed provisioning, named as the person knows the extra, with installing it again in place of a generic remedy
func provisioningFailure(title string, ie *InstallError) *InstallError {
	remedy := ie.Remedy
	switch remedy {
	case retryDownloadRemedy:
		remedy = "Check that this computer reaches the address in the error, through its proxy when it uses one. Then install " + title +
			" again in /programs."
	case usualRemedy:
		remedy = "Install " + title + " again in /programs, or choose Check there to see what is wrong."
	}
	return &InstallError{Package: title, Cause: ie.Cause, Remedy: remedy, Err: ie.Err, Log: ie.Log}
}

// Interpreter of a provisioned extra, false when it is unknown or not provisioned
func (h *Packages) ExtraPython(name string) (string, bool) {
	e, ok := h.extra(name)
	if !ok {
		return "", false
	}
	python, found, err := selectedPython(e.Name, filepath.Join(h.extrasRoot(), e.Name))
	return python, err == nil && found
}

// Deletes an extra's environment under its install lock, so a build of it in another process finishes first rather than losing its tree
// midway; the lock file stays for the next build to take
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
	return errors.Join(errs...)
}

// How one extra stands on this machine
type ExtraState struct {
	Name, Title, About, Feature string
	Standing                    Standing
	// Why it can't be installed on this machine, empty when it can
	Unsupported string
	// Worked out again for newer packages than this build pins, which putting back the build's undoes
	Updated bool
}

// How every declared extra stands on this machine, read without running anything: the extras worked out again and the pins read once for
// all of them
func (h *Packages) ExtraStates() ([]ExtraState, error) {
	target := CurrentTarget()
	_, declared := h.index()
	user := h.relocked()
	all := h.extrasOver(user)
	l := h.lock()
	var out []ExtraState
	for _, name := range slices.Sorted(maps.Keys(all)) {
		e := all[name]
		// The resolution the extra takes, which what its environment must record to stand current is worked out from
		source := declared[name]
		if got, ok := user.Extras[name]; ok && user.Python != "" {
			source = got
		}
		standing, err := h.standingOf(e, target, func() (map[string]any, bool) { return h.wantedOf(e, source, target, l) })
		if err != nil {
			return nil, err
		}
		_, reworked := user.Extras[name]
		out = append(out, ExtraState{Name: name, Title: e.Title, About: e.About, Feature: e.Feature, Standing: standing, Unsupported: e.Unsupported[target],
			Updated: reworked && user.Python == declared[name].Python})
	}
	return out, nil
}

// Where an extra stands: none for this machine, not installed, installed with the pins this build carries or older ones, or recorded with
// an environment that no longer runs
func (h *Packages) extraStanding(e *Extra, target string) (Standing, error) {
	return h.standingOf(e, target, func() (map[string]any, bool) {
		pins, buildDeps, err := h.merged(e, target)
		if err != nil {
			return nil, false
		}
		return pinInputs(pins, buildDeps), true
	})
}

// Where an extra stands as extraStanding tells, want giving what its environment must record of its pins to stand current, false when the
// pins give none
func (h *Packages) standingOf(e *Extra, target string, want func() (map[string]any, bool)) (Standing, error) {
	if e.Unsupported[target] != "" {
		return Unsupported, nil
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

// What an extra's environment must record of its pins to stand current, worked out from the resolution it was merged from under the pinned
// Python: false when the pins give none. Kept for each extra until either moves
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

// What an extra's environment must record of its pins, worked out for one Python pin and one resolution of the extra
type wanted struct {
	python string
	source *Extra
	inputs map[string]any
	ok     bool
}
