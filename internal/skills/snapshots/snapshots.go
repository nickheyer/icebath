// Copies of a profile's skills tree taken before the curator changes it, alpha's snapshots: an archive of the tree beside a manifest of it,
// in a folder of their own named by the time they were taken, kept to a count and an age, compared with the tree or with another copy, and
// put back whole or one skill at a time
package snapshots

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Files of a snapshot's folder: the archive of the tree and its manifest
const (
	Archive  = "skills.tar.gz"
	Manifest = "manifest.json"
)

// Folders a restore stages the tree it replaces in, and the one it leaves when what it staged could not be put back
const (
	stagingPrefix    = ".rollback-staging-"
	unrestoredPrefix = ".rollback-unrestored-"
)

// Entries of a skills tree a snapshot leaves out wherever they are: the copies themselves, the hub's own, the locks, a repository, the
// archive of skills, the change log, and the lock of the records of use, which a restore must never move while it is held
var excluded = map[string]bool{".curator_backups": true, ".hub": true, ".locks": true, ".git": true, ".archive": true,
	".curator_ledger.jsonl": true, ".usage.json.lock": true}

// Folders a tool keeps its own state in, never part of a skill: left out of snapshots and of the change log of skills
var Transient = map[string]bool{".venv": true, "venv": true, "env": true, ".env": true, "node_modules": true, "__pycache__": true,
	".pytest_cache": true, ".mypy_cache": true, ".ruff_cache": true, ".git": true}

// Names of the snapshots' folders: the time they were taken, and a count when two were taken in one second
var idPattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}Z(-\d{2})?$`)

// Errors a user reads
var (
	ErrNoTree   = errors.New("There is no skills folder to take a copy of.")
	ErrGone     = errors.New("That snapshot is no longer kept.")
	ErrNoFolder = errors.New("The snapshot has no skill in that folder.")
)

// A restore that put the snapshot back while some of what tools keep of their own, or of what snapshots leave out, could not come back
// from what it replaced: those paths of the tree, slash separated, are kept in the folder named, the only copy of them
type Stranded struct {
	Dir   string
	Paths []string
}

func (s *Stranded) Error() string {
	return fmt.Sprintf("The skills were put back, but %s could not come back from what they replaced. A copy is kept in %s.",
		strs.And(s.Paths), s.Dir)
}

// A copy of the tree, as its manifest says, with the folder it is kept in
type Snapshot struct {
	ID      string    `json:"id"`
	Reason  string    `json:"reason"`
	Created time.Time `json:"created_at"`
	Archive string    `json:"archive"`
	Bytes   int64     `json:"archive_bytes"`
	// SKILL.md files the tree held
	SkillFiles int `json:"skill_files"`
	// Run of the curator it was taken before, empty for one taken otherwise
	Run string `json:"run,omitempty"`
	Dir string `json:"-"`
}

// The snapshots of one skills tree: the folders of the folder they are kept in
type Store struct {
	Dir string
}

// Name of a snapshot taken at the time
func ID(at time.Time) string {
	return at.UTC().Format("2006-01-02T15-04-05") + "Z"
}

// Whether the path of the tree, slash separated, is left out of snapshots: an excluded name anywhere in it, or a transient folder among
// its folders
func Left(rel string, dir bool) bool {
	parts := strings.Split(strings.Trim(rel, "/"), "/")
	folders := parts
	if !dir {
		folders = parts[:len(parts)-1]
	}
	return slices.ContainsFunc(parts, func(p string) bool { return excluded[p] }) ||
		slices.ContainsFunc(folders, func(p string) bool { return Transient[p] })
}

// One entry of a tree or a snapshot: a folder, a file with its bytes and permissions, or a link with the path it points at
type entry struct {
	dir  bool
	mode fs.FileMode
	data []byte
	link string
}

// Whether the entry is a regular file
func (e entry) file() bool { return !e.dir && e.link == "" }

// Entries of the tree a snapshot holds, by their slash separated paths: folders, regular files and links, kept as links and never followed
func read(tree string) (map[string]entry, error) {
	out := map[string]entry{}
	err := filepath.WalkDir(tree, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == tree {
			return nil
		}
		rel, err := filepath.Rel(tree, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if Left(rel, d.IsDir()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case d.IsDir():
			out[rel] = entry{dir: true, mode: 0o755}
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			out[rel] = entry{link: target}
		case d.Type().IsRegular():
			info, err := d.Info()
			if err != nil {
				return err
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[rel] = entry{mode: info.Mode().Perm(), data: data}
		}
		return nil
	})
	return out, err
}

// The regular files of a tree as a snapshot would hold them, by their slash separated paths
func TreeFiles(tree string) (map[string][]byte, error) {
	entries, err := read(tree)
	if err != nil {
		return nil, err
	}
	return files(entries), nil
}

func files(entries map[string]entry) map[string][]byte {
	out := map[string][]byte{}
	for rel, e := range entries {
		if e.file() {
			out[rel] = e.data
		}
	}
	return out
}

// Takes a snapshot of the tree, before the run of the id when one is named, for the reason: its archive, then its manifest. A snapshot that
// could not be taken whole is removed, never left behind
func (s Store) Take(tree, reason, run string, now time.Time) (Snapshot, error) {
	if !fsx.IsDir(tree) {
		return Snapshot{}, ErrNoTree
	}
	entries, err := read(tree)
	if err != nil {
		return Snapshot{}, err
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return Snapshot{}, err
	}
	base := ID(now)
	id := base
	for n := 1; fsx.Exists(filepath.Join(s.Dir, id)); n++ {
		id = fmt.Sprintf("%s-%02d", base, n)
	}
	dest := filepath.Join(s.Dir, id)
	if err := os.Mkdir(dest, 0o700); err != nil {
		return Snapshot{}, err
	}
	snap := Snapshot{ID: id, Reason: reason, Created: now.UTC(), Archive: Archive, Run: run, Dir: dest}
	for rel, e := range entries {
		if e.file() && path.Base(rel) == "SKILL.md" {
			snap.SkillFiles++
		}
	}
	err = pack(entries, filepath.Join(dest, Archive))
	if err == nil {
		var info os.FileInfo
		if info, err = os.Stat(filepath.Join(dest, Archive)); err == nil {
			snap.Bytes = info.Size()
			var data []byte
			if data, err = json.MarshalIndent(snap, "", "  "); err == nil {
				err = fsx.Write(filepath.Join(dest, Manifest), data, 0o600)
			}
		}
	}
	if err != nil {
		os.RemoveAll(dest)
		return Snapshot{}, err
	}
	return snap, nil
}

// Writes the entries as a gzip compressed tar archive, in the order of their paths
func pack(entries map[string]entry, archive string) error {
	f, err := os.OpenFile(archive, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	zipped := gzip.NewWriter(f)
	w := tar.NewWriter(zipped)
	for _, rel := range slices.Sorted(maps.Keys(entries)) {
		e := entries[rel]
		header := &tar.Header{Name: rel, Mode: int64(e.mode), ModTime: time.Unix(0, 0), Typeflag: tar.TypeReg, Size: int64(len(e.data))}
		switch {
		case e.dir:
			header.Name, header.Typeflag, header.Size = rel+"/", tar.TypeDir, 0
		case e.link != "":
			header.Typeflag, header.Linkname, header.Mode, header.Size = tar.TypeSymlink, e.link, 0o777, 0
		}
		if err = w.WriteHeader(header); err != nil {
			break
		}
		if e.file() {
			if _, err = w.Write(e.data); err != nil {
				break
			}
		}
	}
	return errors.Join(err, w.Close(), zipped.Close(), f.Close())
}

// Entries of the snapshot's archive by their paths. An error for a member whose path would leave the tree or is one snapshots leave out,
// and for one below a link, which writing it would follow
func unpack(snap Snapshot) (map[string]entry, error) {
	f, err := os.Open(filepath.Join(snap.Dir, cmpOr(snap.Archive, Archive)))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zipped, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer zipped.Close()
	r := tar.NewReader(zipped)
	out := map[string]entry{}
	for {
		header, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		rel := strings.TrimSuffix(header.Name, "/")
		if !filepath.IsLocal(filepath.FromSlash(rel)) || strings.Contains(rel, `\`) || Left(rel, header.Typeflag == tar.TypeDir) {
			return nil, fmt.Errorf("The snapshot %s contains %s, which does not belong in a skills tree, so the snapshot was not restored.", snap.ID, header.Name)
		}
		switch header.Typeflag {
		case tar.TypeDir:
			out[rel] = entry{dir: true, mode: 0o755}
		case tar.TypeSymlink:
			if header.Linkname == "" {
				return nil, fmt.Errorf("The snapshot %s has a link %s that points nowhere, so the snapshot was not restored.", snap.ID, header.Name)
			}
			out[rel] = entry{link: header.Linkname}
		case tar.TypeReg:
			data, err := io.ReadAll(r)
			if err != nil {
				return nil, err
			}
			out[rel] = entry{mode: fs.FileMode(header.Mode).Perm() | 0o600, data: data}
		}
	}
	for rel := range out {
		for dir := path.Dir(rel); dir != "."; dir = path.Dir(dir) {
			if out[dir].link != "" {
				return nil, fmt.Errorf("The snapshot %s has %s below the link %s, so the snapshot was not restored.", snap.ID, rel, dir)
			}
		}
	}
	return out, nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// The regular files the snapshot holds, by their slash separated paths
func Files(snap Snapshot) (map[string][]byte, error) {
	entries, err := unpack(snap)
	if err != nil {
		return nil, err
	}
	return files(entries), nil
}

// The snapshot of the id, ErrGone for one not kept whole
func (s Store) Get(id string) (Snapshot, error) {
	if !idPattern.MatchString(id) {
		return Snapshot{}, ErrGone
	}
	dir := filepath.Join(s.Dir, id)
	data, err := os.ReadFile(filepath.Join(dir, Manifest))
	if err != nil {
		return Snapshot{}, ErrGone
	}
	var snap Snapshot
	if json.Unmarshal(data, &snap) != nil || !fsx.IsFile(filepath.Join(dir, cmpOr(snap.Archive, Archive))) {
		return Snapshot{}, ErrGone
	}
	snap.ID, snap.Dir = id, dir
	return snap, nil
}

// The snapshots kept whole, the newest first
func (s Store) List() ([]Snapshot, error) {
	entries, err := os.ReadDir(s.Dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Snapshot
	for _, e := range entries {
		if snap, err := s.Get(e.Name()); err == nil {
			out = append(out, snap)
		}
	}
	slices.SortFunc(out, func(a, b Snapshot) int { return strings.Compare(b.ID, a.ID) })
	return out, nil
}

// What the folder of the snapshots holds beside them: the folders failed restores kept, each the only copy of what it could not put back,
// and the folders named as snapshots that do not read as one, their manifest or archive missing or broken. Whole paths, sorted
func (s Store) Strays() (unrestored, broken []string, err error) {
	entries, err := os.ReadDir(s.Dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	for _, e := range entries {
		switch {
		case strings.HasPrefix(e.Name(), unrestoredPrefix):
			unrestored = append(unrestored, filepath.Join(s.Dir, e.Name()))
		case idPattern.MatchString(e.Name()):
			if _, err := s.Get(e.Name()); err != nil {
				broken = append(broken, filepath.Join(s.Dir, e.Name()))
			}
		}
	}
	return unrestored, broken, nil
}

// Removes the snapshot of the id
func (s Store) Remove(id string) error {
	if _, err := s.Get(id); err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join(s.Dir, id))
}

// Removes the snapshots past the newest count, and those older than the age when one is given, the newest always kept and the protected
// ones too, with the staging folders restores left. The ids removed, the oldest first
func (s Store) Prune(keep int, age time.Duration, now time.Time, protect map[string]bool) ([]string, error) {
	snaps, err := s.List()
	if err != nil {
		return nil, err
	}
	var removed []string
	for i, snap := range slices.Backward(snaps) {
		old := age > 0 && now.Sub(snap.Created) > age
		if i == 0 || protect[snap.ID] || i < max(keep, 1) && !old {
			continue
		}
		if err := os.RemoveAll(snap.Dir); err != nil {
			return removed, err
		}
		removed = append(removed, snap.ID)
	}
	entries, _ := os.ReadDir(s.Dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), stagingPrefix) {
			os.RemoveAll(filepath.Join(s.Dir, e.Name()))
		}
	}
	return removed, nil
}

// How one file differs between two copies of a tree
type Change struct {
	Path string
	// added, removed or changed
	Kind string
	// Unified diff of the change, empty for a file that is not text
	Diff string
}

// Kinds of change
const (
	Added   = "added"
	Removed = "removed"
	Changed = "changed"
)

// How the files of the second copy differ from those of the first, by path
func Compare(before, after map[string][]byte) []Change {
	var out []Change
	text := func(data []byte) bool { return utf8.Valid(data) && !bytes.ContainsRune(data, 0) }
	paths := map[string]bool{}
	for p := range before {
		paths[p] = true
	}
	for p := range after {
		paths[p] = true
	}
	for _, p := range slices.Sorted(maps.Keys(paths)) {
		was, had := before[p]
		is, has := after[p]
		change := Change{Path: p}
		switch {
		case !had:
			change.Kind = Added
		case !has:
			change.Kind = Removed
		case bytes.Equal(was, is):
			continue
		default:
			change.Kind = Changed
		}
		if text(was) && text(is) {
			change.Diff = diff.Files(string(was), string(is), p)
		}
		out = append(out, change)
	}
	return out
}

// Keeps a staging folder that holds the only copy of something under a name no prune takes: the folder it is kept in, the staging folder
// itself when it could not be renamed, and why not then
func (s Store) strand(staging, id string) (string, error) {
	kept := filepath.Join(s.Dir, unrestoredPrefix+id+"-"+strs.Random(3))
	if err := os.Rename(staging, kept); err != nil {
		return staging, err
	}
	return kept, nil
}

// Puts the snapshot back into the tree: the whole tree, or the one folder of a skill when one is named, the rest of the tree as it is; a
// folder of the tree the snapshot does not hold is taken out. What it replaces is staged aside first and put back when the restore fails;
// links are made after every file, as they were. The folders tools keep their own state in and the entries snapshots leave out come back
// from what was replaced, at any depth, where their folder still is. Should what was staged not come back, it is kept and named; a
// *Stranded error says the snapshot was put back while some of it is kept so
func (s Store) Restore(snap Snapshot, tree, folder string) error {
	entries, err := unpack(snap)
	if err != nil {
		return err
	}
	folder = strings.Trim(path.Clean("/"+filepath.ToSlash(strings.TrimSpace(folder))), "/")
	if folder != "" {
		within := map[string]entry{}
		for rel, e := range entries {
			if rel == folder || strings.HasPrefix(rel, folder+"/") {
				within[rel] = e
			}
		}
		// A folder the snapshot does not hold is put back as it had it, taken out of the tree, when the tree has it: a skill made since
		if Left(folder, true) || len(within) == 0 && !fsx.Lexists(filepath.Join(tree, filepath.FromSlash(folder))) {
			return ErrNoFolder
		}
		entries = within
	}
	if err := os.MkdirAll(tree, 0o755); err != nil {
		return err
	}
	staging := filepath.Join(s.Dir, stagingPrefix+snap.ID+"-"+strs.Random(3))
	if err := os.MkdirAll(staging, 0o700); err != nil {
		return err
	}
	// The entries the restore replaces: the folder of the skill, or every top level entry of the tree a snapshot holds
	var replaced []string
	if folder != "" {
		if fsx.Lexists(filepath.Join(tree, filepath.FromSlash(folder))) {
			replaced = []string{folder}
		}
	} else {
		top, err := os.ReadDir(tree)
		if err != nil {
			os.RemoveAll(staging)
			return err
		}
		for _, e := range top {
			if !excluded[e.Name()] {
				replaced = append(replaced, e.Name())
			}
		}
	}
	// What the restore moved aside, and the top level entries (or the folder) it wrote, which alone a failure takes away again
	var staged []string
	wrote := map[string]bool{}
	putBack := func() error {
		var failed []error
		for _, rel := range staged {
			target := filepath.Join(tree, filepath.FromSlash(rel))
			os.RemoveAll(target)
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				failed = append(failed, err)
				continue
			}
			if err := os.Rename(filepath.Join(staging, filepath.FromSlash(rel)), target); err != nil {
				failed = append(failed, err)
			}
		}
		return errors.Join(failed...)
	}
	// Fails the restore, the tree as it was put back. What can't come back is kept beside the snapshots under a name said
	fail := func(cause error) error {
		for written := range wrote {
			os.RemoveAll(filepath.Join(tree, filepath.FromSlash(written)))
		}
		if err := putBack(); err != nil {
			kept, renamed := s.strand(staging, snap.ID)
			if renamed != nil {
				return fmt.Errorf("The snapshot could not be restored (%v), and the skills it was replacing could not all be put back either (%v). "+
					"They are in %s, which the next snapshot prune removes, so move them away first.", cause, err, kept)
			}
			return fmt.Errorf("The snapshot could not be put back (%v), and what it was to replace could not all come back either (%v). It is kept in %s.",
				cause, err, kept)
		}
		os.RemoveAll(staging)
		return cause
	}
	for _, rel := range replaced {
		into := filepath.Join(staging, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(into), 0o700); err != nil {
			return fail(err)
		}
		if err := os.Rename(filepath.Join(tree, filepath.FromSlash(rel)), into); err != nil {
			return fail(err)
		}
		staged = append(staged, rel)
	}
	// Folders and files first, then the links, so nothing is ever written through a link
	paths := slices.Sorted(maps.Keys(entries))
	slices.SortStableFunc(paths, func(a, b string) int {
		la, lb := entries[a].link != "", entries[b].link != ""
		switch {
		case la == lb:
			return 0
		case la:
			return 1
		}
		return -1
	})
	for _, rel := range paths {
		e, target := entries[rel], filepath.Join(tree, filepath.FromSlash(rel))
		top, _, _ := strings.Cut(rel, "/")
		if folder != "" {
			top = folder
		}
		wrote[top] = true
		switch {
		case e.dir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return fail(err)
			}
		case e.link != "":
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return fail(err)
			}
			if err := os.Symlink(e.link, target); err != nil {
				return fail(err)
			}
		default:
			if err := fsx.Write(target, e.data, e.mode); err != nil {
				return fail(err)
			}
		}
	}
	if stranded := carry(staging, tree); len(stranded) > 0 {
		kept, err := s.strand(staging, snap.ID)
		if err != nil {
			kept += ", which the next snapshot prune removes, so move it away first"
		}
		return &Stranded{Dir: kept, Paths: stranded}
	}
	return os.RemoveAll(staging)
}

// Moves back from what a restore staged the entries snapshots leave out and the folders tools keep their own state in, at any depth,
// where their folder is in the tree again and nothing took their place: the slash separated paths of those that could not be moved
func carry(staging, tree string) []string {
	var failed []string
	var walk func(dir string)
	walk = func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			if !excluded[e.Name()] && !(e.IsDir() && Transient[e.Name()]) {
				if e.IsDir() {
					walk(p)
				}
				continue
			}
			rel, err := filepath.Rel(staging, p)
			if err != nil {
				continue
			}
			target := filepath.Join(tree, rel)
			if !folders(tree, filepath.Dir(rel)) || fsx.Lexists(target) {
				continue
			}
			if err := os.Rename(p, target); err != nil {
				failed = append(failed, filepath.ToSlash(rel))
			}
		}
	}
	walk(staging)
	slices.Sort(failed)
	return failed
}

// Whether every step of the path below the tree is a folder of its own, no link among them
func folders(tree, rel string) bool {
	at := tree
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if part == "." || part == "" {
			continue
		}
		at = filepath.Join(at, part)
		if info, err := os.Lstat(at); err != nil || !info.IsDir() {
			return false
		}
	}
	return true
}
