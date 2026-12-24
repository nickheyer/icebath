package packages

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Package defines an external tool or runtime managed in the store.
type Package struct {
	Name string
	// Description and owning feature listed with the programs (required for non-internal packages).
	About, Feature string
	// Section is the key of the settings section that configures the feature using the package, such as llamacpp, or empty when none
	// does. A client links the program to those settings.
	Section string
	// OSV ecosystem (such as PyPI or crates.io) and package name, empty if not tracked by OSV.
	Ecosystem, Project string
	// Dependencies installed before this package globally and per target.
	Deps       []string
	TargetDeps map[string][]string
	// Installed only on demand or when explicitly requested.
	Optional bool
	// Targets where an otherwise required package is installed only on demand, with the reason.
	OnDemand map[string]string
	// Build-stage tool that container images ship without, so it is optional inside an image.
	BuildOnly bool
	// Oldest host glibc version (major, minor) able to run the build for each Linux target.
	MinimumGlibc map[string][2]int
	// Installed automatically with required packages unless removed by the profile.
	Default bool
	// Internal icebath tool hidden from /programs and omitted from user PATH.
	Internal bool
	// OffPath keeps the package's directories off PATH.
	OffPath bool
	// Executable names linked into the shared bin directory (always in images, or when LinkPrograms is enabled).
	Linked []string
	// File containing the baked-in binary path in an icebath container image, which prevents runtime updates or removal.
	Baked string
	// Target-specific incompatibility reasons ("android" applies to all Termux targets).
	Gaps map[string]string
	// Version comparison style ("minor" or default "semver").
	Style string
	// Targets allowed to run binaries under architecture emulation.
	Emulated []string
	// Default pinned version and archives, overridden by user pins in lock.json.
	Pin Pin
	// Returns download URLs in extraction order for a version and target.
	URLs func(version, target string) ([]string, error)
	// Returns upstream versions newest-first, or nil for manually pinned packages.
	Latest func(cfg *config.Config, target, locked string) ([]string, error)
	// Returns published SHA-256 digest for an archive URL, or "" to hash by downloading.
	Digest func(cfg *config.Config, version, url string) (string, error)
	// Overrides the default store entry directory name (<name>-<version>-<target>).
	Entry func(version, target string) string
	// Relative binary path keyed by target, or fallback "win32" or "posix".
	Binary map[string]string
	// Dynamic binary locator used when Binary paths are not fixed.
	Locate func(entry, target string) string
	// Preserves top-level archive directories instead of hoisting a single root directory.
	Nested bool
	// Arguments for the verification smoke test (defaults to --version).
	Probe []string
	// Skips smoke execution and checks only binary presence and architecture.
	NoProbe bool
	// Custom environment for the verification probe.
	ProbeEnv func() map[string]string
	// Runs the verification probe with the binary's directory as working directory.
	ProbeHere bool
	// Termux package specification for Android dependency-closure installation.
	Termux *Termux
	// Custom archive extractor replacing default file-extension extraction.
	Unpack func(b *Build, archive string) error
	// Custom staging hook run after archive extraction.
	Stage func(b *Build) error
	// Custom verification hook receiving standard() for default checks.
	Verify func(entry, target string, standard func() string) string
	// Post-failure repair hook returning updated verification error and optional remedy. cfg is the run's profile config, and a sudo
	// password prompt from the repair goes to that profile's windows
	Repair func(ctx context.Context, h *Packages, cfg *config.Config, r Reporter, entry, target, reason string) (string, string)
	// Custom environment overrides, or the binary's directory put first on PATH when nil.
	Env func(entry, target string) Env
}

// Build stores context for an in-progress store entry build.
type Build struct {
	Ctx      context.Context
	Dir      string
	Version  string
	Target   string
	Archives Archives
	host     *Packages
	report   Reporter
	// Directory for full failure logs under the active profile.
	logs string
	// Child environment for helper tools run during the build.
	env map[string]string
	// Resolved Termux dependency closure, or nil for non-Termux builds.
	closure *closure
}

// Entry returns the store directory of an installed dependency package for this build.
func (b *Build) Entry(name string) (string, error) {
	p, err := b.host.Package(name)
	if err != nil {
		return "", err
	}
	loc, err := b.host.located(p, b.host.lock(), b.Target, locating{})
	if err != nil {
		return "", err
	}
	if loc == nil {
		return "", fmt.Errorf("%s is not installed. Install it first with /programs install %s.", name, name)
	}
	return loc.entry(name), nil
}

// Binary returns the executable path of an installed dependency package.
func (b *Build) Binary(name string) (string, error) {
	entry, err := b.Entry(name)
	if err != nil {
		return "", err
	}
	p, _ := b.host.Package(name)
	return p.binary(entry, b.Target), nil
}

// Env represents PATH additions and environment variable overrides for a package.
type Env struct {
	Path []string
	Vars map[string]string
}

func (e Env) MarshalJSON() ([]byte, error) {
	out := map[string]any{}
	for k, v := range e.Vars {
		out[k] = v
	}
	if e.Path != nil {
		out["PATH"] = e.Path
	}
	return json.Marshal(out)
}

func (e *Env) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*e = Env{}
	for k, v := range raw {
		if k == "PATH" {
			var dirs []string
			if err := json.Unmarshal(v, &dirs); err != nil {
				var dir string
				if err := json.Unmarshal(v, &dir); err != nil {
					return err
				}
				dirs = []string{dir}
			}
			e.Path = dirs
			continue
		}
		var value string
		if err := json.Unmarshal(v, &value); err != nil {
			return err
		}
		if e.Vars == nil {
			e.Vars = map[string]string{}
		}
		e.Vars[k] = value
	}
	return nil
}

func (e Env) equal(o Env) bool {
	if !slices.Equal(e.Path, o.Path) || len(e.Vars) != len(o.Vars) {
		return false
	}
	for k, v := range e.Vars {
		if w, ok := o.Vars[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// replace returns a copy of Env with old replaced by new in all paths and variables.
func (e Env) replace(old, new string) Env {
	out := Env{}
	for _, dir := range e.Path {
		out.Path = append(out.Path, strings.ReplaceAll(dir, old, new))
	}
	for k, v := range e.Vars {
		if out.Vars == nil {
			out.Vars = map[string]string{}
		}
		out.Vars[k] = strings.ReplaceAll(v, old, new)
	}
	return out
}

// Pin stores a package version and target-keyed archive lists ("any" matches all targets).
type Pin struct {
	Version   string              `json:"version"`
	Artifacts map[string]Archives `json:"artifacts"`
}

// Archives is a list of pinned archive artifacts for a target.
type Archives []Artifact

// Artifact is one pinned archive of a program, with its digest.
type Artifact struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	// Size is the archive byte length, or 0 if unrecorded.
	Size int64 `json:"size,omitempty"`
}

func (a Archives) MarshalJSON() ([]byte, error) {
	if len(a) == 1 {
		return json.Marshal(a[0])
	}
	return json.Marshal([]Artifact(a))
}

func (a *Archives) UnmarshalJSON(data []byte) error {
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && trimmed[0] == '{' {
		var one Artifact
		if err := json.Unmarshal(data, &one); err != nil {
			return err
		}
		*a = Archives{one}
		return nil
	}
	var many []Artifact
	if err := json.Unmarshal(data, &many); err != nil {
		return err
	}
	*a = many
	return nil
}

// For returns target-specific archives, falling back to "any".
func (p Pin) For(target string) Archives {
	if found, ok := p.Artifacts[target]; ok && len(found) > 0 {
		return found
	}
	return p.Artifacts["any"]
}

// Pins parses embedded package lock JSON and panics on invalid syntax.
func Pins(data []byte) map[string]Pin {
	var doc struct {
		Packages map[string]Pin `json:"packages"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		panic("packages: embedded pins are invalid: " + err.Error())
	}
	return doc.Packages
}

// InstallError describes a package failure, its cause, and a user-facing remedy.
type InstallError struct {
	Package string
	Cause   string
	Remedy  string
	Err     error
	// Path to a log file containing full command output, if available.
	Log string
}

func (e *InstallError) Error() string {
	text := e.Package + ": " + sentenceAbout(e.Cause, e.Package)
	if remedy := strings.TrimSpace(e.Remedy); remedy != "" && !strings.EqualFold(remedy, "none") {
		text += " " + sentenceAbout(remedy, e.Package)
	}
	return text
}

// Names kept lowercase even at the start of a sentence.
var lowerNames = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"icebath": true, "uv": true, "uvx": true, "npm": true, "npx": true, "node": true, "git": true, "pip": true}
})

// sentenceAbout formats text as a sentence while preserving leading program names and trailing colons or newlines.
func sentenceAbout(text, name string) string {
	text = strings.TrimSpace(text)
	word, _, _ := strings.Cut(text, " ")
	if word != name && !lowerNames()[strings.TrimRight(word, ",:;'s")] && strings.IndexFunc(word, func(r rune) bool {
		return !unicode.IsLetter(r) && r != '\'' && r != ',' && r != ':'
	}) < 0 {
		text = strs.Capital(text)
	}
	if strings.HasSuffix(text, ":") || strings.Contains(text, "\n") {
		return text
	}
	return strs.Sentence(text)
}

func (e *InstallError) Unwrap() error { return e.Err }

// Default remedy appended to InstallError when none is specified.
const usualRemedy = "Try again, or diagnose it with /programs check."

// Failure constructs an InstallError with usualRemedy as the fallback remedy.
func Failure(name, cause, remedy string) *InstallError {
	return &InstallError{Package: name, Cause: cause, Remedy: cmp.Or(remedy, usualRemedy)}
}

// depsOn returns global and target-specific dependency names for target.
func (p *Package) depsOn(target string) []string {
	return append(slices.Clone(p.Deps), p.TargetDeps[target]...)
}

// Missing returns the incompatibility reason for target, or "" if supported.
func (p *Package) Missing(target string) string {
	if reason := p.Gaps[target]; reason != "" || !OnAndroid(target) {
		return reason
	}
	if reason := p.Gaps[Android]; reason != "" {
		return reason
	}
	if p.Termux == nil && !slices.Contains(Targets, target) && len(p.Pin.For(target)) == 0 {
		return "unsupported on " + target
	}
	return ""
}

// optionalOn reports whether p stays out of the required set on target: declared optional, installed on demand there, or a
// build-only tool inside a container image.
func (p *Package) optionalOn(target string) bool {
	return p.Optional || p.OnDemand[target] != "" || p.BuildOnly && InImage()
}

// abiReason returns why this machine cannot run p's build for target, judged by the host glibc version, or "" when it can.
func (p *Package) abiReason(target string) string {
	floor, ok := p.MinimumGlibc[target]
	if !ok || target != CurrentTarget() {
		return ""
	}
	host, err := glibc()
	if err != nil {
		return "cannot determine the host glibc version: " + err.Error()
	}
	if host[0] > floor[0] || host[0] == floor[0] && host[1] >= floor[1] {
		return ""
	}
	return fmt.Sprintf("%s requires glibc %d.%d or newer on %s, and this machine has glibc %d.%d", p.Name, floor[0], floor[1], target, host[0], host[1])
}

// unavailable returns why p cannot be installed and run on target, from its declared gaps or the host ABI, or "".
func (p *Package) unavailable(target string) string {
	if reason := p.Missing(target); reason != "" {
		return reason
	}
	return p.abiReason(target)
}

func (p *Package) onPath() bool { return !p.OffPath }

func (p *Package) style() string { return cmp.Or(p.Style, "semver") }

// entryName returns the store directory name for version and target.
func (p *Package) entryName(version, target string) string {
	if p.Entry != nil {
		return p.Entry(version, target)
	}
	return fmt.Sprintf("%s-%s-%s", p.Name, version, target)
}

// urls returns download URLs for version and target, failing for manually pinned packages.
func (p *Package) urls(version, target string) ([]string, error) {
	if p.URLs == nil {
		return nil, Failure(p.Name, "No download URLs configured.", "")
	}
	return p.URLs(version, target)
}

// binary returns the main executable path within entry on target, or "" if none.
func (p *Package) binary(entry, target string) string {
	if p.termux(target) {
		return p.Termux.main(entry)
	}
	if p.Locate != nil {
		return p.Locate(entry, target)
	}
	rel := p.Binary[target]
	if rel == "" {
		if strings.HasPrefix(target, "win32") {
			rel = p.Binary["win32"]
		} else {
			rel = p.Binary["posix"]
		}
	}
	if rel == "" {
		return ""
	}
	return filepath.Join(entry, filepath.FromSlash(rel))
}

// env returns environment overrides for entry on target.
func (p *Package) env(entry, target string) Env {
	if p.Env != nil {
		return p.Env(entry, target)
	}
	if bin := p.binary(entry, target); bin != "" && p.onPath() {
		return Env{Path: []string{filepath.Dir(bin)}}
	}
	return Env{}
}

// Present checks that bin exists on disk and matches the target CPU architecture.
func Present(bin, entry, target string) string {
	return presence(bin, entry, target, nil)
}

func presence(bin, entry, target string, emulated []string) string {
	if !fsx.IsFile(bin) {
		rel, err := filepath.Rel(entry, bin)
		if err != nil {
			rel = bin
		}
		return fmt.Sprintf("%s is missing from %s (contents: %s)", filepath.ToSlash(rel), entry, listing(entry))
	}
	if match, known := archMatches(bin, target); known && !match && !slices.Contains(emulated, target) {
		return fmt.Sprintf("%s is not built for %s", filepath.Base(bin), target)
	}
	return ""
}

// verify validates entry on target using p.Verify or standardVerify.
func (h *Packages) verify(p *Package, entry, target string) string {
	standard := func() string { return h.standardVerify(p, entry, target) }
	if p.Verify != nil {
		return p.Verify(entry, target, standard)
	}
	return standard()
}

// standardVerify checks binary presence, architecture match, Termux library links, and the smoke probe.
func (h *Packages) standardVerify(p *Package, entry, target string) string {
	if p.termux(target) {
		if reason := termuxCheck(p, entry, target); reason != "" {
			return reason
		}
	}
	bin := p.binary(entry, target)
	if bin == "" {
		if len(p.Binary) == 0 && p.Locate == nil {
			return ""
		}
		return "no binary configured for " + target
	}
	if reason := presence(bin, entry, target, p.Emulated); reason != "" {
		return reason
	}
	if p.NoProbe || target != CurrentTarget() {
		return ""
	}
	args := p.Probe
	if args == nil {
		args = []string{"--version"}
	}
	described := bin + " " + strings.Join(args, " ")
	env := proc.Machine()
	if p.ProbeEnv != nil {
		env = p.ProbeEnv()
	} else if len(p.Deps) > 0 {
		env = h.EnvFor(p.Deps, env)
	}
	dir := ""
	if p.ProbeHere {
		dir = filepath.Dir(bin)
	}
	result, err := run(context.Background(), command{argv: append([]string{bin}, args...), dir: dir, env: env, timeout: 60 * time.Second})
	switch {
	case err == errTimedOut:
		return "`" + described + "` timed out after 60 seconds"
	case err != nil:
		return fmt.Sprintf("`%s` failed to run: %s", described, err)
	case result.code != 0:
		said := strings.TrimSpace(strings.ToValidUTF8(result.stdout+result.stderr, "�"))
		reason := fmt.Sprintf("`%s` exited with code %d", described, result.code)
		if said != "" {
			reason += ": " + said
		}
		return reason
	}
	return ""
}

// listing returns sorted top-level entry names in entry for diagnostics.
func listing(entry string) string {
	items, err := os.ReadDir(entry)
	if err != nil {
		return "unavailable (directory does not exist)"
	}
	names := make([]string, 0, len(items))
	for _, item := range items {
		names = append(names, item.Name())
	}
	slices.Sort(names)
	if len(names) == 0 {
		return "empty"
	}
	return strings.Join(names, ", ")
}
