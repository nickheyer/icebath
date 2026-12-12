package extensions

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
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
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/stylefile"
)

// Expiration lifetimes for pending install reviews and orphaned cache staging/replaced folders.
const (
	reviewLife = 30 * time.Minute
	leftLife   = 24 * time.Hour
)

// GitHub owner/repository shorthand, such as nickheyer/clock-widget.
var shorthand = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// Review summarizes a staged extension source before installation.
type Review struct {
	Token    string
	Manifest *Manifest
	Record   Record
	// Matching catalog entry, or nil for direct repository/folder sources.
	Entry *Entry
	// Currently installed extension being replaced, or nil on a fresh install.
	Replaces *Extension
	// Security scan output and severity flags.
	Report    string
	Dangerous bool
	Caution   bool
	// Human-readable permission summaries and whether scope expanded relative to Replaces.
	Grants  []string
	Widened bool
	// Required environment variables not currently set in the profile.
	Missing []EnvSpec
	// Pre-install notices, such as known catalog issues or examiner notes.
	Notes []string
	// True if entry binary is absent and must be built from Go source on install.
	Builds bool
}

// review holds an inspected source staged for user confirmation.
type review struct {
	Review
	profile string
	staged  string
	expires time.Time
}

// Inspect downloads or copies source into staging without installing it and returns a Review for user confirmation.
// Source may be a catalog name, owner/repo, git URL, or absolute folder path, with optional #subdir and @ref suffixes.
func (h *Extensions) Inspect(ctx context.Context, cfg *config.Config, source, ref string) (*Review, error) {
	defer h.working(cfg.Profile())()
	h.expire(cfg)
	source = strings.TrimSpace(source)
	if source == "" {
		return nil, errors.New("Specify a source to install: catalog name, owner/repo, git URL, or folder path.")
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

// stage copies the source files into staging and populates the install record metadata.
func (h *Extensions) stage(ctx context.Context, cfg *config.Config, r *review, source, ref string, entries []Entry) error {
	if at := slices.IndexFunc(entries, func(e Entry) bool { return e.Name == source }); at >= 0 {
		entry := entries[at]
		r.Entry = &entry
		if problem := entry.Problem(); problem != "" {
			return fmt.Errorf("%s cannot be installed here: %s", entry.Name, problem)
		}
		r.Notes = append(r.Notes, entry.Issues...)
		r.Record = Record{Source: FromCatalog, Entry: entry.Name, Tier: entry.Tier, URL: entry.Repo, Commit: entry.Commit,
			Subdir: entry.Subdir}
		return h.clone(ctx, cfg, r, entry.Repo, "", entry.Commit, entry.Subdir)
	}
	if source == "." || source == ".." || strings.HasPrefix(source, "./") || strings.HasPrefix(source, "../") {
		// The server process may have a different working directory than the client, so require an absolute path.
		return errors.New("Specify an absolute folder path, such as ~/code/my-extension.")
	}
	if folder, ok := localFolder(source); ok {
		if !fsx.IsDir(folder) {
			return fmt.Errorf("Folder not found: %s.", folder)
		}
		r.Record = Record{Source: FromFolder, URL: folder}
		return copyFolder(folder, r.staged)
	}
	address, subdir, _ := strings.Cut(source, "#")
	// Extract trailing @ref while ignoring the @ in ssh user@host prefixes.
	if at := strings.LastIndex(address, "@"); at > 0 && !strings.Contains(address[at:], "/") &&
		(at != strings.Index(address, "@") || !strings.HasPrefix(address, "git@") && !strings.HasPrefix(address, "ssh://")) {
		address, ref = address[:at], cmp.Or(ref, address[at+1:])
	}
	switch {
	case shorthand.MatchString(address):
		address = "https://github.com/" + address
	case strings.HasPrefix(address, "https://"), strings.HasPrefix(address, "ssh://"), strings.HasPrefix(address, "git@"):
	case strings.HasPrefix(address, "http://"):
		return errors.New("Extensions must be fetched over https or ssh, not http.")
	default:
		return fmt.Errorf("%s is not a valid catalog name, owner/repo, git URL, or folder path.", source)
	}
	subdir = strings.Trim(subdir, "/")
	if subdir != "" && !filepath.IsLocal(filepath.FromSlash(subdir)) {
		return errors.New("Subdirectory after # must stay inside the repository.")
	}
	r.Record = Record{Source: FromGit, URL: address, Ref: ref, Subdir: subdir}
	return h.clone(ctx, cfg, r, address, ref, "", subdir)
}

// localFolder resolves an absolute or ~-prefixed path on this machine, returning false for remote or relative sources.
func localFolder(source string) (string, bool) {
	expanded := fsx.ExpandHome(source)
	if expanded == source && !filepath.IsAbs(source) {
		return "", false
	}
	return filepath.Clean(expanded), filepath.IsAbs(expanded)
}

// clone fetches a git repository into a temporary clone folder, verifies commit if pinned, and copies the target folder into staging.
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
		return fmt.Errorf("failed to download %s: %w", address, err)
	}
	if result.Code != 0 {
		return fmt.Errorf("failed to download %s: %s", address, strings.TrimSpace(cmp.Or(result.Stderr, result.Stdout)))
	}
	env := git.Env(ctx, base)
	if commit != "" {
		if result, err := git.Run(ctx, work, env, limit, nil, "checkout", "--quiet", "--detach", commit); err != nil || result.Code != 0 {
			return fmt.Errorf("%s does not contain pinned catalog commit %s", address, commit)
		}
	}
	head, ok := git.Output(ctx, work, env, time.Minute, "rev-parse", "HEAD")
	if !ok {
		return fmt.Errorf("failed to read downloaded commit for %s", address)
	}
	if commit != "" && head != commit {
		return fmt.Errorf("%s checked out %s instead of pinned catalog commit %s", address, head, commit)
	}
	r.Record.Commit = head
	root := work
	if subdir != "" {
		root = filepath.Join(work, filepath.FromSlash(subdir))
		if !fsx.IsDir(root) {
			return fmt.Errorf("%s does not contain folder %s", address, subdir)
		}
	}
	return copyFolder(root, r.staged)
}

// Examiner inspects extension contents (such as language packs) before installation or update, returning review notes or a user-facing error.
type Examiner interface {
	Examine(cfg *config.Config, manifest *Manifest, dir string) ([]string, error)
}

// Examine collects review notes from all registered Examiners, stopping on the first error.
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

// examine validates staged files, parses the manifest, checks compatibility, computes grants, and runs the security scan.
func (h *Extensions) examine(ctx context.Context, cfg *config.Config, r *review, removed []Removed) error {
	manifest, err := ReadManifest(r.staged)
	if err != nil {
		return err
	}
	r.Manifest = manifest
	if r.Entry != nil && manifest.Name != r.Entry.Name {
		// Prevent a catalog entry from silently overwriting a different installed extension.
		return fmt.Errorf("catalog entry %s has manifest name %s; refusing to install", r.Entry.Name, manifest.Name)
	}
	if gone, ok := pulled(removed, manifest.Name, r.Record.URL); ok {
		return errors.New(gone.told(manifest.Name))
	}
	if manifest.Code() && !slices.Contains(h.Forms(), manifest.Runtime) {
		return fmt.Errorf("%s uses runtime %s, which this icebath build does not support", manifest.Name, manifest.Runtime)
	}
	if Older(manifest.Icebath) {
		return fmt.Errorf("%s requires icebath %s or newer", manifest.Name, manifest.Icebath)
	}
	// A portable package is its MCP servers and skills, so one whose declared desktop application cannot run here is refused, in the
	// same sentence a server of it would fail with.
	if why := manifest.unavailable(); why != "" {
		return fmt.Errorf("%s cannot be installed on this computer: %s", manifest.Name, why)
	}
	if manifest.Runtime == "" && len(manifest.Adds.Tools)+len(manifest.Adds.Hooks) > 0 {
		return fmt.Errorf("%s declares tools or hooks without an executable runtime", manifest.Name)
	}
	for _, file := range manifest.Styles {
		if _, err := readStyle(r.staged, file); err != nil {
			return fmt.Errorf("invalid style %s in %s: %w", file, manifest.Name, err)
		}
	}
	notes, err := h.Examine(cfg, manifest, r.staged)
	if err != nil {
		return err
	}
	r.Notes = append(r.Notes, notes...)
	if manifest.Code() && !fsx.Exists(filepath.Join(r.staged, filepath.FromSlash(manifest.Entry[0]))) {
		if !fsx.IsFile(filepath.Join(r.staged, "go.mod")) {
			return fmt.Errorf("%s is missing declared entry file %s", manifest.Name, manifest.Entry[0])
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
		r.Grants = append([]string{"Runs as a native program on this computer with your permissions."}, r.Grants...)
	case Wasm:
		r.Grants = append([]string{"Runs sandboxed inside icebath, restricted to the permissions listed here."}, r.Grants...)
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
		// Every extension is scanned as community code, whatever its catalog tier: the one way past a finding is a maintainer's review of it
		// at the pinned commit, below.
		verdict, scanned, err := h.skills.Scan(ctx, cfg, r.staged, "community")
		if err != nil {
			return fmt.Errorf("failed to scan %s: %w", manifest.Name, err)
		}
		// Findings catalog maintainers read at this exact commit leave the verdict for a catalog install of that commit: the scan runs again
		// with them as its baseline, so the verdict is the one the remaining findings earn.
		if scanned && verdict.Level != "safe" && r.Entry != nil && r.Record.Commit == r.Entry.Commit && len(r.Entry.Reviewed) > 0 {
			if reviewed, notes := reviewedIn(verdict.Findings, r.Entry.Reviewed); len(reviewed) > 0 {
				r.Notes = append(r.Notes, notes...)
				baseline := map[skills.FindingKey]int{}
				for _, key := range skills.Keys(r.staged, reviewed) {
					baseline[key]++
				}
				if verdict, scanned, err = h.skills.ScanExcept(ctx, cfg, r.staged, "community", baseline); err != nil {
					return fmt.Errorf("failed to scan %s: %w", manifest.Name, err)
				}
			}
		}
		if scanned && verdict.Level != "safe" {
			r.Report = strings.TrimSpace(verdict.Report)
			r.Dangerous, r.Caution = !verdict.Allowed, verdict.Allowed
		}
	}
	return nil
}

// readStyle reads and validates a bundled style file relative to dir, returning *stylefile.Error on parse errors.
func readStyle(dir, file string) (stylefile.File, error) {
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(file)))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return stylefile.File{}, errors.New("file not found in extension folder")
	case err != nil:
		return stylefile.File{}, fmt.Errorf("failed to read file: %w", err)
	}
	return stylefile.Parse(styleName(file), data)
}

// Install commits a staged review into the profile's extensions folder, building Go source if needed, writing the install record,
// saving provided env vars, and enabling the extension. Dangerous scan verdicts require anyway=true.
func (h *Extensions) Install(ctx context.Context, cfg *config.Config, token string, values map[string]string, anyway bool) (*Extension, error) {
	defer h.working(cfg.Profile())()
	// Trigger an update-loop refresh because installed extensions changed.
	defer h.rouse()
	r := h.take(cfg, token)
	if r == nil {
		return nil, errors.New("Pending review expired or not found. Inspect the extension again.")
	}
	defer os.RemoveAll(r.staged)
	name := r.Manifest.Name
	if r.Dangerous && !anyway {
		return nil, fmt.Errorf("Security scan flagged dangerous content in %s; installation aborted.", name)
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
		return nil, fmt.Errorf("%s was installed, but its folder disappeared from the extensions directory", name)
	case on:
		h.announce(cfg, e)
	default:
		h.withdraw(cfg.Profile(), name)
	}
	return e, nil
}

// build compiles an extension's Go source into its entry binary or wasip1/wasm module using the managed Go toolchain.
func (h *Extensions) build(ctx context.Context, cfg *config.Config, dir string, m *Manifest) error {
	ctx, cancel := context.WithTimeout(ctx, cfg.GetDuration(extensionsconfig.DownloadLimit))
	defer cancel()
	toolchain, err := h.packages.Ensure(ctx, cfg, extensionspackages.Go, packages.Ensuring{Base: h.terminal.ChildEnv(cfg, nil), Explicit: true})
	if err != nil {
		return fmt.Errorf("failed to acquire Go toolchain to build %s: %w", m.Name, err)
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
		return fmt.Errorf("failed to build %s from source: %w", m.Name, err)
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
		return fmt.Errorf("building %s exceeded the %s timeout", m.Name, limitText(cfg, extensionsconfig.DownloadLimit))
	case ctx.Err() != nil:
		return ctx.Err()
	case code != 0:
		return fmt.Errorf("failed to build %s from source: %s", m.Name, strings.TrimSpace(cmp.Or(out.String(), fmt.Sprintf("go exited with code %d", code))))
	}
	return nil
}

// take pops a pending review matching token and cfg's profile, returning nil if not found.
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

// Cancel discards a pending review and deletes its staged files.
func (h *Extensions) Cancel(cfg *config.Config, token string) {
	if r := h.take(cfg, token); r != nil {
		os.RemoveAll(r.staged)
	}
}

// expire removes expired pending reviews and stale staging/replaced cache folders.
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

// drop discards all pending reviews for profile and deletes their staged files.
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

// Check verifies an installed extension's files against its recorded install digest, excluding source-built entry binaries.
func (h *Extensions) Check(cfg *config.Config, name string) (bool, string, error) {
	e, ok := h.Extension(cfg, name)
	if !ok {
		return false, "", fmt.Errorf("Extension %s is not installed.", name)
	}
	if e.Record.Digest == "" {
		return false, "Missing install record; cannot verify files.", nil
	}
	now, err := digest(e.Dir)
	if err != nil {
		return false, "", err
	}
	if now != e.Record.Digest && !builtHere(e) {
		return false, "Files have been modified since installation.", nil
	}
	return true, "", nil
}

// builtHere reports whether the extension was compiled from Go source during install (ignoring the entry binary in the digest).
func builtHere(e *Extension) bool {
	if e.Manifest == nil || !e.Manifest.Code() || !fsx.IsFile(filepath.Join(e.Dir, "go.mod")) {
		return false
	}
	without, err := digest(e.Dir, path.Clean(filepath.ToSlash(e.Manifest.Entry[0])))
	return err == nil && without == e.Record.Digest
}

// Remove stops and deletes an extension from the profile, optionally purging its data directory and settings.
func (h *Extensions) Remove(cfg *config.Config, name string, purge bool) error {
	defer h.rouse()
	e, ok := h.Extension(cfg, name)
	if !ok {
		return fmt.Errorf("Extension %s is not installed.", name)
	}
	var servers []string
	if e.Manifest != nil {
		servers = slices.Sorted(maps.Keys(e.Manifest.Servers))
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
	// The extension's OAuth grants and card records go with it, so a later install signs in again.
	if err := os.RemoveAll(stateFolder(cfg, name)); err != nil {
		return err
	}
	// So do the sign-ins and settings other parts of icebath keep for it, such as those of the MCP servers it bundled.
	var errs []error
	for _, forgetter := range capabilities[Forgetter](&h.Registry) {
		errs = append(errs, forgetter.ForgetExtension(cfg, name, servers))
	}
	h.mu.Lock()
	delete(h.updates, guestKey{cfg.Profile(), name})
	h.mu.Unlock()
	h.changed(cfg.Profile())
	return errors.Join(errs...)
}

// reviewedIn returns the findings catalog maintainers reviewed, with a note for each: a finding is reviewed only when its pattern, file,
// and line match one entry, so the same pattern anywhere else keeps its severity.
func reviewedIn(findings []skills.Finding, reviewed []ReviewedFinding) ([]skills.Finding, []string) {
	var matched []skills.Finding
	var notes []string
	for _, finding := range findings {
		i := slices.IndexFunc(reviewed, func(r ReviewedFinding) bool {
			return r.Pattern == finding.PatternID && r.File == finding.File && slices.Contains(r.Lines, finding.Line)
		})
		if i < 0 {
			continue
		}
		matched = append(matched, finding)
		notes = append(notes, fmt.Sprintf("Scan finding %s in %s line %d was reviewed by catalog maintainers: %s", finding.PatternID,
			finding.File, finding.Line, strings.TrimSuffix(strings.TrimSpace(reviewed[i].Reason), ".")+"."))
	}
	return matched, notes
}
