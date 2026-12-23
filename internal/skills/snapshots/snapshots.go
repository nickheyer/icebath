// Package snapshots archives, compares, and restores profile skills trees.
package snapshots

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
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
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Archive and manifest filenames inside each snapshot directory.
const (
	Archive  = "skills.tar.gz"
	Manifest = "manifest.json"
)

// Prefixes for restore staging directories and stranded unrestored backups.
const (
	stagingPrefix    = ".rollback-staging-"
	unrestoredPrefix = ".rollback-unrestored-"
)

// excluded lists tree entries omitted from snapshots and preserved across restores.
// .usage.json.lock must stay in place because restoring may happen while it is locked. .bundled_synced records the files of this
// computer as the last sync that changed nothing saw them, so a copy of it is never worth restoring. .bundled_copying names copies under
// way, which a restored tree does not hold, so restoring one would have the next start remove restored skills.
var excluded = sync.OnceValue(func() map[string]bool {
	return map[string]bool{".curator_backups": true, ".hub": true, ".locks": true, ".git": true, ".archive": true,
		".curator_ledger.jsonl": true, ".usage.json.lock": true, ".bundled_synced": true, ".bundled_copying": true}
})

// Transient lists tool-managed directories omitted from snapshots and skill changelogs.
var Transient = sync.OnceValue(func() map[string]bool {
	return map[string]bool{".venv": true, "venv": true, "env": true, ".env": true, "node_modules": true, "__pycache__": true,
		".pytest_cache": true, ".mypy_cache": true, ".ruff_cache": true, ".git": true}
})

// idPattern matches snapshot directory names (UTC timestamp with optional collision suffix).
var idPattern = lazyRegexp(`^\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}Z(-\d{2})?$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Sentinel errors for missing trees, missing snapshots, and missing skill folders.
var (
	ErrNoTree   = errors.New("No skills directory exists to snapshot.")
	ErrGone     = errors.New("Snapshot no longer exists.")
	ErrNoFolder = errors.New("Snapshot does not contain that skill folder.")
)

// Stranded is returned when a restore succeeds but excluded or transient paths could not be moved back from staging.
type Stranded struct {
	Dir   string
	Paths []string
}

func (s *Stranded) Error() string {
	return fmt.Sprintf("Restored skills, but could not move %s back from staging. A backup copy remains in %s.",
		strs.And(s.Paths), s.Dir)
}

// Snapshot describes an archived skills tree and its directory.
type Snapshot struct {
	ID      string    `json:"id"`
	Reason  string    `json:"reason"`
	Created time.Time `json:"created_at"`
	Archive string    `json:"archive"`
	Bytes   int64     `json:"archive_bytes"`
	// Number of SKILL.md files in the archived tree.
	SkillFiles int `json:"skill_files"`
	// Curator run ID associated with this snapshot, or empty if created manually.
	Run string `json:"run,omitempty"`
	Dir string `json:"-"`
}

// Store manages snapshots under a root directory.
type Store struct {
	Dir string
}

// ID formats a snapshot directory name for the given timestamp.
func ID(at time.Time) string {
	return at.UTC().Format("2006-01-02T15-04-05") + "Z"
}

// Left reports whether a slash-separated relative path is excluded from snapshots.
func Left(rel string, dir bool) bool {
	parts := strings.Split(strings.Trim(rel, "/"), "/")
	folders := parts
	if !dir {
		folders = parts[:len(parts)-1]
	}
	return slices.ContainsFunc(parts, func(p string) bool { return excluded()[p] }) ||
		slices.ContainsFunc(folders, func(p string) bool { return Transient()[p] })
}

// entry represents a directory, regular file, or symlink in a tree or snapshot.
type entry struct {
	dir  bool
	mode fs.FileMode
	data []byte
	link string
}

// file reports whether the entry is a regular file.
func (e entry) file() bool { return !e.dir && e.link == "" }

// read collects directories, regular files, and unfollowed symlinks from tree keyed by slash-separated path.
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

// TreeFiles returns regular file contents from tree keyed by slash-separated relative path.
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

// Take archives tree and writes its manifest, removing any partial snapshot directory on failure.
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
	// The manifest vouches for the archive, so the archive and its folder are on the disk before the manifest is written. A crash before
	// then leaves a folder without a manifest, which listing skips.
	if err == nil {
		err = fsx.Durable(context.Background(), s.Dir, []string{filepath.Join(dest, Archive)})
	}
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

// pack writes entries to a gzip-compressed tar archive sorted by path.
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

// unpack reads entries from a snapshot archive, rejecting unsafe, excluded, or symlink-nested paths.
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
			return nil, fmt.Errorf("Snapshot %s contains invalid path %s and was not restored.", snap.ID, header.Name)
		}
		switch header.Typeflag {
		case tar.TypeDir:
			out[rel] = entry{dir: true, mode: 0o755}
		case tar.TypeSymlink:
			if header.Linkname == "" {
				return nil, fmt.Errorf("Snapshot %s contains symlink %s with an empty target and was not restored.", snap.ID, header.Name)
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
				return nil, fmt.Errorf("Snapshot %s contains %s beneath symlink %s and was not restored.", snap.ID, rel, dir)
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

// Files returns regular file contents from snap keyed by slash-separated relative path.
func Files(snap Snapshot) (map[string][]byte, error) {
	entries, err := unpack(snap)
	if err != nil {
		return nil, err
	}
	return files(entries), nil
}

// PackageFiles streams snap's archive and returns the regular files whose slash-separated path equals a prefix or sits under one,
// keyed by that path. Unsafe member names (absolute, traversing, backslashed) are skipped one by one, and only matching members are
// read into memory.
func PackageFiles(snap Snapshot, prefixes []string) (map[string][]byte, error) {
	out := map[string][]byte{}
	if len(prefixes) == 0 {
		return out, nil
	}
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
	for {
		header, err := r.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		name := strings.TrimPrefix(header.Name, "./")
		if header.Typeflag != tar.TypeReg || name == "" || strings.Contains(name, `\`) || !filepath.IsLocal(filepath.FromSlash(name)) {
			continue
		}
		if !slices.ContainsFunc(prefixes, func(prefix string) bool { return name == prefix || strings.HasPrefix(name, prefix+"/") }) {
			continue
		}
		data, err := io.ReadAll(r)
		if err != nil {
			return nil, err
		}
		out[name] = data
	}
}

// Get loads a complete snapshot by ID, returning ErrGone if missing or invalid.
func (s Store) Get(id string) (Snapshot, error) {
	if !idPattern().MatchString(id) {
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

// List returns all valid snapshots sorted newest first.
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

// Strays returns full paths of stranded unrestored backups and incomplete snapshot directories.
func (s Store) Strays() (unrestored, broken []string, err error) {
	entries, err := os.ReadDir(s.Dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	ids := idPattern()
	for _, e := range entries {
		switch {
		case strings.HasPrefix(e.Name(), unrestoredPrefix):
			unrestored = append(unrestored, filepath.Join(s.Dir, e.Name()))
		case ids.MatchString(e.Name()):
			if _, err := s.Get(e.Name()); err != nil {
				broken = append(broken, filepath.Join(s.Dir, e.Name()))
			}
		}
	}
	return unrestored, broken, nil
}

// Remove deletes the snapshot with the given ID.
func (s Store) Remove(id string) error {
	if _, err := s.Get(id); err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join(s.Dir, id))
}

// Prune deletes snapshots beyond keep or older than age while preserving the newest and protected IDs,
// and removes leftover staging directories. Returns removed IDs oldest first.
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

// Change describes a file difference between two snapshots or trees.
type Change struct {
	Path string
	// Kind is Added, Removed, or Changed.
	Kind string
	// Unified diff for text files, or empty for binary files.
	Diff string
}

// File change kinds.
const (
	Added   = "added"
	Removed = "removed"
	Changed = "changed"
)

// Compare returns sorted file differences from before to after.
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

// strand renames staging to an unrestored backup directory so pruning does not remove it.
func (s Store) strand(staging, id string) (string, error) {
	kept := filepath.Join(s.Dir, unrestoredPrefix+id+"-"+strs.Random(3))
	if err := os.Rename(staging, kept); err != nil {
		return staging, err
	}
	return kept, nil
}

// Restore replaces the skills tree or a single skill folder from snap, staging replaced entries for rollback
// and preserving excluded or transient directories. Returns *Stranded if replaced excluded entries remain in staging.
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
		// Remove a folder absent from the snapshot if it exists in tree (for example, a newly added skill).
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
	// Collect the target skill folder or all non-excluded top-level tree entries to replace.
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
		skipped := excluded()
		for _, e := range top {
			if !skipped[e.Name()] {
				replaced = append(replaced, e.Name())
			}
		}
	}
	// Track staged entries and written top-level targets for rollback on failure.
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
	// Roll back partial writes and restore staged entries, preserving staging if rollback fails.
	fail := func(cause error) error {
		for written := range wrote {
			os.RemoveAll(filepath.Join(tree, filepath.FromSlash(written)))
		}
		if err := putBack(); err != nil {
			kept, renamed := s.strand(staging, snap.ID)
			if renamed != nil {
				return fmt.Errorf("Snapshot restore failed (%v) and rollback of replaced skills also failed (%v). "+
					"Replaced files are in %s, which the next snapshot prune will delete unless moved.", cause, err, kept)
			}
			return fmt.Errorf("Snapshot restore failed (%v) and rollback of replaced skills also failed (%v). Replaced files are preserved in %s.",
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
	// Create directories and regular files before symlinks so writes never traverse a symlink.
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
	// The restored entries reach the disk as one batch before the replaced ones in staging are carried back or removed, so a crash never
	// loses both, and each restored file is whole or still missing, never empty or cut.
	b := fsx.NewBatch(tree)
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
				b.Drop("")
				return fail(err)
			}
			b.Add(target)
		case e.link != "":
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				b.Drop("")
				return fail(err)
			}
			if err := os.Symlink(e.link, target); err != nil {
				b.Drop("")
				return fail(err)
			}
			b.Add(target)
		default:
			if err := b.Write(target, e.data, e.mode); err != nil {
				b.Drop("")
				return fail(err)
			}
		}
	}
	if err := b.Commit(context.Background()); err != nil {
		return fail(err)
	}
	if stranded := carry(staging, tree); len(stranded) > 0 {
		kept, err := s.strand(staging, snap.ID)
		if err != nil {
			kept += " (move it before the next snapshot prune removes it)"
		}
		return &Stranded{Dir: kept, Paths: stranded}
	}
	return os.RemoveAll(staging)
}

// carry moves excluded and transient entries from staging back into tree where their parent directory exists,
// returning sorted relative paths that failed to move.
func carry(staging, tree string) []string {
	var failed []string
	var walk func(dir string)
	walk = func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		skipped := excluded()
		fleeting := Transient()
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			if !skipped[e.Name()] && !(e.IsDir() && fleeting[e.Name()]) {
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

// folders reports whether every path segment below tree is a real directory (not a symlink).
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
