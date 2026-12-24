package packages

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	packagesconfig "github.com/lotekrelay/icebath/v2/internal/packages/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// location pairs the package store with loaded facts for an installed package.
type location struct {
	store *store
	facts *facts
}

func (l *location) entry(name string) string {
	got, _ := l.facts.get(name)
	return l.store.entry(got.Entry)
}

// locating configures how located inspects an installed entry.
type locating struct {
	// Recompute tree digest and run verification checks.
	verify bool
	// Allow entries matching an earlier pin.
	outdated bool
	// Do not chmod missing executable permissions.
	noHeal bool
}

// located returns the store location for p on target if installed (optionally allowing outdated pins), or nil.
func (h *Packages) located(p *Package, l *lockfile, target string, opts locating) (*location, error) {
	s := h.store()
	f, err := readFacts(s.root, false)
	if err != nil {
		return nil, err
	}
	var version *string
	if v, ok := l.version(p.Name); ok {
		version = &v
	}
	// Another installation's selection may be on top, while this installation's own pin can still be in the history.
	f = f.pinned(p.Name, version, l.identity(p.Name, target))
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
	// A Termux entry is valid only while all its linked Termux libraries remain present.
	if p.termux(target) && !termuxLinked(entry) {
		return nil, nil
	}
	if opts.verify && !h.verified(p, got, s, target) {
		return nil, nil
	}
	loc := &location{store: s, facts: f}
	if f.matches(p.Name, version, l.identity(p.Name, target)) && l.planned(p, target) {
		return loc, nil
	}
	if opts.outdated && got.Target == target && len(got.Artifacts) > 0 && got.Digest != "" {
		return loc, nil
	}
	return nil, nil
}

// heal restores executable permission bits on bin when allowed, returning false if unusable.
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

// verified reports whether an installed entry passes verification and matches its recorded tree digest.
func (h *Packages) verified(p *Package, got fact, s *store, target string) bool {
	entry := s.entry(got.Entry)
	if h.verify(p, entry, target) != "" || got.Digest == "" {
		return false
	}
	digest, err := treeDigest(entry)
	return err == nil && digest == got.Digest
}

// Installed describes an installed package entry.
type Installed struct {
	// Store entry directory.
	Path    string
	Version string
	// Binary path, empty if the package has no single binary.
	Binary string
}

// Installed returns metadata for an installed non-internal package without installing it.
func (h *Packages) Installed(name string, outdated bool) (*Installed, error) {
	p, err := h.Package(name)
	if err != nil {
		return nil, err
	}
	if p.Internal {
		return nil, fmt.Errorf("%s is an internal package manager tool and cannot be requested directly", name)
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

// UVLauncher returns the installed uv or uvx binary path, or "" if uv is not installed.
func (h *Packages) UVLauncher(name string) (string, error) {
	if name != "uv" && name != "uvx" {
		return "", fmt.Errorf("%s is not a uv launcher. Name uv or uvx.", name)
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

// Missing returns the incompatibility reason for name on the current target, or "" if supported.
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

// refuseLazy records and returns an error when on-demand installation is disabled.
func refuseLazy(ctx context.Context, name, what string, listed bool) *InstallError {
	remedy := "Turn on Download when needed (" + packagesconfig.LazyInstalls + ")."
	if listed {
		remedy = "Turn on Download when needed (" + packagesconfig.LazyInstalls + "), or install it with /programs install " + name + "."
	}
	err := Failure(name, "Requires "+what+", and on-demand downloads are disabled.", remedy)
	receiptOf(ctx).refuse(err.Error())
	return err
}

// Consent prompts whether a feature may install a missing program, returning nil if approved.
type Consent func(ctx context.Context, program, about string) error

// consentKey is the context key for Consent.
type consentKey struct{}

// WithConsent attaches a Consent callback to ctx for on-demand installs.
func WithConsent(ctx context.Context, ask Consent) context.Context {
	return context.WithValue(ctx, consentKey{}, ask)
}

// agree prompts once per missing program before downloading, including total size when known.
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

// agreeTo invokes the context's Consent callback for program, failing if none is available.
func agreeTo(ctx context.Context, name, program, about string) error {
	ask, _ := ctx.Value(consentKey{}).(Consent)
	if ask == nil {
		err := Failure(name, "Requires "+program+", and no consent handler is available to approve the download.",
			"Install it with /programs install "+program+".")
		receiptOf(ctx).refuse(err.Error())
		return err
	}
	return ask(ctx, program, about)
}

// realizing configures realization of a pinned package into the store.
type realizing struct {
	// Progress callback for download, unpack, and verify stages.
	step func(stage string, done, total int64, label string)
	// Raw range coverage callback for callers that track download progress themselves.
	progress Progress
	// True when the caller already owns the store install lock.
	held   bool
	report Reporter
	// Directory for full failure logs under the active profile.
	logs string
	// Environment used for downloads (proxy and TLS roots).
	env httpx.Env
	// Environment passed to child build processes.
	child map[string]string
	// The run's profile config, so a repair hook asks that profile for a sudo password
	cfg *config.Config
}

// realize installs or verifies a pinned package into the store and updates facts.json.
func (h *Packages) realize(ctx context.Context, p *Package, l *lockfile, f *facts, s *store, target string, opts realizing) (string, error) {
	version, pinned := l.version(p.Name)
	if !pinned && !p.termux(target) {
		return "", Failure(p.Name, "No version is pinned.", "/programs pin "+p.Name+" <version> pins one.")
	}
	if reason := p.unavailable(target); reason != "" {
		return "", Failure(p.Name, fmt.Sprintf("Unsupported on %s: %s", target, reason), "none")
	}
	entryName := p.entryName(version, target)
	entry := s.entry(entryName)
	artifacts := l.artifacts(p.Name, target)
	var digests []string
	for _, a := range artifacts {
		digests = append(digests, a.SHA256)
	}
	if !opts.held {
		release, err := s.lock(ctx, opts.report)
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
	// A row another installation keeps for this same entry is judged instead of the selection, and re-selected when it holds.
	selected := f
	if i := slices.IndexFunc(f.variants(p.Name), func(row fact) bool { return row.Entry == entryName }); i > 0 {
		row := f.variants(p.Name)[i]
		previous, selected = &row, f.view(p.Name, row)
	}
	previousEntry := s.entry(".previous-" + entryName)
	if err := h.settle(p, s, entry, previousEntry, previous, target); err != nil {
		return "", err
	}
	s.reclaim()
	// Require a pinned closure before treating a Termux package as installed.
	if previous != nil && (len(artifacts) > 0 || !p.termux(target)) && selected.installed(p.Name, s.root, &version, l.identity(p.Name, target)) &&
		h.verified(p, *previous, s, target) {
		if err := h.reselect(p, f, s, entry, *previous, target); err != nil {
			return "", err
		}
		s.dropDownloads(artifacts)
		return entry, nil
	}
	if len(artifacts) == 0 && !p.termux(target) {
		return "", Failure(p.Name, fmt.Sprintf("Pinned version %s has no download for %s.", version, target),
			"/programs pin "+p.Name+" <version> pins another version.")
	}
	scratch, cleanup, err := s.scratch()
	if err != nil {
		return "", err
	}
	defer cleanup()
	// On Termux, resolve the current repository closure and update the local pin if it changed.
	var planned *closure
	if p.termux(target) {
		if planned, err = h.plan(ctx, opts.env, p, target, s, scratch, opts.report); err != nil {
			return "", installFailure(p, s.root, err)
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
		// Check if the resolved closure matches the already-installed entry.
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
			reason, remedy = p.Repair(ctx, h, opts.cfg, build.report, staged, target, reason)
		}
		if reason != "" {
			return Failure(p.Name, "Verification failed: "+reason, remedy)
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
		return "", installFailure(p, s.root, err)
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

// installFailure wraps non-InstallError, non-Paused errors as an InstallError for package p, naming the one step that helps when the
// failure is a store entry under root this user is locked out of.
func installFailure(p *Package, root string, err error) error {
	if _, ok := errors.AsType[*InstallError](err); ok || IsDownload(err, Paused) {
		return err
	}
	remedy := usualRemedy
	if entry := deniedEntry(err, root); entry != "" {
		remedy = deniedRemedy(entry)
	}
	return &InstallError{Package: p.Name, Cause: "Installation failed: " + err.Error(), Remedy: remedy, Err: err}
}

// deniedEntry returns the store entry under root that err was refused on when this user cannot even list it, or "". An elevated
// install can publish an entry whose permissions leave the user out entirely, and every later rename, read, or launch is then refused
// however often it is retried. A file another process holds open still lists, so this tells the two apart.
func deniedEntry(err error, root string) string {
	if !errors.Is(err, fs.ErrPermission) {
		return ""
	}
	var paths []string
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		paths = append(paths, pe.Path)
	}
	if le, ok := errors.AsType[*os.LinkError](err); ok {
		paths = append(paths, le.Old, le.New)
	}
	for _, path := range paths {
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		entry := filepath.Join(root, strings.Split(rel, string(filepath.Separator))[0])
		if _, err := os.ReadDir(entry); errors.Is(err, fs.ErrPermission) {
			return entry
		}
	}
	return ""
}

// deniedRemedy returns the one step that gives this user back a store entry they are locked out of.
func deniedRemedy(entry string) string {
	if runtime.GOOS == "windows" {
		// A single-quoted PowerShell literal passes $ and backticks through, and any quote-class character inside is doubled.
		var b strings.Builder
		b.WriteByte('\'')
		for _, r := range entry {
			if strings.ContainsRune("'\u2018\u2019\u201a\u201b", r) {
				b.WriteRune(r)
			}
			b.WriteRune(r)
		}
		b.WriteByte('\'')
		return `Open PowerShell with "Run as administrator" and run icacls ` + b.String() + ` /reset /t /c /q, which gives the entry the ` +
			"tools folder's permissions back, then try again."
	}
	return "Give this user read access to " + entry + " again with chown or chmod, then try again."
}

// prepare downloads, extracts, merges, and stages all archives for a package build.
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

// reselect records an installed row as name's selection when it is not already (claiming it for this installation), and otherwise
// refreshes its recorded environment.
func (h *Packages) reselect(p *Package, f *facts, s *store, entry string, row fact, target string) error {
	if got, ok := f.get(p.Name); ok && got.Entry == row.Entry && slices.Contains(got.Owners, owner(s.root)) {
		return h.refreshEnv(p, f, s, entry, got, target)
	}
	row.Env = p.env(entry, target)
	return f.record(p.Name, row.row(), s.root)
}

// refreshEnv updates recorded environment variables in facts.json when a package declaration changes.
func (h *Packages) refreshEnv(p *Package, f *facts, s *store, entry string, previous fact, target string) error {
	env := p.env(entry, target)
	if f.env(p.Name, s.root).equal(env) {
		return nil
	}
	previous.Env = env
	return f.record(p.Name, previous.row(), s.root)
}

// publishEntry atomically replaces entry with staged, rolling back if verification or commit fails.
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
			return Failure(p.Name, "Post-install verification failed: "+reason, "")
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

// restore rolls back entry to previousEntry.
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

// settle completes or rolls back an interrupted publish from a prior run.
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

// dropDownloads deletes cached fetched archives for artifacts after publishing.
func (s *store) dropDownloads(artifacts Archives) {
	for _, a := range artifacts {
		s.discard("fetch-" + a.SHA256)
	}
}

// operation tracks a shared store lock and already-verified packages across a batch command.
type operation struct {
	store   *store
	release func()
	checked map[string]bool
	// Trusts recorded digests of installed entries instead of re-hashing them.
	trust bool
}

func (o *operation) lock(ctx context.Context, r Reporter) error {
	if o.release != nil {
		return nil
	}
	release, err := o.store.lock(ctx, r)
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

// Ensuring configures Ensure.
type Ensuring struct {
	// Base environment for the runner and builds, the profile's spawned environment when nil.
	Base map[string]string
	// True for user-initiated operations, which bypass LazyInstalls and force re-verification.
	Explicit bool
	// Per-stage progress callback.
	Step func(name, stage string, done, total int64, label string)
	// Download range coverage callback.
	Progress Progress
	// Reporter for lock waits and status messages.
	Report Reporter
	op     *operation
}

// Runner bundles a verified package name with its composed runtime environment.
type Runner struct {
	Name string
	Env  map[string]string
}

// Command creates an exec.Cmd configured with the runner's environment and PATH lookup.
func (r *Runner) Command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, Lookup(name, r.Env), args...)
	cmd.Env = proc.Environ(r.Env)
	proc.HideWindow(cmd)
	return cmd
}

// Ensure verifies and (if allowed) installs name and its dependencies, records profile usage, and returns a Runner.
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
		if err := opts.op.lock(ctx, opts.Report); err != nil {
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
		loc, err := h.located(p, l, target, locating{verify: opts.Explicit && (opts.op == nil || !opts.op.trust)})
		if err != nil {
			return nil, err
		}
		if loc == nil {
			missing = append(missing, p)
			continue
		}
		got, _ := loc.facts.get(p.Name)
		if err := h.refreshFound(ctx, p, loc, got, target, opts.op != nil, opts.Report); err != nil {
			return nil, err
		}
		checked[key] = true
	}
	// Image-pinned programs are built into the container image and are never downloaded at runtime.
	var pinned []*Package
	for _, p := range missing {
		if h.pinnedBy(p.Name) == "" {
			continue
		}
		if lost := h.Lost(p.Name); lost != "" {
			return nil, Failure(p.Name, lost, "Pull the current icebath image and recreate the container.")
		}
		pinned = append(pinned, p)
	}
	missing = slices.DeleteFunc(missing, func(p *Package) bool { return slices.Contains(pinned, p) })
	if len(missing) > 0 && !opts.Explicit && !h.LazyAllowed(cfg) {
		names := make([]string, len(missing))
		for i, p := range missing {
			names[i] = p.Name
		}
		return nil, refuseLazy(ctx, name, strs.And(names), !chain[len(chain)-1].Internal)
	}
	// Prompt for consent on implicit (on-demand) installs.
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
		// Invalidate cached Program lookup results after any install attempt.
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
				report: opts.Report, logs: h.logsDir(cfg), env: cfg.Getenv, child: base, cfg: cfg}); err != nil {
				return nil, err
			}
		}
	}
	// Profile usage is recorded for feature-triggered ensures. Explicit operations, such as /programs install, manage choices directly.
	if opts.op == nil && !chain[len(chain)-1].Internal {
		h.uses(cfg, name)
	}
	return &Runner{Name: name, Env: h.EnvFor([]string{name}, base)}, nil
}

// refreshFound updates recorded environment variables for an existing store entry if changed.
func (h *Packages) refreshFound(ctx context.Context, p *Package, loc *location, got fact, target string, held bool, r Reporter) error {
	entry := loc.store.entry(got.Entry)
	if loc.facts.env(p.Name, loc.store.root).equal(p.env(entry, target)) {
		return nil
	}
	if !held {
		release, err := loc.store.lock(ctx, r)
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

// EnvFor composes environment overrides for installed packages and their dependencies over base without installing.
func (h *Packages) EnvFor(names []string, base map[string]string) map[string]string {
	if base == nil {
		base = proc.Machine()
	}
	return compose(h.diffs(names), base)
}

// diffs collects recorded Env entries for names and their dependencies in dependency order.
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

// compose merges Env entries over base, prepending PATH directories in precedence order.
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
			// Windows names are case-insensitive: a surviving twin in another case would leave the child's pick between the two undefined.
			if runtime.GOOS == "windows" {
				for existing := range env {
					if existing != k && strings.EqualFold(existing, k) {
						delete(env, existing)
					}
				}
			}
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

// pathKey returns the case-accurate PATH variable name in env (needed on Windows).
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

// storeDirs returns PATH directories for all installed non-internal packages with all dependencies installed.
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

// Path adds installed store directories to path: after the user's entries (managed Python still before any WindowsApps Store alias),
// or ahead of them when Managed programs first is on, so pinned programs win over copies that sort earlier.
func (h *Packages) Path(path string) string {
	store := h.storeDirs()
	if len(store) == 0 {
		return path
	}
	if h.config.GetBool(packagesconfig.StoreFirst) {
		return storeFirst(path, store)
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

// storeFirst returns path with the store directories moved to its front, each package ahead of its dependencies.
func storeFirst(path string, store []string) string {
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
	out := slices.Clone(store)
	for _, entry := range filepath.SplitList(path) {
		if entry != "" && !ours[fold(entry)] {
			out = append(out, entry)
		}
	}
	return strings.Join(strs.Unique(out), string(os.PathListSeparator))
}

// storeAlias reports whether dir is the WindowsApps Store stub folder lacking a real python3.N.exe.
func storeAlias(dir string) bool {
	clean := filepath.Clean(dir)
	if !strings.EqualFold(filepath.Base(clean), "WindowsApps") || !strings.EqualFold(filepath.Base(filepath.Dir(clean)), "Microsoft") {
		return false
	}
	found, _ := filepath.Glob(filepath.Join(clean, "python3.*.exe"))
	return len(found) == 0
}

// GitBash returns the bash.exe path from managed Git for Windows, or "" if unavailable.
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
