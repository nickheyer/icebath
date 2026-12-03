package extensions

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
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
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// How long an inspected source waits for the person's answer before it is let go, and how long what a review staged or an install moved
// aside may stay in the profile's cache before it is let go of whatever left it there, such as an icebath that ended as it installed
const (
	reviewLife = 30 * time.Minute
	leftLife   = 24 * time.Hour
)

// Owner and repository of a GitHub shorthand, such as nickheyer/clock-widget
var shorthand = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// What an inspected source holds, shown before it is installed
type Review struct {
	Token    string
	Manifest *Manifest
	Record   Record
	// Entry of the catalog it is, nil for an address
	Entry *Entry
	// Extension of the profile it replaces, nil for a new one
	Replaces *Extension
	// What the scan found, empty when the scan was off or found nothing; whether it found something dangerous, and something to look at
	Report    string
	Dangerous bool
	Caution   bool
	// What it may do, and whether it reaches past what the person agreed to for the extension it replaces
	Grants  []string
	Widened bool
	// Variables it needs that the profile has not set
	Missing []EnvSpec
	// What the person is told, such as the known issues of a catalog entry
	Notes []string
	// Built from its Go source as it installs, its entry missing from the source
	Builds bool
}

// A source inspected and waiting for the person's answer
type review struct {
	Review
	profile string
	staged  string
	expires time.Time
}

// Inspects a source without installing it: a catalog entry by name, a GitHub owner/repo, a git address, or a folder of this computer, a
// repository's folder after # and a ref after @. What it holds stays staged in the profile's cache until it is installed or the review
// runs out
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

// Puts the files of the source in the staging folder and says where they came from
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
		return errors.New("Give the whole path of the folder, such as ~/code/my-extension.")
	}
	if folder, ok := localFolder(source); ok {
		if !fsx.IsDir(folder) {
			return fmt.Errorf("There is no folder at %s.", folder)
		}
		r.Record = Record{Source: FromFolder, URL: folder}
		return copyFolder(folder, r.staged)
	}
	address, subdir, _ := strings.Cut(source, "#")
	// A ref after the last @, that of an ssh user such as git@ left alone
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
		return fmt.Errorf("%s is no name of the catalog, owner/repo, git address or folder.", source)
	}
	subdir = strings.Trim(subdir, "/")
	if subdir != "" && !filepath.IsLocal(filepath.FromSlash(subdir)) {
		return errors.New("The folder after # must be inside the repository.")
	}
	r.Record = Record{Source: FromGit, URL: address, Ref: ref, Subdir: subdir}
	return h.clone(ctx, cfg, r, address, ref, "", subdir)
}

// Folder of this computer a source names whole, absolute or under ~, false for one that names none
func localFolder(source string) (string, bool) {
	expanded := fsx.ExpandHome(source)
	if expanded == source && !filepath.IsAbs(source) {
		return "", false
	}
	return filepath.Clean(expanded), filepath.IsAbs(expanded)
}

// Clones a repository into a folder beside the staging one, then copies its folder of the extension into the staging folder, the commit it
// is at kept; a commit asked for is checked out and must be the one the clone ends at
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
		return fmt.Errorf("Couldn't download %s: %s", address, firstLine(cmp.Or(result.Stderr, result.Stdout)))
	}
	env := git.Env(ctx, base)
	if commit != "" {
		if result, err := git.Run(ctx, work, env, limit, nil, "checkout", "--quiet", "--detach", commit); err != nil || result.Code != 0 {
			return fmt.Errorf("%s has no commit %s, which the catalog pins it to.", address, commit)
		}
	}
	head, ok := git.Output(ctx, work, env, time.Minute, "rev-parse", "HEAD")
	if !ok {
		return fmt.Errorf("Couldn't read the commit %s was downloaded at.", address)
	}
	if commit != "" && head != commit {
		return fmt.Errorf("%s is at %s, not at %s that the catalog pins it to.", address, head, commit)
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

func firstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return strings.TrimSpace(line)
}

// Registrant that reads what the folder of an extension brings for it as the extension is inspected to be installed or updated, such as
// its language packs: a folder whose part for it can't be used is refused with the error, in words a person reads; the lines it answers say
// what the extension brings for it, shown before it is installed
type Examiner interface {
	Examine(cfg *config.Config, manifest *Manifest, dir string) ([]string, error)
}

// What every registrant that examines extensions says of the folder, in the order they were registered; the first error refuses it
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

// Reads what was staged: its manifest, the extension it replaces, its styles, what the registrants that examine extensions say of it, its
// scan, what it may do and the variables it lacks
func (h *Extensions) examine(ctx context.Context, cfg *config.Config, r *review, removed []Removed) error {
	manifest, err := ReadManifest(r.staged)
	if err != nil {
		return err
	}
	r.Manifest = manifest
	if r.Entry != nil && manifest.Name != r.Entry.Name {
		// Else an entry of the catalog could install in place of another extension of the profile, a default one without asking
		return fmt.Errorf("The catalog lists %s, but its manifest names it %s, so it was not installed.", r.Entry.Name, manifest.Name)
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
		data, err := os.ReadFile(filepath.Join(r.staged, filepath.FromSlash(file)))
		if err == nil {
			_, err = theme.Parse(styleName(file), data)
		}
		if err != nil {
			return fmt.Errorf("The style %s of %s can't be used: %w", file, manifest.Name, err)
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

// Installs what a review staged: built when it is Go source, moved into the extensions folder over the extension it replaces, its record
// written, the variables given kept in the profile's keys file and the extension turned on. Something dangerous the scan found stops it
// unless the person installs it anyway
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
	if err := h.Turn(cfg, name, on); err != nil {
		return nil, err
	}
	h.mu.Lock()
	delete(h.updates, guestKey{cfg.Profile(), name})
	h.mu.Unlock()
	e, ok := h.Extension(cfg, name)
	if !ok {
		return nil, fmt.Errorf("%s was installed, but its folder went from the extensions folder as it was.", name)
	}
	return e, nil
}

// Builds an extension of Go source into its entry with the Go toolchain the package manager installs: a program for this computer, or a
// module for runtime wasm, in the environment of a command of the profile. The toolchain runs in a process tree of its own, which ends
// whole when the build runs out of time and with icebath however icebath ends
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
		return fmt.Errorf("Couldn't build %s from its source: %s", m.Name, firstLine(cmp.Or(out.String(), fmt.Sprintf("Go exited with code %d.", code))))
	}
	return nil
}

// Takes the review of the token out of those waiting, nil when it is not there for the profile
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

// Lets go of a review of the profile the person turned down
func (h *Extensions) Cancel(cfg *config.Config, token string) {
	if r := h.take(cfg, token); r != nil {
		os.RemoveAll(r.staged)
	}
}

// Lets go of the reviews that ran out, and of what the profile's cache kept of reviews and replaced extensions long past any install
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

// Lets go of the reviews of a profile, before its folder moves or once it is deleted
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

// Whether the files of an installed extension are those it was installed with, a program it built from source aside; why not when they are
// not
func (h *Extensions) Check(cfg *config.Config, name string) (bool, string, error) {
	e, ok := h.Extension(cfg, name)
	if !ok {
		return false, "", fmt.Errorf("No extension is called %s.", name)
	}
	if e.Record.Digest == "" {
		return false, "It has no record of the files it was installed with, so it can't be checked.", nil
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

// Whether the entry of an extension's program was built as it installed, so the digest taken of its source no longer holds
func builtHere(e *Extension) bool {
	if e.Manifest == nil || !e.Manifest.Code() || !fsx.IsFile(filepath.Join(e.Dir, "go.mod")) {
		return false
	}
	without, err := digest(e.Dir, path.Clean(filepath.ToSlash(e.Manifest.Entry[0])))
	return err == nil && without == e.Record.Digest
}

// Removes an extension of the profile: its code stopped, whether it loads forgotten and its folder deleted; its data folder and settings
// too when purge is set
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
