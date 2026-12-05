package packages

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	packagesconfig "github.com/nickheyer/icebath/v2/internal/packages/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A package found installed: the store holding its entry and the facts vouching for it
type location struct {
	store *store
	facts *facts
}

func (l *location) entry(name string) string {
	got, _ := l.facts.get(name)
	return l.store.entry(got.Entry)
}

// How a lookup judges what it finds
type locating struct {
	// Hash the entry again and run its checks
	verify bool
	// Settle for an entry of an earlier pin
	outdated bool
	// Leave a lost executable bit alone
	noHeal bool
}

// Store and facts holding the package at its current pin, at an earlier one when allowed, nil when it is not installed
func (h *Packages) located(p *Package, l *lockfile, target string, opts locating) (*location, error) {
	s := h.store()
	f, err := readFacts(s.root, false)
	if err != nil {
		return nil, err
	}
	got, ok := f.get(p.Name)
	if !ok || !f.installed(p.Name, s.root, nil, nil) {
		return nil, nil
	}
	entry := s.entry(got.Entry)
	if bin := p.binary(entry, target); bin != "" {
		if !fsx.IsFile(bin) {
			return nil, nil
		}
		if target == CurrentTarget() && !heal(bin, !opts.noHeal) {
			return nil, nil
		}
	}
	// An entry of a Termux closure stands only while every library it links from the phone's Termux is still there
	if p.termux(target) && !termuxLinked(entry) {
		return nil, nil
	}
	if opts.verify && !h.verified(p, got, s, target) {
		return nil, nil
	}
	loc := &location{store: s, facts: f}
	var version *string
	if v, ok := l.version(p.Name); ok {
		version = &v
	}
	if f.matches(p.Name, version, l.identity(p.Name, target)) && l.planned(p, target) {
		return loc, nil
	}
	if opts.outdated && got.Target == target && len(got.Artifacts) > 0 && got.Digest != "" {
		return loc, nil
	}
	return nil, nil
}

// Puts back a lost executable bit, false when the binary may not or cannot be made runnable
func heal(bin string, allowed bool) bool {
	if runtime.GOOS == "windows" || fsx.Executable(bin) {
		return true
	}
	st, err := os.Stat(bin)
	if !allowed || err != nil {
		return false
	}
	return os.Chmod(bin, st.Mode().Perm()|0o111) == nil && fsx.Executable(bin)
}

// Whether an entry still passes its checks and its tree matches the recorded digest
func (h *Packages) verified(p *Package, got fact, s *store, target string) bool {
	entry := s.entry(got.Entry)
	if h.verify(p, entry, target) != "" || got.Digest == "" {
		return false
	}
	digest, err := treeDigest(entry)
	return err == nil && digest == got.Digest
}

// A package found installed, as a feature asks for it
type Installed struct {
	// Its store entry
	Path    string
	Version string
	// Its binary, empty for a package without one
	Binary string
}

// The entry of an installed package at its current pin, an earlier one when allowed. nil when it is not installed, never installing
func (h *Packages) Installed(name string, outdated bool) (*Installed, error) {
	p, err := h.Package(name)
	if err != nil {
		return nil, err
	}
	if p.Internal {
		return nil, fmt.Errorf("%s is a tool the package manager uses itself, not a program features can ask for.", name)
	}
	return h.installed(p, outdated)
}

func (h *Packages) installed(p *Package, outdated bool) (*Installed, error) {
	target := CurrentTarget()
	loc, err := h.located(p, h.lock(), target, locating{outdated: outdated})
	if err != nil || loc == nil {
		return nil, err
	}
	got, _ := loc.facts.get(p.Name)
	entry := loc.store.entry(got.Entry)
	return &Installed{Path: entry, Version: got.Version, Binary: p.binary(entry, target)}, nil
}

// Installed uv or uvx launcher, empty when uv is not installed
func (h *Packages) UVLauncher(name string) (string, error) {
	if name != "uv" && name != "uvx" {
		return "", fmt.Errorf("%s is not a program that comes with uv. Ask for uv or uvx.", name)
	}
	p, err := h.Package(UV)
	if err != nil {
		return "", err
	}
	got, err := h.installed(p, false)
	if err != nil || got == nil || got.Binary == "" {
		return "", err
	}
	launcher := filepath.Join(filepath.Dir(got.Binary), name+filepath.Ext(got.Binary))
	if !fsx.IsFile(launcher) {
		return "", nil
	}
	return launcher, nil
}

// Why there is no build of a package for this machine, empty when there is one
func (h *Packages) Missing(name string) (string, error) {
	p, err := h.Package(name)
	if err != nil {
		return "", err
	}
	return p.Missing(CurrentTarget()), nil
}

// LazyAllowed reports whether a feature may install a missing program on first use.
func (h *Packages) LazyAllowed(cfg *config.Config) bool {
	return cfg.GetBool(packagesconfig.LazyInstalls)
}

// Refusal of an install on demand the settings forbid, recorded in the receipt being written. Listed when Programs lists what it is about,
// so it can be installed there by hand
func refuseLazy(ctx context.Context, name, what string, listed bool) *InstallError {
	remedy := "Turn on Download when needed in /programs."
	if listed {
		remedy = "Turn on Download when needed in /programs, or install " + name + " there."
	}
	err := Failure(name, "It needs "+what+", and downloads when needed are off.", remedy)
	receiptOf(ctx).refuse(err.Error())
	return err
}

// Consent asks whether a feature may install a program it lacks. It returns nil on a yes.
type Consent func(ctx context.Context, program, about string) error

// consentKey is the context key of the Consent.
type consentKey struct{}

// WithConsent returns ctx carrying ask, which an install on first use calls before it downloads.
func WithConsent(ctx context.Context, ask Consent) context.Context {
	return context.WithValue(ctx, consentKey{}, ask)
}

// agree asks once for each missing program, before anything downloads.
// The question shows a program's download size where its pins record every archive's size.
func agree(ctx context.Context, name string, missing []*Package, pins func(p *Package) Archives) error {
	for _, p := range missing {
		about := p.Name
		if size := pinnedSize(pins(p)); size > 0 {
			about += ", " + strs.Size(float64(size))
		}
		if p.About != "" {
			about += ": " + p.About
		}
		if err := agreeTo(ctx, name, p.Name, about); err != nil {
			return err
		}
	}
	return nil
}

// pinnedSize returns the archives' total size, or 0 when any size is unknown.
func pinnedSize(archives Archives) int64 {
	var total int64
	for _, a := range archives {
		if a.Size <= 0 {
			return 0
		}
		total += a.Size
	}
	return total
}

// agreeTo asks before one program downloads, and refuses where nobody can answer.
func agreeTo(ctx context.Context, name, program, about string) error {
	ask, _ := ctx.Value(consentKey{}).(Consent)
	if ask == nil {
		err := Failure(name, "It needs "+program+" installed, and no one was there to agree to the download.", "Install "+program+" in /programs.")
		receiptOf(ctx).refuse(err.Error())
		return err
	}
	return ask(ctx, program, about)
}

// How one pin is installed
type realizing struct {
	// Steps as they go: download with bytes, unpack and verify
	step func(stage string, done, total int64, label string)
	// Raw coverage of the download, for a feature drawing its own progress
	progress Progress
	// The store's install lock is held by the operation
	held   bool
	report Reporter
	// Folder the whole output of a failed step is kept in, among the logs of the profile installing
	logs string
	// Environment of its downloads: the proxy and authorities of the profile installing
	env httpx.Env
	// Environment of the programs its build runs that work for the profile installing, such as npm fetching what a package needs
	child map[string]string
}

// Installs one pin into the store of this machine and records it in the store's facts
func (h *Packages) realize(ctx context.Context, p *Package, l *lockfile, f *facts, s *store, target string, opts realizing) (string, error) {
	version, pinned := l.version(p.Name)
	if !pinned && !p.termux(target) {
		return "", Failure(p.Name, "No version of it is pinned.", "Pin one on its page in /programs.")
	}
	if reason := p.Missing(target); reason != "" {
		return "", Failure(p.Name, fmt.Sprintf("It is not available for %s: %s", target, reason), "none")
	}
	entryName := p.entryName(version, target)
	entry := s.entry(entryName)
	artifacts := l.artifacts(p.Name, target)
	var digests []string
	for _, a := range artifacts {
		digests = append(digests, a.SHA256)
	}
	if !opts.held {
		release, err := s.lock(opts.report)
		if err != nil {
			return "", err
		}
		defer release()
	}
	if err := paused(ctx); err != nil {
		return "", err
	}
	var previous *fact
	if err := f.reload(true); err != nil {
		return "", err
	}
	if got, ok := f.get(p.Name); ok {
		previous = &got
	}
	previousEntry := s.entry(".previous-" + entryName)
	if err := h.settle(p, s, entry, previousEntry, previous, target); err != nil {
		return "", err
	}
	s.reclaim()
	// A Termux package with no closure pinned on this phone is never taken as installed by its version alone
	if previous != nil && (len(artifacts) > 0 || !p.termux(target)) && f.installed(p.Name, s.root, &version, l.identity(p.Name, target)) &&
		h.verified(p, *previous, s, target) {
		if err := h.refreshEnv(p, f, s, entry, *previous, target); err != nil {
			return "", err
		}
		s.dropDownloads(artifacts)
		return entry, nil
	}
	if len(artifacts) == 0 && !p.termux(target) {
		return "", Failure(p.Name, fmt.Sprintf("The pinned version %s has no download for %s.", version, target), "Pin another version on its page in /programs.")
	}
	scratch, cleanup, err := s.scratch()
	if err != nil {
		return "", err
	}
	defer cleanup()
	// A Termux package installs the closure Termux's repository gives it now, which becomes this computer's pin when it is another
	var planned *closure
	if p.termux(target) {
		if planned, err = h.plan(ctx, opts.env, p, target, s, scratch, opts.report); err != nil {
			return "", installFailure(p, err)
		}
		if planned.version != version || !slices.Equal(planned.archives, artifacts) {
			if err := h.repin(p, l, version, len(artifacts) > 0, planned, target, reporter(opts.report)); err != nil {
				return "", err
			}
			version, artifacts = planned.version, planned.archives
			entryName = p.entryName(version, target)
			entry, previousEntry = s.entry(entryName), s.entry(".previous-"+entryName)
			digests = nil
			for _, a := range artifacts {
				digests = append(digests, a.SHA256)
			}
			if err := h.settle(p, s, entry, previousEntry, previous, target); err != nil {
				return "", err
			}
		}
		// The closure the repository gives is the one installed already, as after an update that found only the pin to write
		if previous != nil && f.installed(p.Name, s.root, &version, l.identity(p.Name, target)) && h.verified(p, *previous, s, target) {
			if err := h.refreshEnv(p, f, s, entry, *previous, target); err != nil {
				return "", err
			}
			s.dropDownloads(artifacts)
			return entry, nil
		}
	}
	err = func() error {
		build := &Build{Ctx: ctx, Version: version, Target: target, Archives: artifacts, host: h, report: reporter(opts.report), logs: opts.logs,
			env: opts.child, closure: planned}
		staged, err := h.prepare(ctx, p, s, scratch, artifacts, build, opts)
		if err != nil {
			return err
		}
		if err := paused(ctx); err != nil {
			return err
		}
		if opts.step != nil {
			opts.step("verify", 0, 0, "")
		}
		reason, remedy := h.verify(p, staged, target), ""
		if reason != "" && p.Repair != nil {
			reason, remedy = p.Repair(ctx, h, build.report, staged, target, reason)
		}
		if reason != "" {
			return Failure(p.Name, "The downloaded copy did not pass its check: "+reason, remedy)
		}
		err = h.publishEntry(p, s, staged, entry, previousEntry, target, func() error {
			digest, err := treeDigest(entry)
			if err != nil {
				return err
			}
			return f.record(p.Name, fact{Entry: entryName, Version: version, Env: p.env(entry, target), Target: target, Artifacts: digests,
				Digest: digest}, s.root)
		})
		if err != nil {
			return err
		}
		s.dropDownloads(artifacts)
		return nil
	}()
	if err != nil {
		return "", installFailure(p, err)
	}
	if previous != nil && previous.Entry != "" {
		old := previous.Version + "/?"
		if len(previous.Artifacts) > 0 {
			old = previous.Version + "/" + short(previous.Artifacts[0])
		}
		fresh := version
		if len(artifacts) > 0 {
			fresh += "/" + short(artifacts[0].SHA256)
		}
		log.Info().Msgf("repair: %s re-realized %s -> %s", p.Name, old, fresh)
	}
	return entry, nil
}

// A failure of an install as the user reads it: an install failure and a paused download as they are, anything else as the package's own
// failure with the usual remedy, so one package that fails never stops the install of the others
func installFailure(p *Package, err error) error {
	if _, ok := errors.AsType[*InstallError](err); ok || IsDownload(err, Paused) {
		return err
	}
	return &InstallError{Package: p.Name, Cause: "It could not be installed: " + err.Error(), Remedy: usualRemedy, Err: err}
}

// Fetches, unpacks, merges and stages a pin's archives, the user told of each step with the archive it is on
func (h *Packages) prepare(ctx context.Context, p *Package, s *store, scratch string, artifacts Archives, build *Build, opts realizing) (string, error) {
	label := func(i int) string {
		if len(artifacts) > 1 {
			return fmt.Sprintf("%d/%d", i+1, len(artifacts))
		}
		return ""
	}
	tick := func(done, total int64, coverage []Coverage) error {
		if opts.step != nil && len(coverage) > 0 {
			active := coverage[len(coverage)-1].Key
			if i := slices.IndexFunc(artifacts, func(a Artifact) bool { return a.URL == active }); i >= 0 {
				opts.step("download", done, total, label(i))
			}
		}
		if opts.progress != nil {
			return opts.progress(done, total, coverage)
		}
		return nil
	}
	staged := filepath.Join(scratch, "tree")
	archives, err := s.fetch(ctx, opts.env, artifacts, scratch, tick)
	if err != nil {
		return "", err
	}
	for i, archive := range archives {
		if err := paused(ctx); err != nil {
			return "", err
		}
		if opts.step != nil {
			opts.step("unpack", 0, 0, label(i))
		}
		dest := staged
		if i > 0 {
			dest = filepath.Join(scratch, fmt.Sprintf("extra-%d", i))
		}
		build.Dir = dest
		switch {
		case p.Unpack != nil && !p.termux(build.Target):
			err = p.Unpack(build, archive)
		default:
			err = Extract(archive, dest)
		}
		if err != nil {
			return "", err
		}
		if i > 0 {
			if err := Merge(dest, staged); err != nil {
				return "", err
			}
		}
	}
	build.Dir = staged
	switch {
	case p.termux(build.Target):
		err = stageTermux(build, p)
	case p.Stage != nil:
		err = p.Stage(build)
	case !p.Nested:
		err = Flatten(staged)
	}
	return staged, err
}

// Records an entry's variables again when the declaration's changed, its digest still vouching for its bytes
func (h *Packages) refreshEnv(p *Package, f *facts, s *store, entry string, previous fact, target string) error {
	env := p.env(entry, target)
	if f.env(p.Name, s.root).equal(env) {
		return nil
	}
	previous.Env = env
	return f.record(p.Name, previous, s.root)
}

// Publishes a staged tree, the entry it replaces kept to roll back to until the facts are committed
func (h *Packages) publishEntry(p *Package, s *store, staged, entry, previousEntry, target string, commit func() error) error {
	keptLive := false
	if fsx.Lexists(entry) {
		if err := fsx.Retry(func() error { return os.Rename(entry, previousEntry) }); err != nil {
			live, lerr := treeDigest(entry)
			fresh, serr := treeDigest(staged)
			if h.verify(p, entry, target) != "" || lerr != nil || serr != nil || live != fresh {
				return err
			}
			log.Warn().Msgf("%s entry is in use but already matches the staged bytes, keeping it live", p.Name)
			keptLive = true
		}
	}
	err := func() error {
		if !keptLive {
			if err := s.publish(staged, filepath.Base(entry)); err != nil {
				return err
			}
		}
		if reason := h.verify(p, entry, target); reason != "" {
			return Failure(p.Name, "The installed copy did not pass its check: "+reason, "")
		}
		return commit()
	}()
	if err != nil {
		if fsx.IsDir(previousEntry) {
			if rerr := h.restore(s, entry, previousEntry); rerr != nil {
				return rerr
			}
		}
		return err
	}
	if fsx.IsDir(previousEntry) {
		s.discard(filepath.Base(previousEntry))
	}
	return nil
}

// Puts the previous tree back, both kept until the rename lands
func (h *Packages) restore(s *store, entry, previousEntry string) error {
	displaced := s.entry(".displaced-" + strs.Random(16))
	had := fsx.Lexists(entry)
	if had {
		if err := fsx.Retry(func() error { return os.Rename(entry, displaced) }); err != nil {
			return err
		}
	}
	if err := fsx.Retry(func() error { return os.Rename(previousEntry, entry) }); err != nil {
		if had {
			if rerr := fsx.Retry(func() error { return os.Rename(displaced, entry) }); rerr != nil {
				return rerr
			}
		}
		return err
	}
	if had {
		s.discard(filepath.Base(displaced))
	}
	return nil
}

// Finishes or undoes a publication an interrupted install left behind
func (h *Packages) settle(p *Package, s *store, entry, previousEntry string, previous *fact, target string) error {
	if !fsx.IsDir(previousEntry) {
		return nil
	}
	if previous != nil && previous.Entry == filepath.Base(entry) && h.verified(p, *previous, s, target) {
		s.discard(filepath.Base(previousEntry))
		return nil
	}
	return h.restore(s, entry, previousEntry)
}

// Releases the cached archives of a pin once its entry is published
func (s *store) dropDownloads(artifacts Archives) {
	for _, a := range artifacts {
		s.discard("fetch-" + a.SHA256)
	}
}

// One command's hold on the store's install lock and what it already checked under it
type operation struct {
	store   *store
	release func()
	checked map[string]bool
}

func (o *operation) lock(r Reporter) error {
	if o.release != nil {
		return nil
	}
	release, err := o.store.lock(r)
	if err != nil {
		return err
	}
	o.release = release
	return nil
}

func (o *operation) close() {
	clear(o.checked)
	if o.release != nil {
		o.release()
		o.release = nil
	}
}

// How ensure installs
type Ensuring struct {
	// Base environment of the runner and of what its install runs, the profile's own as its commands get it when nil
	Base map[string]string
	// A user asked for it, so the lazy install setting does not apply and the entries are checked again
	Explicit bool
	// Steps of each package's install as they go
	Step func(name, stage string, done, total int64, label string)
	// Download coverage, for a feature drawing its own progress
	Progress Progress
	// Where lock waits and build notes go
	Report Reporter
	op     *operation
}

// A package installed with what it needs, and the environment its programs run in
type Runner struct {
	Name string
	Env  map[string]string
}

// Command run with the runner's environment, a bare name found on the runner's PATH
func (r *Runner) Command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, Lookup(name, r.Env), args...)
	cmd.Env = proc.Environ(r.Env)
	proc.HideWindow(cmd)
	return cmd
}

// Makes a package and what it needs match their pins, installing what is missing when allowed with its downloads made in the profile's
// environment, and returns its runner. The profile of the settings uses it from then on, which keeps it on this computer while it does
func (h *Packages) Ensure(ctx context.Context, cfg *config.Config, name string, opts Ensuring) (*Runner, error) {
	target := CurrentTarget()
	chain, err := h.walk([]string{name}, target)
	if err != nil {
		return nil, err
	}
	base := opts.Base
	if base == nil {
		base = h.spawned(cfg)
	}
	l := h.lock()
	s := h.store()
	checked := map[string]bool{}
	if opts.op != nil {
		checked = opts.op.checked
		if err := opts.op.lock(opts.Report); err != nil {
			return nil, err
		}
	}
	var missing []*Package
	for _, p := range chain {
		key := p.Name + "\x00" + target
		if v, ok := l.version(p.Name); ok {
			key += "\x00" + v
		}
		if checked[key] {
			continue
		}
		loc, err := h.located(p, l, target, locating{verify: opts.Explicit})
		if err != nil {
			return nil, err
		}
		if loc == nil {
			missing = append(missing, p)
			continue
		}
		got, _ := loc.facts.get(p.Name)
		if err := h.refreshFound(p, loc, got, target, opts.op != nil, opts.Report); err != nil {
			return nil, err
		}
		checked[key] = true
	}
	// A program the image pins is the image's own, never fetched in a running container, even once it went missing from where the image
	// laid it out
	var pinned []*Package
	for _, p := range missing {
		if h.pinnedBy(p.Name) == "" {
			continue
		}
		if lost := h.Lost(p.Name); lost != "" {
			return nil, Failure(p.Name, lost, "Pull the current image of icebath and make the container again.")
		}
		pinned = append(pinned, p)
	}
	missing = slices.DeleteFunc(missing, func(p *Package) bool { return slices.Contains(pinned, p) })
	if len(missing) > 0 && !opts.Explicit && !h.LazyAllowed(cfg) {
		names := make([]string, len(missing))
		for i, p := range missing {
			names[i] = p.Name
		}
		return nil, refuseLazy(ctx, name, strs.And(names)+" installed", !chain[len(chain)-1].Internal)
	}
	// A feature in use asks before each download
	if len(missing) > 0 && !opts.Explicit {
		pins := func(p *Package) Archives {
			if pinned := l.artifacts(p.Name, target); len(pinned) > 0 {
				return pinned
			}
			return p.Pin.For(target)
		}
		if err := agree(ctx, name, missing, pins); err != nil {
			return nil, err
		}
	}
	if len(missing) > 0 {
		// What Program answered before is forgotten once the installs end, whichever way they end
		defer h.forgetPrograms()
		f, err := readFacts(s.root, false)
		if err != nil {
			return nil, err
		}
		for _, p := range missing {
			clear(checked)
			var step func(stage string, done, total int64, label string)
			if opts.Step != nil {
				step = func(stage string, done, total int64, label string) { opts.Step(p.Name, stage, done, total, label) }
			}
			if _, err := h.realize(ctx, p, l, f, s, target, realizing{step: step, progress: opts.Progress, held: opts.op != nil,
				report: opts.Report, logs: h.logsDir(cfg), env: cfg.Getenv, child: base}); err != nil {
				return nil, err
			}
		}
	}
	// A feature ran it for the profile, while what an install, check or update of Programs installs is recorded by the install alone
	if opts.op == nil && !chain[len(chain)-1].Internal {
		h.uses(cfg, name)
	}
	return &Runner{Name: name, Env: h.EnvFor([]string{name}, base)}, nil
}

// Records a found entry's variables again when the declaration's changed
func (h *Packages) refreshFound(p *Package, loc *location, got fact, target string, held bool, r Reporter) error {
	entry := loc.store.entry(got.Entry)
	if loc.facts.env(p.Name, loc.store.root).equal(p.env(entry, target)) {
		return nil
	}
	if !held {
		release, err := loc.store.lock(r)
		if err != nil {
			return err
		}
		defer release()
	}
	if err := loc.facts.reload(true); err != nil {
		return err
	}
	if previous, ok := loc.facts.get(p.Name); ok && previous.Entry == got.Entry {
		return h.refreshEnv(p, loc.facts, loc.store, entry, previous, target)
	}
	return nil
}

// Environment of installed packages and what they need over base, the variables of this machine alone when nil, never installing and
// skipping what is missing
func (h *Packages) EnvFor(names []string, base map[string]string) map[string]string {
	if base == nil {
		base = proc.Machine()
	}
	return compose(h.diffs(names), base)
}

// Recorded variables of the installed packages of names and their dependencies, dependencies first
func (h *Packages) diffs(names []string) []Env {
	target := CurrentTarget()
	l := h.lock()
	var diffs []Env
	for _, name := range names {
		chain, err := h.walk([]string{name}, target)
		if err != nil {
			continue
		}
		for _, p := range chain {
			if p.Internal {
				continue
			}
			if loc, err := h.located(p, l, target, locating{}); err == nil && loc != nil {
				diffs = append(diffs, loc.facts.env(p.Name, loc.store.root))
			}
		}
	}
	return diffs
}

// Variables over base, later ones winning, every PATH folder put first with the last package's first
func compose(diffs []Env, base map[string]string) map[string]string {
	env := make(map[string]string, len(base))
	for k, v := range base {
		env[k] = v
	}
	var dirs []string
	for i := len(diffs) - 1; i >= 0; i-- {
		for _, dir := range diffs[i].Path {
			if !slices.Contains(dirs, dir) {
				dirs = append(dirs, dir)
			}
		}
	}
	for _, diff := range diffs {
		for k, v := range diff.Vars {
			env[k] = v
		}
	}
	if len(dirs) > 0 {
		key := pathKey(env)
		value := strings.Join(dirs, string(os.PathListSeparator))
		if existing := env[key]; existing != "" {
			value += string(os.PathListSeparator) + existing
		}
		env[key] = value
	}
	return env
}

// Key of PATH in an environment, as Windows spells it there
func pathKey(env map[string]string) string {
	if runtime.GOOS == "windows" {
		for k := range env {
			if strings.EqualFold(k, "PATH") {
				return k
			}
		}
	}
	return "PATH"
}

// PATH folders of every installed package that goes on PATH and whose dependencies are all installed, dependents first
func (h *Packages) storeDirs() []string {
	target := CurrentTarget()
	l := h.lock()
	names := l.names()
	order := slices.Clone(names)
	for _, name := range names {
		chain, err := h.walk([]string{name}, target)
		if err != nil {
			continue
		}
		at := slices.Index(order, name)
		lowest := at
		for _, dep := range chain {
			if i := slices.Index(order, dep.Name); dep.Name != name && i >= 0 && i < lowest {
				lowest = i
			}
		}
		if lowest < at {
			order = slices.Insert(slices.Delete(order, at, at+1), lowest, name)
		}
	}
	found := map[string]*location{}
	locate := func(p *Package) *location {
		if loc, ok := found[p.Name]; ok {
			return loc
		}
		loc, _ := h.located(p, l, target, locating{})
		found[p.Name] = loc
		return loc
	}
	var dirs []string
	for _, name := range order {
		p, err := h.Package(name)
		if err != nil || p.Internal || !p.onPath() || p.Missing(target) != "" {
			continue
		}
		loc := locate(p)
		if loc == nil {
			continue
		}
		chain, err := h.walk([]string{name}, target)
		if err != nil || slices.ContainsFunc(chain, func(dep *Package) bool { return dep.Missing(target) == "" && locate(dep) == nil }) {
			continue
		}
		for _, dir := range loc.facts.env(name, loc.store.root).Path {
			if dir != "" && !slices.Contains(dirs, dir) {
				dirs = append(dirs, dir)
			}
		}
	}
	return dirs
}

// PATH for the user's own commands: the folders of the installed packages behind the user's entries, so a tool the user installed wins,
// and the package manager's Python just before the Windows Store alias folder whose python only opens the Store
func (h *Packages) Path(path string) string {
	store := h.storeDirs()
	if len(store) == 0 {
		return path
	}
	fold := func(dir string) string {
		if runtime.GOOS == "windows" {
			return strings.ToLower(filepath.Clean(dir))
		}
		return dir
	}
	ours := map[string]bool{}
	for _, dir := range store {
		ours[fold(dir)] = true
	}
	var kept []string
	for _, entry := range filepath.SplitList(path) {
		if entry != "" && !ours[fold(entry)] {
			kept = append(kept, entry)
		}
	}
	python := map[string]bool{}
	for _, diff := range h.diffs([]string{Python}) {
		for _, dir := range diff.Path {
			python[fold(dir)] = true
		}
	}
	cut := len(kept)
	if i := slices.IndexFunc(kept, storeAlias); i >= 0 {
		cut = i
	}
	var early, late []string
	for _, dir := range store {
		if python[fold(dir)] {
			early = append(early, dir)
		} else {
			late = append(late, dir)
		}
	}
	return strings.Join(strs.Unique(slices.Concat(kept[:cut], early, kept[cut:], late)), string(os.PathListSeparator))
}

// The Windows app alias folder whose python.exe only opens the Store, a Store Python shipping python3.N.exe being real
func storeAlias(dir string) bool {
	clean := filepath.Clean(dir)
	if !strings.EqualFold(filepath.Base(clean), "WindowsApps") || !strings.EqualFold(filepath.Base(filepath.Dir(clean)), "Microsoft") {
		return false
	}
	found, _ := filepath.Glob(filepath.Join(clean, "python3.*.exe"))
	return len(found) == 0
}

// GitBash returns the bash from the package manager's Git for Windows, which runs shell commands on Windows. It is empty on other systems
// or when Git for Windows is not installed.
func (h *Packages) GitBash() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	p, err := h.Package(Git)
	if err != nil {
		return ""
	}
	got, err := h.installed(p, true)
	if err != nil || got == nil {
		return ""
	}
	for _, candidate := range []string{filepath.Join(got.Path, "usr", "bin", "bash.exe"), filepath.Join(got.Path, "bin", "bash.exe")} {
		if fsx.IsFile(candidate) {
			if r, err := run(context.Background(), command{argv: []string{candidate, "-c", "exit 0"}, env: proc.Machine(), timeout: 5 * time.Second}); err == nil &&
				r.code == 0 {
				return candidate
			}
		}
	}
	return ""
}

// short returns a digest's first twelve characters, for the repair log line.
func short(digest string) string {
	return digest[:min(12, len(digest))]
}
