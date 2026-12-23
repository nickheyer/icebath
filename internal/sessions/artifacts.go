package sessions

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// setAside is the directory under the config directory where Divert stores rejected messages per session.
const setAside = "set-aside"

// archived is the delete reason for archiving sessions while preserving their artifact files.
const archived = "archive"

// notSameDevice is Windows ERROR_NOT_SAME_DEVICE for cross-volume renames.
const notSameDevice = syscall.Errno(17)

// errReplaced refuses to copy an entry that changed after Lstat described it, preventing symlink races.
var errReplaced = errors.New("Entry was replaced during copy; leaving original in place.")

// errKind refuses to copy entries other than directories, regular files, and symlinks.
var errKind = errors.New("Only directories, regular files, and symlinks can be copied across volumes; leaving original in place.")

// Artifacts describes session-owned files and directories stored beside the database.
// They are deleted after session deletion commits and moved when sessions change profiles. Session IDs match literally rather than as globs.
type Artifacts struct {
	// Dir is the base directory containing the artifacts.
	Dir string
	// Files lists fixed filename templates containing the session ID.
	Files []Filename
	// Runs lists numbered file templates matching "<Before><id>_<suffix><After>".
	Runs []Filename
	// Folders lists directory name templates containing the session ID. Deletion removes directories recursively without following symlinks.
	Folders []Filename
}

// Filename defines a template around a session ID with Before and After affixes.
type Filename struct {
	Before, After string
}

// Leaving is implemented by registrants that store session files beside the database.
// Profile moves pair layouts by index between source and target profiles.
type Leaving interface {
	Leaves(cfg *config.Config) []Artifacts
}

// diverted returns the artifact layout for Divert files under cfg.Dir().
func diverted(cfg *config.Config) Artifacts {
	return setAsideIn(cfg.Dir())
}

// distinct returns sorted, deduplicated non-empty session IDs.
func distinct(ids []string) []string {
	return slices.Compact(slices.Sorted(slices.Values(slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == "" }))))
}

// Paths returns all artifact paths for id in order: fixed files, folders, then existing run files (omitting paths that escape Dir).
func (a Artifacts) Paths(id string) []string {
	if id == "" {
		return nil
	}
	return slices.Concat(a.within(a.Files, id), a.within(a.Folders, id), a.runs([]string{id}))
}

// Remove deletes all files and folders belonging to ids in a single directory scan, ignoring missing entries, errors, and directories matching file templates.
func (a Artifacts) Remove(ids []string) {
	ids = distinct(ids)
	if len(ids) == 0 {
		return
	}
	var files, folders []string
	for _, id := range ids {
		files = append(files, a.within(a.Files, id)...)
		folders = append(folders, a.within(a.Folders, id)...)
	}
	for _, path := range append(files, a.runs(ids)...) {
		removeFile(path)
	}
	for _, folder := range folders {
		removeFolder(folder)
	}
}

// MoveTo moves all artifacts belonging to ids into dir without overwriting existing entries or following symlinks, falling back to cross-volume copy-and-delete when needed.
func (a Artifacts) MoveTo(dir string, ids []string) {
	ids = distinct(ids)
	if len(ids) == 0 || filepath.Clean(dir) == filepath.Clean(a.Dir) {
		return
	}
	var paths []string
	// folders tracks directory template paths so directories matching file templates are not moved.
	folders := map[string]bool{}
	for _, id := range ids {
		paths = append(paths, a.within(a.Files, id)...)
		for _, folder := range a.within(a.Folders, id) {
			paths, folders[folder] = append(paths, folder), true
		}
	}
	ready := false
	for _, path := range append(paths, a.runs(ids)...) {
		info, err := os.Lstat(path)
		if err != nil || info.IsDir() && !folders[path] {
			continue
		}
		if !ready {
			if os.MkdirAll(dir, 0o700) != nil {
				return
			}
			ready = true
		}
		moveEntry(path, filepath.Join(dir, filepath.Base(path)), info)
	}
}

// within expands filename templates for id within Dir, skipping unsafe names.
func (a Artifacts) within(names []Filename, id string) []string {
	var paths []string
	for _, name := range names {
		if entry, ok := name.For(id); ok {
			paths = append(paths, filepath.Join(a.Dir, entry))
		}
	}
	return paths
}

// removeFolder deletes a directory recursively without following symlinks, or unlinks a symlink or file.
func removeFolder(path string) {
	info, err := os.Lstat(path)
	if err != nil {
		return
	}
	if info.IsDir() {
		os.RemoveAll(path)
		return
	}
	os.Remove(path)
}

// removeFile unlinks a file or symlink, ignoring directories and missing paths.
func removeFile(path string) {
	if info, err := os.Lstat(path); err == nil && !info.IsDir() {
		os.Remove(path)
	}
}

// moveEntry moves path (described by info) to target if target does not exist, using hard links, renames, or cross-volume copies.
func moveEntry(path, target string, info fs.FileInfo) {
	if taken(target) {
		return
	}
	mode := info.Mode()
	switch {
	case mode.IsDir():
		if err := os.Rename(path, target); err != nil && crossed(err) {
			moveAcross(path, target, info)
		}
	case mode&fs.ModeSymlink != 0 || runtime.GOOS == "windows" && mode&fs.ModeIrregular != 0:
		if !moveAcross(path, target, info) && runtime.GOOS == "windows" && !taken(target) {
			os.Rename(path, target)
		}
	default:
		switch err := os.Link(path, target); {
		case err == nil:
			// Keep target if another writer already removed the original path.
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				os.Remove(target)
			}
		case !errors.Is(err, fs.ErrExist):
			moveAcross(path, target, info)
		}
	}
}

// taken reports whether target exists or cannot be statted, preventing overwrites.
func taken(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

// crossed reports whether err indicates a cross-volume rename failure.
func crossed(err error) bool {
	if runtime.GOOS == "windows" {
		return errors.Is(err, notSameDevice)
	}
	return errors.Is(err, syscall.EXDEV)
}

// copied records a single entry copied during a cross-volume move.
type copied struct {
	from, to string
	info     fs.FileInfo
}

// changed reports whether c.from was removed, replaced, or modified since the copy began.
func (c copied) changed() bool {
	now, err := os.Lstat(c.from)
	return err != nil || !os.SameFile(c.info, now) || now.Size() != c.info.Size() || !now.ModTime().Equal(c.info.ModTime())
}

// moveAcross copies path to target and deletes the source on success, rolling back copies if the source changes or cannot be removed.
func moveAcross(path, target string, info fs.FileInfo) bool {
	var made []copied
	if err := copyEntry(path, target, info, &made); err != nil || slices.ContainsFunc(made, copied.changed) {
		undo(made)
		return false
	}
	for i, c := range slices.Backward(made) {
		if err := os.Remove(c.from); err != nil && !errors.Is(err, fs.ErrNotExist) && i == len(made)-1 {
			undo(made)
			return false
		}
	}
	// Apply directory permissions and timestamps after populating contents.
	for _, c := range slices.Backward(made) {
		if c.info.IsDir() {
			os.Chmod(c.to, c.info.Mode().Perm())
			os.Chtimes(c.to, time.Time{}, c.info.ModTime())
		}
	}
	return true
}

// undo removes copied targets in reverse order.
func undo(made []copied) {
	for _, c := range slices.Backward(made) {
		os.Remove(c.to)
	}
}

// copyEntry recursively copies a regular file, directory, or symlink from from to to and appends entries to made.
func copyEntry(from, to string, info fs.FileInfo, made *[]copied) error {
	mode := info.Mode()
	switch {
	case mode&fs.ModeSymlink != 0:
		text, err := os.Readlink(from)
		if err != nil {
			return err
		}
		if err := os.Symlink(text, to); err != nil {
			return err
		}
	case mode.IsDir():
		entries, err := entriesOf(from, info)
		if err != nil {
			return err
		}
		if err := os.Mkdir(to, 0o700); err != nil {
			return err
		}
		*made = append(*made, copied{from: from, to: to, info: info})
		for _, entry := range entries {
			inner, err := entry.Info()
			if err != nil {
				return err
			}
			if err := copyEntry(filepath.Join(from, entry.Name()), filepath.Join(to, entry.Name()), inner, made); err != nil {
				return err
			}
		}
		return nil
	case mode.IsRegular():
		if err := copyFile(from, to, info); err != nil {
			return err
		}
	default:
		return errKind
	}
	*made = append(*made, copied{from: from, to: to, info: info})
	return nil
}

// entriesOf lists directory entries after verifying path still refers to the same directory as info.
func entriesOf(path string, info fs.FileInfo) ([]fs.DirEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if opened, err := f.Stat(); err != nil || !os.SameFile(info, opened) {
		return nil, errReplaced
	}
	return f.ReadDir(-1)
}

// copyFile copies a regular file exclusively to to, syncs it, and applies original permissions and timestamps.
func copyFile(from, to string, info fs.FileInfo) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	if opened, err := in.Stat(); err != nil || !os.SameFile(info, opened) {
		return errReplaced
	}
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err = errors.Join(err, out.Sync(), out.Close()); err != nil {
		os.Remove(to)
		return err
	}
	// Apply permissions after writing so umask and read-only source modes do not interfere.
	os.Chmod(to, info.Mode().Perm())
	os.Chtimes(to, time.Time{}, info.ModTime())
	return nil
}

// runs returns sorted existing run file paths for ids from a single directory read.
func (a Artifacts) runs(ids []string) []string {
	if len(a.Runs) == 0 {
		return nil
	}
	entries, err := os.ReadDir(a.Dir)
	if err != nil {
		return nil
	}
	wanted := map[string]bool{}
	for _, id := range ids {
		wanted[id] = true
	}
	var paths []string
	for _, entry := range entries {
		if slices.ContainsFunc(a.Runs, func(run Filename) bool { return run.has(entry.Name(), wanted) }) {
			paths = append(paths, filepath.Join(a.Dir, entry.Name()))
		}
	}
	slices.Sort(paths)
	return paths
}

// has reports whether name matches the run template for any ID in ids, checking every underscore boundary literally.
func (run Filename) has(name string, ids map[string]bool) bool {
	if !strings.HasPrefix(name, run.Before) || !strings.HasSuffix(name, run.After) {
		return false
	}
	body := name[len(run.Before):]
	room := len(body) - len(run.After)
	for i := 0; i < room; i++ {
		if body[i] == '_' && ids[body[:i]] {
			return true
		}
	}
	return false
}

// single reports whether name is a single safe path component inside its parent directory.
func single(name string) bool {
	if name == "." || runtime.GOOS == "windows" && strings.TrimRight(name, ". ") != name {
		return false
	}
	return filepath.IsLocal(name) && filepath.Base(name) == name
}

// Leaves returns artifact layouts for cfg: Divert files first, followed by layouts from all Leaving registrants.
func (r *Registry) Leaves(cfg *config.Config) []Artifacts {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Leaves(cfg)
	}
	return append([]Artifacts{diverted(cfg)}, r.left(cfg)...)
}

// left collects artifact layouts from Leaving registrants in r and nested registries.
func (r *Registry) left(cfg *config.Config) []Artifacts {
	var layouts []Artifacts
	for _, registrant := range r.registrants {
		switch found := registrant.(type) {
		case *Registry:
			layouts = append(layouts, found.left(cfg)...)
		case Leaving:
			layouts = append(layouts, found.Leaves(cfg)...)
		}
	}
	return layouts
}

// Moved moves artifacts for ids from the from profile to the to profile after a profile move commits, then invokes OnMoved callbacks.
func (r *Registry) Moved(from, to *config.Config, ids []string) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.Moved(from, to, ids)
		return
	}
	ids = distinct(ids)
	if len(ids) == 0 {
		return
	}
	diverted(from).MoveTo(diverted(to).Dir, ids)
	r.moved(from, to, ids)
	for _, heard := range r.moves {
		heard(from.Profile(), to.Profile(), ids)
	}
}

// moved moves Leaving registrant artifacts for ids between profiles.
func (r *Registry) moved(from, to *config.Config, ids []string) {
	for _, registrant := range r.registrants {
		switch found := registrant.(type) {
		case *Registry:
			found.moved(from, to, ids)
		case Leaving:
			targets := found.Leaves(to)
			for i, layout := range found.Leaves(from) {
				if i < len(targets) {
					layout.MoveTo(targets[i].Dir, ids)
				}
			}
		}
	}
}

// Moving acquires an exclusive lock over session artifact files during a profile move, using the host lock if nested.
func (r *Registry) Moving() (release func()) {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Moving()
	}
	r.moving.Lock()
	return r.moving.Unlock
}

// Writing acquires a shared lock over session artifact files while writing an artifact, using the host lock if nested.
func (r *Registry) Writing() (release func()) {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Writing()
	}
	r.moving.RLock()
	return r.moving.RUnlock
}
