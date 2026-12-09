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

	"github.com/nickheyer/icebath/v2/internal/config"
)

// setAside is the folder under the settings folder where Divert keeps the messages a store refused, one file for each session
const setAside = "set-aside"

// archived is the delete reason for an archive, which hides sessions and keeps their files
const archived = "archive"

// notSameDevice is ERROR_NOT_SAME_DEVICE, the error Windows gives for a rename onto another volume
const notSameDevice = syscall.Errno(17)

// errReplaced refuses to copy an entry that another entry replaced after Lstat described it, so a copy never follows a link put there
var errReplaced = errors.New("Another entry took the name while the entry was being copied, so the entry stays where it was.")

// errKind refuses to copy an entry that is not a folder, a file or a link, such as a socket or a device
var errKind = errors.New("Only folders, files and links can be copied to another volume, so the entry stays where it was.")

// Artifacts lists the files and folders that sessions leave in one folder beside the store. They are removed once a delete or a prune
// that took their session commits, and a failure to remove one never fails the delete. They follow their session when it moves to
// another profile. A session id in a name is always read literally, so an id with *, ? or [ in it matches only its own files.
type Artifacts struct {
	// Dir is the folder with the files
	Dir string
	// Files are the fixed file names that one session keeps in the folder, whether the files exist or not, each written around the
	// session id
	Files []Filename
	// Runs are the families of numbered files that one session can leave in the folder. A file belongs to a family when its name is the
	// text before the id, the id, an underscore and any text, then the text after
	Runs []Filename
	// Folders are the folder names that one session keeps in the folder, each written around the session id. A delete removes each
	// folder with everything in it and never follows a symbolic link, so a link in place of the folder or inside it goes as a link, and
	// the place the link leads to keeps all its files
	Folders []Filename
}

// Filename is a file name written around a session id: the text before the id and the text after it.
type Filename struct {
	Before, After string
}

// Leaving is a registrant with sessions that leave files beside the store. Leaves returns the layouts for cfg, the settings for the
// profile that has the sessions. A move to another profile asks for the layouts on both profiles and pairs them in the order Leaves lists
// them, so each layout keeps its place in the list on every profile.
type Leaving interface {
	Leaves(cfg *config.Config) []Artifacts
}

// diverted returns the layout for the Divert files under the settings folder, the same layout that Divert uses.
func diverted(cfg *config.Config) Artifacts {
	return setAsideIn(cfg.Dir())
}

// distinct returns the ids in sorted order, without empty ids and without repeats
func distinct(ids []string) []string {
	return slices.Compact(slices.Sorted(slices.Values(slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == "" }))))
}

// Paths returns the session files and folders: every fixed file name whether the file exists or not, in the order Files lists them,
// then every folder name whether the folder exists or not, in the order Folders lists them, then every existing run file, sorted. A name
// that would not be one entry inside the folder is left out.
func (a Artifacts) Paths(id string) []string {
	if id == "" {
		return nil
	}
	return slices.Concat(a.within(a.Files, id), a.within(a.Folders, id), a.runs([]string{id}))
}

// Remove deletes every file and every folder that belongs to a session in ids. It reads the folder once for the whole batch, and it
// ignores entries that are not there and entries it fails to delete. A folder that has the name of a session file or a run file is not
// that file, so it stays. When Dir does not exist, Remove does nothing.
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

// MoveTo moves every file and folder that belongs to a session in ids into the folder dir under the same name, so the files follow
// sessions that move to another profile. It makes dir when it finds an entry to move. An entry that is not there is skipped. An entry
// with a name that dir already has stays where it is, so a move never writes over a file or a folder. A link moves as a link, and the
// place the link leads to keeps all its files. A failure leaves the entry where it was. When dir is on another volume, the entry is copied
// under the same rules and the original goes once the copy is complete. A folder that has the name of a session file or a run file is not
// that file, so it stays, as it stays on a delete. When dir is Dir, MoveTo does nothing.
func (a Artifacts) MoveTo(dir string, ids []string) {
	ids = distinct(ids)
	if len(ids) == 0 || filepath.Clean(dir) == filepath.Clean(a.Dir) {
		return
	}
	var paths []string
	// folders has the paths of the session folders, the only paths where a folder moves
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

// within returns the paths in the folder for the names written around the session id, leaving out every name that would not be one
// entry inside the folder
func (a Artifacts) within(names []Filename, id string) []string {
	var paths []string
	for _, name := range names {
		if entry, ok := name.For(id); ok {
			paths = append(paths, filepath.Join(a.Dir, entry))
		}
	}
	return paths
}

// removeFolder deletes the folder at path with everything in it, and never follows a symbolic link. A link at path goes as a link, the
// same as a file there, and os.RemoveAll removes each link inside the folder as a link and never opens a folder through one, so the place
// a link leads to keeps all its files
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

// removeFile deletes the entry at path the way a file is unlinked: a file goes, and a link goes as a link while the place it leads to
// keeps all its files. A folder stays, empty or not, because os.Remove would delete an empty one and a folder is never a session file. An
// entry that is not there is skipped
func removeFile(path string) {
	if info, err := os.Lstat(path); err == nil && !info.IsDir() {
		os.Remove(path)
	}
}

// moveEntry moves the entry at path, which Lstat described as info, to target when no entry has that name. A folder is renamed, and a
// folder that the system refuses to rename onto another volume is copied. A file first gets a second name at target, which the system
// refuses when target exists, and then loses the name at path. A file that can't get a second name, on another volume or on a file system
// without them, is copied. A link is made again at target with the same text. On Windows, where making a link can need a right that the
// user lacks, a link that can't be made again is renamed, and so is a junction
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
			// When another writer removed the old name meanwhile, the new name stays, because the file has no other name
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				os.Remove(target)
			}
		case !errors.Is(err, fs.ErrExist):
			moveAcross(path, target, info)
		}
	}
}

// taken reports whether an entry has the name path, and reports true when Lstat can't tell, so a move never writes over an entry
func taken(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

// crossed reports whether err is the refusal to rename an entry onto another volume
func crossed(err error) bool {
	if runtime.GOOS == "windows" {
		return errors.Is(err, notSameDevice)
	}
	return errors.Is(err, syscall.EXDEV)
}

// copied is one entry that a move across volumes copied: the entry path, the copy path, and what Lstat gave for the entry before the
// copy
type copied struct {
	from, to string
	info     fs.FileInfo
}

// changed reports whether the entry at from is not the entry that was copied any more: it is gone, another entry has its name, or a
// write changed its size or its modification time after the copy began. A file or a folder added to a folder changes the folder too
func (c copied) changed() bool {
	now, err := os.Lstat(c.from)
	return err != nil || !os.SameFile(c.info, now) || now.Size() != c.info.Size() || !now.ModTime().Equal(c.info.ModTime())
}

// moveAcross copies the entry at path to target and then removes the entry at path, for a move that a rename can't make. It reports
// whether the entry moved. Every copy is a new entry, so it never writes over one. When a copy fails, when the entry changed while it
// was copied, or when the first entry to go can't be removed, every copy goes and the entry stays where it was. Once an entry went, a
// later entry that can't be removed stays beside its copy, so nothing is lost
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
	// Each folder copy stays open to its owner while the copy fills it, and takes the folder permissions and modification time at the end
	for _, c := range slices.Backward(made) {
		if c.info.IsDir() {
			os.Chmod(c.to, c.info.Mode().Perm())
			os.Chtimes(c.to, time.Time{}, c.info.ModTime())
		}
	}
	return true
}

// undo removes the copies that a move across volumes made, the entries inside a folder before the folder. A folder where another writer
// put an entry stays with that entry
func undo(made []copied) {
	for _, c := range slices.Backward(made) {
		os.Remove(c.to)
	}
}

// copyEntry copies the entry at from, which Lstat described as info, to a new entry at to, and adds each entry it made to made, a folder
// before the entries in it. A folder is copied with everything in it, and the copy stays open to its owner until moveAcross gives it the
// folder permissions. A file is copied with its contents, its permissions and its modification time. A link is made again with the same
// text and never followed. Any other kind of entry fails the copy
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

// entriesOf reads the entries in the folder at path, and refuses when path is not the folder that Lstat described as info any more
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

// copyFile copies the file at from, which Lstat described as info, to a new file at to with its permissions and its modification time,
// and writes the copy to disk before it returns. It never writes over an entry at to, and a failed copy is removed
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
	// The permissions are set after the write, so the mask for new files never narrows them and a read-only file still gets its contents
	os.Chmod(to, info.Mode().Perm())
	os.Chtimes(to, time.Time{}, info.ModTime())
	return nil
}

// runs returns the existing run files for the sessions in ids, sorted, from one folder read. A folder that can't be read gives an empty
// list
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

// has reports whether name is a run file for an id in ids. The id is compared as text and never read as a pattern, and an id with an
// underscore in it is tried at every underscore, so request_dump_a_b_1.json belongs to the ids a and a_b alike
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

// single reports whether name is one entry inside its folder, so a session id with a separator or a parent step in it never reaches
// another folder. The name . is the folder itself, so removing it would remove every session's files. Windows drops a dot or a space at
// the end of a name and opens another entry, so on Windows a name that ends in one is refused too
func single(name string) bool {
	if name == "." || runtime.GOOS == "windows" && strings.TrimRight(name, ". ") != name {
		return false
	}
	return filepath.IsLocal(name) && filepath.Base(name) == name
}

// Leaves returns the layouts for the files that the profile sessions leave beside the store: the Divert files first, then the files that
// every registrant implementing Leaving declares, in this registry and in every nested registry. A registry nested in the host asks the
// host registry.
func (r *Registry) Leaves(cfg *config.Config) []Artifacts {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Leaves(cfg)
	}
	return append([]Artifacts{diverted(cfg)}, r.left(cfg)...)
}

// left returns the layouts that the registrants in this registry declare, including the registrants in nested registries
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

// Moved runs after sessions moved from the profile that from sets to the profile that to sets and the move committed. Every file and
// folder that Leaves names for the sessions under from moves to the same place under to by MoveTo, so the sessions keep them and a later
// delete finds them. Each registrant's layouts on the two profiles are paired in the order the registrant lists them, so a registrant
// with a different number of layouts on each profile never shifts the pairs for the other registrants. Once the files followed, every
// function registered with OnMoved hears of the move with the two profiles and the moved ids. A registry nested in the host passes the
// move to the host registry.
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

// moved moves the files that the registrants in this registry declare for the sessions in ids, including the registrants in nested
// registries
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

// Moving holds the files beside the store in place for a move to another profile, from before the profile changes until Moved returns,
// and returns the release. It waits for every Writing hold to end, and no Writing hold starts until the release. A registry nested in
// the host takes the host registry's lock, so every registry shares one lock.
func (r *Registry) Moving() (release func()) {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Moving()
	}
	r.moving.Lock()
	return r.moving.Unlock
}

// Writing holds the files beside the store against a move to another profile while the caller finds the session profile and writes a
// file for the session, and returns the release. Writes share the hold with each other. The caller takes no other Moving or Writing hold
// before the release, and deletes no session and moves no profile meanwhile, because Deleted, Cleared and Freeze hold the lock alone, and
// a move that waits for the lock keeps every later hold waiting too. A registry nested in the host takes the host registry's lock.
func (r *Registry) Writing() (release func()) {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.Writing()
	}
	r.moving.RLock()
	return r.moving.RUnlock
}
