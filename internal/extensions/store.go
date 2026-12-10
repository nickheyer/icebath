package extensions

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	launchconfig "github.com/nickheyer/icebath/v2/internal/launch/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// File of an extension's folder saying where it came from
const recordFile = ".icebath-install.json"

// Where an extension was installed from
const (
	FromCatalog = "catalog"
	FromGit     = "git"
	FromFolder  = "folder"
)

// Where an extension came from and what it was installed at, which an update fetches from again
type Record struct {
	Source string `json:"source"`
	// Catalog entry it was installed as, empty for one of an address, and the tier the catalog gave that entry then
	Entry string `json:"entry,omitempty"`
	Tier  string `json:"tier,omitempty"`
	// Repository, the ref asked for, the commit it was at and the folder of it, or the folder of this computer it was copied from
	URL    string `json:"url,omitempty"`
	Ref    string `json:"ref,omitempty"`
	Commit string `json:"commit,omitempty"`
	Subdir string `json:"subdir,omitempty"`
	// Digest of the files installed, which a check of the folder compares against
	Digest    string    `json:"digest,omitempty"`
	Installed time.Time `json:"installed"`
	Updated   time.Time `json:"updated,omitzero"`
	// What it reached when the user agreed to it
	Reach Reach `json:"reach"`
}

// One extension of a profile's extensions folder
type Extension struct {
	Name     string
	Dir      string
	Manifest *Manifest
	Record   Record
	// Turned on in the profile's settings
	On bool
	// Why it can't load, empty when it can
	Problem string
	// Root of the project whose folder it comes from, the sessions working there alone getting what it adds. Empty for one of the
	// profile's extensions folder
	Place string
	// Its own data folder and log where they are not those of its name in the profile's folders, as for an extension of a project or one
	// a validation tries out
	data, log string
	// What a validation's run of its code offered and asked, nil for an extension that is no trial
	trial *trial
}

// What a word saying how an extension stands calls for, which the color it takes says
type Tone int

const (
	Fine Tone = iota
	Idle
	Heed
	Broken
)

// How an extension the service lists stands, in one word of the one vocabulary every screen and command of the extensions says it in,
// with its tone
func Stands(e *extensionsv1.Extension, safe bool) (string, Tone) {
	switch {
	case e.GetProblem() != "":
		return "Broken", Broken
	case !e.GetOn():
		return "Off", Idle
	case safe:
		return "Safe mode", Idle
	case e.GetFailed() != "":
		return "Failed", Broken
	case len(e.GetMissing()) > 0:
		return "Needs values", Heed
	case e.GetUpdate() != nil:
		return "Outdated", Heed
	case e.GetRunning():
		return "Running", Fine
	}
	return "On", Fine
}

// Title a user knows the extension by
func (e *Extension) Title() string {
	if e.Manifest != nil {
		return cmp.Or(e.Manifest.Title, e.Manifest.Name, e.Name)
	}
	return e.Name
}

// Extensions folder of the profile
func Folder(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "extensions")
}

// Own data folder of an extension of the profile
func DataFolder(cfg *config.Config, name string) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "extension-data", name)
}

// Folder of the profile's cache the host keeps something of extensions in, such as their compiled modules
func cacheFolder(cfg *config.Config, part string) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "extensions", part)
}

// Every extension of the profile's extensions folder, by name
func (h *Extensions) Installed(cfg *config.Config) []*Extension {
	return h.installed(cfg, true)
}

// Every extension of the profile's extensions folder, by name, with whether the profile turned each on when on says so. Whether each is on
// is read through one reading of the settings, whose sections are made once for every extension rather than once for each. The sections of
// the extensions' own settings are made without it, as making them is what reading a setting does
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
		// A folder linked in is one too, as Extension finds it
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

// Extension of the profile with the name, false when its folder has none
func (h *Extensions) Extension(cfg *config.Config, name string) (*Extension, bool) {
	if !h.Has(cfg, name) {
		return nil, false
	}
	e := h.read(cfg, name)
	e.On = On(cfg, name)
	return e, true
}

// Has reports whether the profile's extensions folder contains an extension with that name, using the same lookup as Extension but
// without reading the extension
func (h *Extensions) Has(cfg *config.Config, name string) bool {
	return ValidName(name) && fsx.IsDir(filepath.Join(Folder(cfg), name))
}

// Extension of the profile's folder with the name as its files say, whether it is on left to the caller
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
		e.Problem = fmt.Sprintf("Its folder is called %s but its manifest says %s.", name, manifest.Name)
	case manifest.Code() && !slices.Contains(h.Forms(), manifest.Runtime):
		e.Problem = fmt.Sprintf("It runs as %s, which this build of icebath can't run.", manifest.Runtime)
	case Older(manifest.Icebath):
		e.Problem = fmt.Sprintf("It needs icebath %s or newer.", manifest.Icebath)
	}
	return e
}

// Whether the profile runs in safe mode, which leaves every extension out
func Safe(cfg *config.Config) bool {
	// Read without the secret stores, which ask the extensions for their own stores and so would come back here
	return cfg == nil || cfg.Plain().GetBool(launchconfig.SafeMode)
}

// First of the variables of the names the profile has not set, empty when it set every one, which a registration that needs them waits for
func Unset(cfg *config.Config, names []string) string {
	for _, name := range names {
		if cfg == nil || cfg.Getenv(name) == "" {
			return name
		}
	}
	return ""
}

// Extensions of the profile that are on and can load, none in safe mode
func (h *Extensions) Active(cfg *config.Config) []*Extension {
	if Safe(cfg) {
		return nil
	}
	return slices.DeleteFunc(h.Installed(cfg), func(e *Extension) bool { return !e.On || e.Problem != "" })
}

// Whether the profile turned the extension on
func On(cfg *config.Config, name string) bool {
	return cfg.GetBool(extensionsconfig.Of(name, extensionsconfig.Enabled))
}

// Turns an extension of the profile on or off, what follows its extensions told either way, one of files alone too
func (h *Extensions) Turn(cfg *config.Config, name string, on bool) error {
	if err := cfg.Set(extensionsconfig.Of(name, extensionsconfig.Enabled), on); err != nil {
		return err
	}
	err := h.turned(cfg, name, on)
	// The open sessions of the profile hear what went live of one turned on, and lose a note still waiting of one turned off
	if e, ok := h.Extension(cfg, name); ok && on {
		h.announce(cfg, e)
	} else {
		h.withdraw(cfg.Profile(), name)
	}
	return err
}

// What follows an extension of the profile turned on or off: it is read again from its folder, stopped when it turned off, and the
// listeners told
func (h *Extensions) turned(cfg *config.Config, name string, on bool) error {
	h.folders.forget(filepath.Join(Folder(cfg), name))
	var err error
	if !on {
		err = h.stopOne(cfg.Profile(), name)
	}
	h.changed(cfg.Profile())
	return err
}

// Writes the record of an extension's folder
func writeRecord(dir string, record Record) error {
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(filepath.Join(dir, recordFile), append(data, '\n'), 0o644)
}

// Copies the files of a folder into one that is not there yet, its git folder left out and links refused
func copyFolder(from, to string) error {
	return fsx.CopyTree(os.DirFS(from), to, func(name string) bool { return name == ".git" })
}

// Digest of the files of an extension's folder, its record and the files leave names left out: each file's path and bytes in path order
func digest(dir string, leave ...string) (string, error) {
	return fsx.TreeDigest(os.DirFS(dir), func(name string) bool {
		return name == recordFile || name == ".git" || slices.Contains(leave, name)
	})
}

// Removes a folder of the extensions folder, the name checked so nothing outside it goes
func removeFolder(cfg *config.Config, name string) error {
	if !ValidName(name) {
		return errors.New("That is not the name of an extension.")
	}
	return os.RemoveAll(filepath.Join(Folder(cfg), name))
}

// Whether the version of icebath an extension needs is newer than this one. A build that says no version is never older
func Older(needs string) bool {
	needs = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(needs), ">="))
	version := provider.Version()
	return needs != "" && version != "dev" && strs.CompareVersions(needs, version) > 0
}

// Extensions as last read from their folders, by folder, each read again once a file the reading looks at changed
type folders struct {
	mu   sync.Mutex
	held map[string]folderRead
}

// What reading an extension's folder gave: its record, and its manifest or why it has none, with how the files the reading looks at stood
type folderRead struct {
	stamp    string
	record   Record
	manifest *Manifest
	err      error
}

// Record and manifest of the extension's folder, read again only when a file a reading looks at changed since the last one, and on each
// get while one changed a moment ago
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
	// A reading that met a file it could not read, or files that changed while it read them or a moment before, is not kept, so the next
	// one reads again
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

// Lets go of the extensions of the folder whose names are not among those it holds now
func (f *folders) keep(folder string, names map[string]bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for dir := range f.held {
		if filepath.Dir(dir) == folder && !names[filepath.Base(dir)] {
			delete(f.held, dir)
		}
	}
}

// Lets go of the extension of the folder, one installed again or removed
func (f *folders) forget(dir string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.held, dir)
}

// How the files a reading of an extension's folder looks at stand: the version of each, or that it is not there, and whether every one is
// settled. The folder's own version moves when a file is added to it or goes from it, a folder of styles' when a style is. The reading
// takes only the names of what those folders hold, and the contents of the files named here
func folderStamp(dir string) (string, bool) {
	var b strings.Builder
	all := true
	mark := func(name string) bool {
		version, settled := fsx.Settled(filepath.Join(dir, filepath.FromSlash(name)))
		all = all && settled
		b.WriteString(name + " " + cmp.Or(version, "-") + "\n")
		return version != ""
	}
	for _, name := range []string{".", recordFile, "skills", "styles"} {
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

// Files of a folder that note whether any of them could not be read for a reason other than not being there, such as one it was not allowed
// to open, so a reading through them is known to be whole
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

// Most files a byFile keeps what was made of
const filesKept = 256

// What was made of files, by path, each made again once its file changed
type byFile[T any] struct {
	mu   sync.Mutex
	held map[string]fileMade[T]
}

type fileMade[T any] struct {
	stamp string
	made  T
}

// What parse made of the file at the path as it stands, made again only when the file changed since, with how the file stands. false when
// the file can't be read, nil info when it is not there. What parse answers is kept when the file was settled and stood still while it was
// read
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

// Lets go of the files under the folder but those named
func (b *byFile[T]) keep(folder string, used map[string]bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for path := range b.held {
		if fsx.Within(path, folder) && !used[path] {
			delete(b.held, path)
		}
	}
}
