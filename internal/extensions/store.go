package extensions

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	launchconfig "github.com/lotekrelay/icebath/v2/internal/launch/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	extensionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// recordFile stores installation provenance and approved permissions inside an extension directory.
const recordFile = ".icebath-install.json"

// Extension install source types.
const (
	FromCatalog = "catalog"
	FromGit     = "git"
	FromFolder  = "folder"
)

// Record tracks an extension's install source, pinned version or digest, and approved permissions.
type Record struct {
	Source string `json:"source"`
	// Catalog entry name and trust tier when installed from the catalog.
	Entry string `json:"entry,omitempty"`
	Tier  string `json:"tier,omitempty"`
	// Git URL or local source path, requested ref, resolved commit SHA, and repository subdirectory.
	URL    string `json:"url,omitempty"`
	Ref    string `json:"ref,omitempty"`
	Commit string `json:"commit,omitempty"`
	Subdir string `json:"subdir,omitempty"`
	// SHA-256 tree digest captured at install time for integrity verification.
	Digest    string    `json:"digest,omitempty"`
	Installed time.Time `json:"installed"`
	Updated   time.Time `json:"updated,omitzero"`
	// Permissions approved by the user at install time.
	Reach Reach `json:"reach"`
}

// Extension represents an installed or project-local extension directory.
type Extension struct {
	Name     string
	Dir      string
	Manifest *Manifest
	Record   Record
	// Enabled in profile settings (or approved and enabled for project extensions).
	On bool
	// Load error preventing the extension from activating, or empty if valid.
	Problem string
	// Project root path for project-local extensions, or empty for profile extensions.
	Place string
	// Custom data directory and log file paths for project extensions and validation trials.
	data, log string
	// Active validation trial state, or nil outside validation runs.
	trial *trial
}

// Standing is how the installed extension e stands, by the first that applies: broken, off, safe mode (safe), failed, needs values,
// outdated, running, on.
func Standing(e *extensionsv1.Extension, safe bool) extensionsv1.Standing {
	switch {
	case e.GetProblem() != "":
		return extensionsv1.Standing_STANDING_BROKEN
	case !e.GetOn():
		return extensionsv1.Standing_STANDING_OFF
	case safe:
		return extensionsv1.Standing_STANDING_SAFE_MODE
	case e.GetFailed() != "":
		return extensionsv1.Standing_STANDING_FAILED
	case len(e.GetMissing()) > 0:
		return extensionsv1.Standing_STANDING_NEEDS_VALUES
	case e.GetUpdate() != nil:
		return extensionsv1.Standing_STANDING_OUTDATED
	case e.GetRunning():
		return extensionsv1.Standing_STANDING_RUNNING
	}
	return extensionsv1.Standing_STANDING_ON
}

// Label is the words for standing, such as "Needs values".
func Label(standing extensionsv1.Standing) string {
	switch standing {
	case extensionsv1.Standing_STANDING_BROKEN:
		return "Broken"
	case extensionsv1.Standing_STANDING_OFF:
		return "Off"
	case extensionsv1.Standing_STANDING_SAFE_MODE:
		return "Safe mode"
	case extensionsv1.Standing_STANDING_FAILED:
		return "Failed"
	case extensionsv1.Standing_STANDING_NEEDS_VALUES:
		return "Needs values"
	case extensionsv1.Standing_STANDING_OUTDATED:
		return "Outdated"
	case extensionsv1.Standing_STANDING_RUNNING:
		return "Running"
	}
	return "On"
}

// SeverityOf is how serious standing is: on and running are fine, off and safe mode idle, needs values and outdated want attention,
// and failed and broken are broken.
func SeverityOf(standing extensionsv1.Standing) extensionsv1.Severity {
	switch standing {
	case extensionsv1.Standing_STANDING_BROKEN, extensionsv1.Standing_STANDING_FAILED:
		return extensionsv1.Severity_SEVERITY_BROKEN
	case extensionsv1.Standing_STANDING_OFF, extensionsv1.Standing_STANDING_SAFE_MODE:
		return extensionsv1.Severity_SEVERITY_IDLE
	case extensionsv1.Standing_STANDING_NEEDS_VALUES, extensionsv1.Standing_STANDING_OUTDATED:
		return extensionsv1.Severity_SEVERITY_HEED
	}
	return extensionsv1.Severity_SEVERITY_FINE
}

// Title returns the extension's display title, falling back to its name.
func (e *Extension) Title() string {
	if e.Manifest != nil {
		return cmp.Or(e.Manifest.Title, e.Manifest.Name, e.Name)
	}
	return e.Name
}

// Folder returns the extensions directory path for cfg's profile.
func Folder(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "extensions")
}

// DataFolder returns the default data directory path for extension name in cfg's profile.
func DataFolder(cfg *config.Config, name string) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "extension-data", name)
}

// cacheFolder returns a subdirectory path under the profile's extension cache directory.
func cacheFolder(cfg *config.Config, part string) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "extensions", part)
}

// Installed returns all extensions present in cfg's profile extensions folder.
func (h *Extensions) Installed(cfg *config.Config) []*Extension {
	return h.installed(cfg, true)
}

// installed reads all valid extension directories in cfg's profile folder, optionally populating On via a single config snapshot.
// Section registration passes on=false to avoid recursive section construction.
func (h *Extensions) installed(cfg *config.Config, on bool) []*Extension {
	folder := Folder(cfg)
	entries, err := os.ReadDir(folder)
	if err != nil {
		h.folders.keep(folder, nil)
		return nil
	}
	var out []*Extension
	var reading *config.Config
	names := map[string]bool{}
	for _, entry := range entries {
		// Symlinked extension directories are supported via fsx.IsDir.
		if !ValidName(entry.Name()) || !fsx.IsDir(filepath.Join(folder, entry.Name())) {
			continue
		}
		e := h.read(cfg, entry.Name())
		if on {
			if reading == nil {
				reading = cfg.Reading()
			}
			e.On = On(reading, entry.Name())
		}
		out = append(out, e)
		names[entry.Name()] = true
	}
	h.folders.keep(folder, names)
	return out
}

// Extension returns the named extension from cfg's profile folder, or false if absent.
func (h *Extensions) Extension(cfg *config.Config, name string) (*Extension, bool) {
	if !h.Has(cfg, name) {
		return nil, false
	}
	e := h.read(cfg, name)
	e.On = On(cfg, name)
	return e, true
}

// Has reports whether an extension directory named name exists in cfg's profile folder without parsing its manifest.
func (h *Extensions) Has(cfg *config.Config, name string) bool {
	return ValidName(name) && fsx.IsDir(filepath.Join(Folder(cfg), name))
}

// read loads an extension's record and manifest from disk without reading its enabled setting.
func (h *Extensions) read(cfg *config.Config, name string) *Extension {
	dir := filepath.Join(Folder(cfg), name)
	e := &Extension{Name: name, Dir: dir}
	got := h.folders.get(dir)
	e.Record = got.record
	if got.err != nil {
		e.Problem = got.err.Error()
		return e
	}
	manifest := got.manifest
	e.Manifest = manifest
	switch {
	case manifest.Name != name:
		e.Problem = fmt.Sprintf("Folder name is %s, but manifest declares %s.", name, manifest.Name)
	case manifest.Code() && !slices.Contains(h.Forms(), manifest.Runtime):
		e.Problem = fmt.Sprintf("Uses runtime %s, which this icebath build does not support.", manifest.Runtime)
	case Older(manifest.Icebath):
		e.Problem = fmt.Sprintf("Requires icebath %s or newer.", manifest.Icebath)
	}
	return e
}

// Safe reports whether safe mode is active for cfg, disabling all extensions.
func Safe(cfg *config.Config) bool {
	// Read Plain() to avoid invoking extension secret stores during safe-mode check.
	return cfg == nil || cfg.Plain().GetBool(launchconfig.SafeMode)
}

// Unset returns the first required environment variable name missing from cfg, or empty if all are set.
func Unset(cfg *config.Config, names []string) string {
	for _, name := range names {
		if cfg == nil || cfg.Getenv(name) == "" {
			return name
		}
	}
	return ""
}

// Active returns all enabled, loadable extensions for cfg, or nil in safe mode.
func (h *Extensions) Active(cfg *config.Config) []*Extension {
	if Safe(cfg) {
		return nil
	}
	return slices.DeleteFunc(h.Installed(cfg), func(e *Extension) bool { return !e.On || e.Problem != "" })
}

// On reports whether extension name is enabled in cfg.
func On(cfg *config.Config, name string) bool {
	return cfg.GetBool(extensionsconfig.Of(name, extensionsconfig.Enabled))
}

// Turn enables or disables extension name in cfg and notifies active sessions. Enabling an extension the catalog recalled is refused, so
// code the catalog pulled is not activated again.
func (h *Extensions) Turn(cfg *config.Config, name string, on bool) error {
	if e, ok := h.Extension(cfg, name); ok && on {
		_, removed, _ := h.Offered(h.ctx, cfg, false)
		if gone, recalled := pulled(removed, cmp.Or(e.Record.Entry, e.Name), e.Record.URL); recalled {
			return errors.New(gone.told(e.Title()) + " Remove it with /extensions remove " + e.Name + ", or reinstall it from a source you trust.")
		}
	}
	h.toggling.Lock()
	defer h.toggling.Unlock()
	if err := cfg.Set(extensionsconfig.Of(name, extensionsconfig.Enabled), on); err != nil {
		return err
	}
	err := h.turned(cfg, name, on)
	h.told(cfg, name, on)
	return err
}

// told announces the capabilities of extension name when it was turned on, or withdraws its pending notes when it was turned off.
func (h *Extensions) told(cfg *config.Config, name string, on bool) {
	if e, ok := h.Extension(cfg, name); ok && on {
		h.announce(cfg, e)
	} else {
		h.withdraw(cfg.Profile(), name)
	}
}

// reconcile acts on each installed extension of cfg's profile that an edit of the settings file turned on or off since Turn, Install,
// Remove or the last reconcile saw it: it stops, announces or withdraws it as Turn does, and watchers hear of it. The first reconcile of
// a profile takes the enabled state it finds as the starting point.
func (h *Extensions) reconcile(cfg *config.Config) {
	h.toggling.Lock()
	defer h.toggling.Unlock()
	profile := cfg.Profile()
	installed := h.Installed(cfg)
	now := make(map[string]bool, len(installed))
	for _, e := range installed {
		now[e.Name] = e.On
	}
	h.mu.Lock()
	known, seen := h.enabled[profile]
	h.enabled[profile] = now
	h.mu.Unlock()
	if !seen {
		return
	}
	moved := false
	for _, e := range installed {
		if was, ok := known[e.Name]; ok && was != e.On {
			moved = true
			if err := h.turned(cfg, e.Name, e.On); err != nil {
				log.Warn().Err(err).Str("extension", e.Name).Str("profile", profile).
					Msg("Failed to stop an extension turned off in the settings file")
			}
			h.told(cfg, e.Name, e.On)
		}
	}
	// An extension folder that appeared or went without Install or Remove changes the list too.
	if !moved && !maps.EqualFunc(known, now, func(bool, bool) bool { return true }) {
		h.changed(profile)
	}
}

// turned invalidates the folder cache, records the enabled state, stops the guest if disabled, and notifies listeners.
func (h *Extensions) turned(cfg *config.Config, name string, on bool) error {
	h.folders.forget(filepath.Join(Folder(cfg), name))
	h.mu.Lock()
	if known := h.enabled[cfg.Profile()]; known != nil {
		known[name] = on
	}
	h.mu.Unlock()
	var err error
	if !on {
		err = h.stopOne(cfg.Profile(), name)
	}
	h.changed(cfg.Profile())
	return err
}

// writeRecord writes record as JSON to .icebath-install.json in dir.
func writeRecord(dir string, record Record) error {
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(filepath.Join(dir, recordFile), append(data, '\n'), 0o644)
}

// copyFolder copies a directory tree to a new destination, skipping .git and rejecting symlinks.
func copyFolder(from, to string) error {
	return fsx.CopyTree(os.DirFS(from), to, func(name string) bool { return name == ".git" })
}

// digest computes a deterministic tree digest for dir, excluding install metadata, .git, and any files in leave.
func digest(dir string, leave ...string) (string, error) {
	return fsx.TreeDigest(os.DirFS(dir), func(name string) bool {
		return name == recordFile || name == ".git" || slices.Contains(leave, name)
	})
}

// removeFolder deletes an extension directory after validating name to prevent path traversal.
func removeFolder(cfg *config.Config, name string) error {
	if !ValidName(name) {
		return errors.New("Invalid extension name.")
	}
	return os.RemoveAll(filepath.Join(Folder(cfg), name))
}

// Older reports whether the required icebath version exceeds the current build version (always false for dev builds).
func Older(needs string) bool {
	needs = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(needs), ">="))
	version := provider.Version()
	return needs != "" && version != "dev" && strs.CompareVersions(needs, version) > 0
}

// folders caches parsed extension records and manifests keyed by directory.
type folders struct {
	mu   sync.Mutex
	held map[string]folderRead
}

// folderRead caches the result of reading one extension directory along with its file stamp.
type folderRead struct {
	stamp    string
	record   Record
	manifest *Manifest
	err      error
}

// get returns the cached or freshly parsed record and manifest for dir, skipping caching if files are unsettled or unreadable.
func (f *folders) get(dir string) folderRead {
	stamp, settled := folderStamp(dir)
	f.mu.Lock()
	kept, ok := f.held[dir]
	f.mu.Unlock()
	if ok && settled && kept.stamp == stamp {
		return kept
	}
	files := &watched{FS: os.DirFS(dir)}
	got := folderRead{stamp: stamp}
	if data, err := fs.ReadFile(files, recordFile); err == nil {
		json.Unmarshal(data, &got.record)
	}
	got.manifest, got.err = readManifest(files, dir)
	// Skip caching if any file failed to read (other than not-exist) or changed during the read.
	if after, _ := folderStamp(dir); files.failed || !settled || after != stamp {
		return got
	}
	f.mu.Lock()
	if f.held == nil {
		f.held = map[string]folderRead{}
	}
	f.held[dir] = got
	f.mu.Unlock()
	return got
}

// keep retains only cached entries under folder with base names present in names.
func (f *folders) keep(folder string, names map[string]bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for dir := range f.held {
		if filepath.Dir(dir) == folder && !names[filepath.Base(dir)] {
			delete(f.held, dir)
		}
	}
}

// forget evicts the cached entry for dir.
func (f *folders) forget(dir string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.held, dir)
}

// folderStamp computes a fingerprint of manifest, record, and discovery directory state, plus whether all files are settled.
func folderStamp(dir string) (string, bool) {
	var b strings.Builder
	all := true
	mark := func(name string) bool {
		version, settled := fsx.Settled(filepath.Join(dir, filepath.FromSlash(name)))
		all = all && settled
		b.WriteString(name + " " + cmp.Or(version, "-") + "\n")
		return version != ""
	}
	for _, name := range []string{".", recordFile, "skills"} {
		mark(name)
	}
	if mark(ManifestFile) {
		return b.String(), all
	}
	for _, name := range []string{portableFile, ".claude-plugin/" + portableFile, "mcp.json", ".mcp.json"} {
		mark(name)
	}
	if mark("commands") {
		found, _ := fs.Glob(os.DirFS(dir), "commands/*.md")
		for _, file := range found {
			mark(file)
		}
	}
	return b.String(), all
}

// watched wraps fs.FS to flag any read error other than ErrNotExist so incomplete reads are not cached.
type watched struct {
	fs.FS
	failed bool
}

func (w *watched) note(err error) {
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.failed = true
	}
}

func (w *watched) Open(name string) (fs.File, error) {
	file, err := w.FS.Open(name)
	w.note(err)
	return file, err
}

func (w *watched) ReadFile(name string) ([]byte, error) {
	data, err := fs.ReadFile(w.FS, name)
	w.note(err)
	return data, err
}

func (w *watched) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := fs.ReadDir(w.FS, name)
	w.note(err)
	return entries, err
}

func (w *watched) Stat(name string) (fs.FileInfo, error) {
	info, err := fs.Stat(w.FS, name)
	w.note(err)
	return info, err
}

// Maximum number of parsed file entries cached in byFile.
const filesKept = 256

// byFile caches parsed file values keyed by path, re-parsing when the file version changes.
type byFile[T any] struct {
	mu   sync.Mutex
	held map[string]fileMade[T]
}

type fileMade[T any] struct {
	stamp string
	made  T
}

// read returns the parsed value for path (recomputing only if changed) and its FileInfo, or ok=false if unreadable.
func (b *byFile[T]) read(path string, parse func(data []byte) T) (T, fs.FileInfo, bool) {
	var none T
	stamp, settled := fsx.Settled(path)
	info, err := os.Stat(path)
	if err != nil {
		return none, nil, false
	}
	b.mu.Lock()
	kept, ok := b.held[path]
	b.mu.Unlock()
	if ok && settled && kept.stamp == stamp {
		return kept.made, info, true
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return none, info, false
	}
	made := parse(data)
	if settled && fsx.Version(path) == stamp {
		b.mu.Lock()
		if b.held == nil {
			b.held = map[string]fileMade[T]{}
		}
		if _, known := b.held[path]; !known && len(b.held) >= filesKept {
			for other := range b.held {
				delete(b.held, other)
				break
			}
		}
		b.held[path] = fileMade[T]{stamp: stamp, made: made}
		b.mu.Unlock()
	}
	return made, info, true
}

// keep evicts cached entries under folder that are not in used.
func (b *byFile[T]) keep(folder string, used map[string]bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for path := range b.held {
		if fsx.Within(path, folder) && !used[path] {
			delete(b.held, path)
		}
	}
}
