package extensions

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	extensionspackages "github.com/nickheyer/icebath/v2/internal/extensions/packages"
	"github.com/nickheyer/icebath/v2/internal/git"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/stylefile"
)

// How long an inspected source waits for the user's answer before icebath drops it, and how long files that a review staged or an install
// moved aside may stay in the profile's cache before icebath deletes them, in case the icebath that left them there ended during an install
const (
	reviewLife = 30 * time.Minute
	leftLife   = 24 * time.Hour
)

// A GitHub shorthand, owner/repository, such as nickheyer/clock-widget
var shorthand = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// Review describes an inspected source, shown to the user before it is installed
type Review struct {
	Token    string
	Manifest *Manifest
	Record   Record
	// The catalog entry the source comes from. Nil when the source is an address
	Entry *Entry
	// The extension in the profile that it replaces. Nil when it is a new extension
	Replaces *Extension
	// The scan report, empty when the scan was off or found nothing. Dangerous and Caution say whether the scan found something dangerous
	// or something to look at
	Report    string
	Dangerous bool
	Caution   bool
	// What it may do, and whether it reaches past what the user agreed to for the extension it replaces
	Grants  []string
	Widened bool
	// Variables it needs that the profile has not set
	Missing []EnvSpec
	// Notes for the user, such as known issues with a catalog entry
	Notes []string
	// Built from its Go source as it installs, its entry missing from the source
	Builds bool
}

// A source inspected and waiting for the user's answer
type review struct {
	Review
	profile string
	staged  string
	expires time.Time
}

// Inspect looks at a source without installing it: a catalog entry by name, a GitHub owner/repo, a git address, or a folder on this
// computer, with a folder in the repository after # and a ref after @. The files stay staged in the profile's cache until they are
// installed or the review runs out
func (h *Extensions) Inspect(ctx context.Context, cfg *config.Config, source, ref string) (*Review, error) {
	defer h.working(cfg.Profile())()
	h.expire(cfg)
	source = strings.TrimSpace(source)
	if source == "" {
		return nil, errors.New("Say what to install: a name of the catalog, owner/repo, a git address or a folder.")
	}
	token := strs.Random(12)
	staged := filepath.Join(cacheFolder(cfg, "staging"), token)
	r := &review{Review: Review{Token: token}, profile: cfg.Profile(), staged: staged, expires: time.Now().Add(reviewLife)}
	entries, removed, _ := h.Offered(ctx, cfg, false)
	if err := h.stage(ctx, cfg, r, source, ref, entries); err != nil {
		os.RemoveAll(staged)
		return nil, err
	}
	if err := h.examine(ctx, cfg, r, removed); err != nil {
		os.RemoveAll(staged)
		return nil, err
	}
	h.mu.Lock()
	h.reviews[token] = r
	h.mu.Unlock()
	return &r.Review, nil
}

// stage copies the source files into the staging folder and records where they came from
func (h *Extensions) stage(ctx context.Context, cfg *config.Config, r *review, source, ref string, entries []Entry) error {
	if at := slices.IndexFunc(entries, func(e Entry) bool { return e.Name == source }); at >= 0 {
		entry := entries[at]
		r.Entry = &entry
		if problem := entry.Problem(); problem != "" {
			return fmt.Errorf("%s can't be installed here. %s", entry.Name, problem)
		}
		r.Notes = append(r.Notes, entry.Issues...)
		r.Record = Record{Source: FromCatalog, Entry: entry.Name, Tier: entry.Tier, URL: entry.Repo, Commit: entry.Commit,
			Subdir: entry.Subdir}
		return h.clone(ctx, cfg, r, entry.Repo, "", entry.Commit, entry.Subdir)
	}
	if source == "." || source == ".." || strings.HasPrefix(source, "./") || strings.HasPrefix(source, "../") {
		// The server may run in another folder than the window, so a folder is named whole
		return errors.New("Give the folder's absolute path, such as ~/code/my-extension.")
	}
	if folder, ok := localFolder(source); ok {
		if !fsx.IsDir(folder) {
			return fmt.Errorf("There is no folder at %s.", folder)
		}
		r.Record = Record{Source: FromFolder, URL: folder}
		return copyFolder(folder, r.staged)
	}
	address, subdir, _ := strings.Cut(source, "#")
	// A ref follows the last @, except the @ that ends an ssh user such as git@
	if at := strings.LastIndex(address, "@"); at > 0 && !strings.Contains(address[at:], "/") &&
		(at != strings.Index(address, "@") || !strings.HasPrefix(address, "git@") && !strings.HasPrefix(address, "ssh://")) {
		address, ref = address[:at], cmp.Or(ref, address[at+1:])
	}
	switch {
	case shorthand.MatchString(address):
		address = "https://github.com/" + address
	case strings.HasPrefix(address, "https://"), strings.HasPrefix(address, "ssh://"), strings.HasPrefix(address, "git@"):
	case strings.HasPrefix(address, "http://"):
		return errors.New("Extensions are fetched over https or ssh, not http.")
	default:
		return fmt.Errorf("%s is not a catalog name, owner/repo, git address or folder.", source)
	}
	subdir = strings.Trim(subdir, "/")
	if subdir != "" && !filepath.IsLocal(filepath.FromSlash(subdir)) {
		return errors.New("The folder after # must be inside the repository.")
	}
	r.Record = Record{Source: FromGit, URL: address, Ref: ref, Subdir: subdir}
	return h.clone(ctx, cfg, r, address, ref, "", subdir)
}

// localFolder gives the folder a source points to when the source is an absolute path or a path under ~ on this computer. False for any
// other source
func localFolder(source string) (string, bool) {
	expanded := fsx.ExpandHome(source)
	if expanded == source && !filepath.IsAbs(source) {
		return "", false
	}
	return filepath.Clean(expanded), filepath.IsAbs(expanded)
}

// clone clones a repository into a folder beside the staging folder, then copies the extension's folder into the staging folder and
// records the clone's commit. A requested commit is checked out and must be the commit the clone ends at.
func (h *Extensions) clone(ctx context.Context, cfg *config.Config, r *review, address, ref, commit, subdir string) error {
	limit := cfg.GetDuration(extensionsconfig.DownloadLimit)
	work := r.staged + ".clone"
	defer os.RemoveAll(work)
	args := []string{"clone", "--quiet", "--no-tags"}
	if commit == "" {
		args = append(args, "--depth", "1")
		if ref != "" {
			args = append(args, "--branch", ref)
		}
	}
	if err := os.MkdirAll(filepath.Dir(work), 0o755); err != nil {
		return err
	}
	base := h.terminal.ChildEnv(cfg, nil)
	result, err := git.Fetch(ctx, "", limit, address, base, cfg.Getenv, append(args, "--", address, work)...)
	if err != nil {
		return fmt.Errorf("Couldn't download %s: %w", address, err)
	}
	if result.Code != 0 {
		return fmt.Errorf("Couldn't download %s: %s", address, strings.TrimSpace(cmp.Or(result.Stderr, result.Stdout)))
	}
	env := git.Env(ctx, base)
	if commit != "" {
		if result, err := git.Run(ctx, work, env, limit, nil, "checkout", "--quiet", "--detach", commit); err != nil || result.Code != 0 {
			return fmt.Errorf("%s does not have the catalog's pinned commit %s.", address, commit)
		}
	}
	head, ok := git.Output(ctx, work, env, time.Minute, "rev-parse", "HEAD")
	if !ok {
		return fmt.Errorf("Couldn't read the downloaded commit for %s.", address)
	}
	if commit != "" && head != commit {
		return fmt.Errorf("%s is at %s, not at the catalog's pinned commit %s.", address, head, commit)
	}
	r.Record.Commit = head
	root := work
	if subdir != "" {
		root = filepath.Join(work, filepath.FromSlash(subdir))
		if !fsx.IsDir(root) {
			return fmt.Errorf("%s has no folder %s.", address, subdir)
		}
	}
	return copyFolder(root, r.staged)
}

// Examiner is a registrant that reads what an extension folder brings for it, such as language packs, when the extension is inspected
// before an install or an update. An error refuses the folder and is worded for the user. The lines Examine returns say what the
// extension brings for the registrant, and the review shows them before the install
type Examiner interface {
	Examine(cfg *config.Config, manifest *Manifest, dir string) ([]string, error)
}

// Examine collects the lines every examining registrant gives for the folder, in the order they were registered. The first error refuses
// the folder
func (r *Registry) Examine(cfg *config.Config, manifest *Manifest, dir string) ([]string, error) {
	var out []string
	for _, registrant := range r.registrants {
		examiner, ok := registrant.(Examiner)
		if !ok {
			continue
		}
		notes, err := examiner.Examine(cfg, manifest, dir)
		if err != nil {
			return nil, err
		}
		out = append(out, notes...)
	}
	return out, nil
}

// examine reads what was staged: the manifest, the extension it replaces, the styles, the lines from registrants that examine extensions,
// the scan, what it may do and the variables it lacks
func (h *Extensions) examine(ctx context.Context, cfg *config.Config, r *review, removed []Removed) error {
	manifest, err := ReadManifest(r.staged)
	if err != nil {
		return err
	}
	r.Manifest = manifest
	if r.Entry != nil && manifest.Name != r.Entry.Name {
		// Without this check, a catalog entry could replace another extension in the profile, even a default extension, without asking
		return fmt.Errorf("The catalog lists %s, but its manifest says %s, so it was not installed.", r.Entry.Name, manifest.Name)
	}
	if gone, ok := pulled(removed, manifest.Name, r.Record.URL); ok {
		return errors.New(gone.told(manifest.Name))
	}
	if manifest.Code() && !slices.Contains(h.Forms(), manifest.Runtime) {
		return fmt.Errorf("%s runs as %s, which this build of icebath can't run.", manifest.Name, manifest.Runtime)
	}
	if Older(manifest.Icebath) {
		return fmt.Errorf("%s needs icebath %s or newer.", manifest.Name, manifest.Icebath)
	}
	if manifest.Runtime == "" && len(manifest.Adds.Tools)+len(manifest.Adds.Hooks) > 0 {
		return fmt.Errorf("%s says it adds tools or hooks but has no code to run them.", manifest.Name)
	}
	for _, file := range manifest.Styles {
		if _, err := readStyle(r.staged, file); err != nil {
			return fmt.Errorf("The style %s in %s can't be used. %w", file, manifest.Name, err)
		}
	}
	notes, err := h.Examine(cfg, manifest, r.staged)
	if err != nil {
		return err
	}
	r.Notes = append(r.Notes, notes...)
	if manifest.Code() && !fsx.Exists(filepath.Join(r.staged, filepath.FromSlash(manifest.Entry[0]))) {
		if !fsx.IsFile(filepath.Join(r.staged, "go.mod")) {
			return fmt.Errorf("%s has no %s, the file its manifest says starts it.", manifest.Name, manifest.Entry[0])
		}
		r.Builds = true
	}
	r.Record.Reach = manifest.Reach()
	if existing, ok := h.Extension(cfg, manifest.Name); ok {
		r.Replaces = existing
		r.Widened = !existing.Record.Reach.Covers(r.Record.Reach)
	}
	r.Grants = h.Allows(manifest)
	switch manifest.Runtime {
	case Program:
		r.Grants = append([]string{"Runs as a program on this computer, with your access to it."}, r.Grants...)
	case Wasm:
		r.Grants = append([]string{"Runs sealed inside icebath, reaching only what is listed here."}, r.Grants...)
	}
	for _, spec := range manifest.Needs {
		if _, set := cfg.LookupEnv(spec.Name); !set {
			r.Missing = append(r.Missing, spec)
		}
	}
	if r.Record.Digest, err = digest(r.staged); err != nil {
		return err
	}
	if cfg.GetBool(extensionsconfig.Scan) {
		trust := "community"
		if r.Entry != nil && slices.Contains(defaultTiers, r.Entry.Tier) {
			trust = "trusted"
		}
		verdict, scanned, err := h.skills.Scan(ctx, cfg, r.staged, trust)
		if err != nil {
			return fmt.Errorf("Couldn't scan %s: %w", manifest.Name, err)
		}
		if scanned && verdict.Level != "safe" {
			r.Report = strings.TrimSpace(verdict.Report)
			r.Dangerous, r.Caution = !verdict.Allowed, verdict.Allowed
		}
	}
	return nil
}

// readStyle reads a style file that an extension ships, by its path inside the extension folder, and checks it. When the file breaks the
// format, the error is a *stylefile.Error
func readStyle(dir, file string) (stylefile.File, error) {
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(file)))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return stylefile.File{}, errors.New("The file is not in the extension folder.")
	case err != nil:
		return stylefile.File{}, fmt.Errorf("Couldn't read the file: %w", err)
	}
	return stylefile.Parse(styleName(file), data)
}

// Install moves what a review staged into the extensions folder, over the extension it replaces. It builds Go source first, writes the
// record, saves the given variables in the profile's keys file and turns the extension on. Something dangerous that the scan found stops
// the install unless the user installs it anyway
func (h *Extensions) Install(ctx context.Context, cfg *config.Config, token string, values map[string]string, anyway bool) (*Extension, error) {
	defer h.working(cfg.Profile())()
	// The update loop counts what is installed, so it looks again
	defer h.rouse()
	r := h.take(cfg, token)
	if r == nil {
		return nil, errors.New("This extension is no longer waiting to be installed. Look at it again first.")
	}
	defer os.RemoveAll(r.staged)
	name := r.Manifest.Name
	if r.Dangerous && !anyway {
		return nil, fmt.Errorf("The scan found something dangerous in %s, so it was not installed.", name)
	}
	if r.Builds {
		if err := h.build(ctx, cfg, r.staged, r.Manifest); err != nil {
			return nil, err
		}
	}
	for _, spec := range r.Manifest.Needs {
		if value := strings.TrimSpace(values[spec.Name]); value != "" {
			if err := cfg.SaveEnv(spec.Name, value); err != nil {
				return nil, err
			}
		}
	}
	now := time.Now().UTC()
	r.Record.Installed = now
	if r.Replaces != nil {
		r.Record.Installed, r.Record.Updated = cmp.Or(r.Replaces.Record.Installed, now), now
	}
	if err := writeRecord(r.staged, r.Record); err != nil {
		return nil, err
	}
	folder := Folder(cfg)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return nil, err
	}
	h.stopOne(cfg.Profile(), name)
	target := filepath.Join(folder, name)
	old := filepath.Join(cacheFolder(cfg, "replaced"), name+"-"+token)
	if r.Replaces != nil {
		if err := os.MkdirAll(filepath.Dir(old), 0o755); err != nil {
			return nil, err
		}
		if err := fsx.Retry(func() error { return os.Rename(target, old) }); err != nil {
			return nil, err
		}
	}
	if err := fsx.Retry(func() error { return os.Rename(r.staged, target) }); err != nil {
		if r.Replaces != nil {
			os.Rename(old, target)
		}
		return nil, err
	}
	h.folders.forget(target)
	os.RemoveAll(old)
	on := r.Replaces == nil || r.Replaces.On
	if err := cfg.Set(extensionsconfig.Of(name, extensionsconfig.Enabled), on); err != nil {
		return nil, err
	}
	if err := h.turned(cfg, name, on); err != nil {
		return nil, err
	}
	h.mu.Lock()
	delete(h.updates, guestKey{cfg.Profile(), name})
	h.mu.Unlock()
	e, ok := h.Extension(cfg, name)
	switch {
	case !ok:
		h.withdraw(cfg.Profile(), name)
		return nil, fmt.Errorf("%s was installed, but its folder then disappeared from the extensions folder.", name)
	case on:
		h.announce(cfg, e)
	default:
		h.withdraw(cfg.Profile(), name)
	}
	return e, nil
}

// build compiles an extension's Go source into its entry with the Go toolchain the package manager installs: a program for this computer,
// or a module for runtime wasm, in a profile command's environment. The toolchain runs in its own process tree, which ends entirely when
// the build times out, and whenever icebath ends.
func (h *Extensions) build(ctx context.Context, cfg *config.Config, dir string, m *Manifest) error {
	ctx, cancel := context.WithTimeout(ctx, cfg.GetDuration(extensionsconfig.DownloadLimit))
	defer cancel()
	toolchain, err := h.packages.Ensure(ctx, cfg, extensionspackages.Go, packages.Ensuring{Base: h.terminal.ChildEnv(cfg, nil), Explicit: true})
	if err != nil {
		return fmt.Errorf("Couldn't get Go to build %s: %w", m.Name, err)
	}
	args := []string{"build", "-o", filepath.FromSlash(m.Entry[0])}
	if m.Runtime == Wasm {
		args = append(args, "-buildmode=c-shared")
		toolchain.Env["GOOS"], toolchain.Env["GOARCH"] = "wasip1", "wasm"
	}
	cmd := toolchain.Command(ctx, "go", append(args, ".")...)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	terminal.NewSession(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("Couldn't build %s from its source: %w", m.Name, err)
	}
	tree := terminal.Watch(cmd)
	if h.terminal.Supervisor != nil {
		tree.Own(h.terminal.Supervisor)
	}
	stop := context.AfterFunc(ctx, tree.KillTree)
	code, _ := tree.Wait(0)
	stop()
	tree.Release()
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return fmt.Errorf("Building %s took longer than %s.", m.Name, limitText(cfg, extensionsconfig.DownloadLimit))
	case ctx.Err() != nil:
		return ctx.Err()
	case code != 0:
		return fmt.Errorf("Couldn't build %s from its source: %s", m.Name, strings.TrimSpace(cmp.Or(out.String(), fmt.Sprintf("Go exited with code %d.", code))))
	}
	return nil
}

// take removes the review with the token from the waiting reviews and returns it. Nil when no review with that token waits for the
// profile
func (h *Extensions) take(cfg *config.Config, token string) *review {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.reviews[token]
	if r == nil || r.profile != cfg.Profile() {
		return nil
	}
	delete(h.reviews, token)
	return r
}

// Cancel drops a review the user turned down and deletes the files it staged
func (h *Extensions) Cancel(cfg *config.Config, token string) {
	if r := h.take(cfg, token); r != nil {
		os.RemoveAll(r.staged)
	}
}

// expire drops the reviews that ran out, and deletes staged reviews and replaced extensions that stayed in the profile's cache long past
// any install
func (h *Extensions) expire(cfg *config.Config) {
	h.mu.Lock()
	var gone []*review
	for token, r := range h.reviews {
		if time.Now().After(r.expires) {
			gone = append(gone, r)
			delete(h.reviews, token)
		}
	}
	h.mu.Unlock()
	for _, r := range gone {
		os.RemoveAll(r.staged)
	}
	for _, part := range []string{"staging", "replaced"} {
		dir := cacheFolder(cfg, part)
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > leftLife {
				os.RemoveAll(filepath.Join(dir, entry.Name()))
			}
		}
	}
}

// drop forgets every review in a profile and deletes the files they staged, before the profile folder moves or once the profile is
// deleted
func (h *Extensions) drop(profile string) {
	h.mu.Lock()
	var gone []*review
	for token, r := range h.reviews {
		if r.profile == profile {
			gone = append(gone, r)
			delete(h.reviews, token)
		}
	}
	h.mu.Unlock()
	for _, r := range gone {
		os.RemoveAll(r.staged)
	}
}

// Check says whether an installed extension still has the same files as at its install, not counting a program it built from source.
// When the files differ, the text says why
func (h *Extensions) Check(cfg *config.Config, name string) (bool, string, error) {
	e, ok := h.Extension(cfg, name)
	if !ok {
		return false, "", fmt.Errorf("No extension is called %s.", name)
	}
	if e.Record.Digest == "" {
		return false, "It has no install record, so it can't be verified.", nil
	}
	now, err := digest(e.Dir)
	if err != nil {
		return false, "", err
	}
	if now != e.Record.Digest && !builtHere(e) {
		return false, "Its files changed since it was installed.", nil
	}
	return true, "", nil
}

// builtHere says whether the install built the program entry from Go source. The digest in the record then matches the folder with the
// entry left out
func builtHere(e *Extension) bool {
	if e.Manifest == nil || !e.Manifest.Code() || !fsx.IsFile(filepath.Join(e.Dir, "go.mod")) {
		return false
	}
	without, err := digest(e.Dir, path.Clean(filepath.ToSlash(e.Manifest.Entry[0])))
	return err == nil && without == e.Record.Digest
}

// Remove takes an extension out of the profile: it stops the code, forgets whether the extension loads and deletes the folder. With purge
// set, it deletes the data folder and the settings too
func (h *Extensions) Remove(cfg *config.Config, name string, purge bool) error {
	defer h.rouse()
	if _, ok := h.Extension(cfg, name); !ok {
		return fmt.Errorf("No extension is called %s.", name)
	}
	h.stopOne(cfg.Profile(), name)
	key := extensionsconfig.Of(name, extensionsconfig.Enabled)
	if purge {
		key = extensionsconfig.Section(name)
	}
	if err := cfg.Set(key, nil); err != nil {
		return err
	}
	h.withdraw(cfg.Profile(), name)
	err := removeFolder(cfg, name)
	h.folders.forget(filepath.Join(Folder(cfg), name))
	if err != nil {
		return err
	}
	if purge {
		if err := os.RemoveAll(DataFolder(cfg, name)); err != nil {
			return err
		}
	}
	h.mu.Lock()
	delete(h.updates, guestKey{cfg.Profile(), name})
	h.mu.Unlock()
	h.changed(cfg.Profile())
	return nil
}
