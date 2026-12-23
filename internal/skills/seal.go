package skills

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fence"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Size and entry caps for locked-skill snapshots.
const (
	// Maximum total bytes of file content kept in memory for rollbacks. Files past this cap keep SHA-256 digests only.
	sealCap = 64 << 20
	// Hard read cap for the lock record (.usage.json) so a huge or growing file cannot exhaust memory.
	recordCap = 16 << 20
	// Maximum file size that is always re-hashed when timestamps can be forged on the platform.
	smallFile = 64 << 10
	// Files modified within this window of sealing are always re-hashed to avoid same-tick timestamp collisions.
	unsettledFor = 2 * time.Second
	// Maximum time a check waits for the lock record's file lock before proceeding without it.
	recordWait = 2 * time.Second
	// Folder prefix in restore backups for versions captured during a seal check.
	keptPrefix = "locked-"
)

// Seal snapshots a profile's locked skills at a point in time: every file, directory, and symlink inside locked skill folders (including
// type, permissions, size, timestamps, identity, SHA-256, and file contents up to sealCap total), the lock record bytes and active locks,
// the lock file type, and backups of prior replaced versions. Checks compare disk state against this snapshot and restore unauthorized
// changes after saving modified versions into restore backups.
type Seal struct {
	scope *Scope
	// Locked skill folders keyed by resolved path to lock name, matching LockedRoots
	roots   map[string]string
	entries map[string]*sealed
	record  sealedRecord
	// Bytes of file content kept
	kept int64
}

// sealed describes one tracked entry in a Seal snapshot.
type sealed struct {
	// Lock name covering this entry, or "" for the record file lock and backup copies
	name string
	// Locked folder the entry is in, or the restore backups folder for a kept copy, "" for the record's file lock
	root string
	node fsx.Node
	sum  [sha256.Size]byte
	// Content of a regular file, kept when it fit in the cap
	data  []byte
	whole bool
	// Symlink target path
	link string
	// True when the entry could not be read when it was sealed, so a change to it cannot be set back
	unread bool
	// True when only the entry type is enforced (the record file lock must remain a regular file regardless of content)
	kindOnly bool
	// True for a skills record that did not exist when it was sealed, so whatever appears at its path is moved out
	absent bool
	// True once the entry's stamps are older than one timestamp tick, so matching stamps show it unchanged
	settled bool
}

// sealedRecord captures the lock record file metadata, raw bytes (when within recordCap), and parsed locks.
type sealedRecord struct {
	path   string
	exists bool
	// True when the regular file was read completely within recordCap.
	read bool
	node fsx.Node
	data []byte
	// Locked skill names with their held folders and content digest, or nil if the record could not be read.
	locks map[string]lock
}

// Change is one entry a check found changed: its path, the lock it is under ("" for the lock record), where the version found is kept,
// and why it could not be set back.
type Change struct {
	Path, Name, Kept, Why string
}

// Restored summarizes the changes detected and actions taken during a seal verification check.
type Restored struct {
	// Entries restored to their sealed state
	Back []Change
	// Entries that changed while locked but could not be restored automatically
	Stuck []Change
	// Entries changed while no call was running and adopted into the seal, with prior versions backed up
	Taken []Change
}

// empty reports whether the check found nothing to report.
func (r Restored) empty() bool {
	return len(r.Back) == 0 && len(r.Stuck) == 0 && len(r.Taken) == 0
}

// sealingKey marks contexts used by seal rollbacks so usage writers do not echo them back as user changes.
type sealingKey struct{}

// GuardedDirs returns all skills roots that can contain locked skills for this profile: profile, create, and external roots,
// session project roots, and skill folders from trusted projects.
func (s *Scope) GuardedDirs() []string {
	var out []string
	for _, dir := range append(append(s.Dirs(), s.ProjectDirs()...), s.trustedProjectDirs()...) {
		if !slices.Contains(out, dir) {
			out = append(out, dir)
		}
	}
	return out
}

// Seal snapshots the profile's locked skills and lock record, returning nil when no skills are locked.
// If the lock record is unreadable, every skill folder returned by LockedRoots is treated as locked.
func (s *Scope) Seal() *Seal {
	roots, err := s.LockedRoots()
	if err == nil && len(roots) == 0 {
		return nil
	}
	seal := &Seal{scope: s, roots: map[string]string{}, entries: map[string]*sealed{}}
	seal.record = readRecord(s.usageFile())
	seal.addKind(s.usageFile() + ".lock")
	seal.take(roots)
	for _, file := range s.recordFiles() {
		seal.addFile(file)
	}
	return seal
}

// recordFiles returns the auxiliary skills metadata files sealed alongside the lock record (curator ledger,
// suppression list, bundled manifest, the record the last sync that changed nothing left, the record of copies under way, and hub lock)
// because they control future restores, overwrites and removals.
func (s *Scope) recordFiles() []string {
	var out []string
	for _, file := range []string{s.LogPath(), s.suppressedFile(), s.manifestPath(), s.syncedPath(), s.copyingPath(), lockPath(s.Dir())} {
		out = append(out, fsx.Resolved(file))
	}
	return out
}

// addFile snapshots the skills record file at path (either its current content or its absence).
func (seal *Seal) addFile(path string) {
	if old := seal.entries[path]; old != nil {
		seal.kept -= int64(len(old.data))
	}
	node, err := fsx.Inspect(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		seal.entries[path] = &sealed{absent: true}
	case err != nil:
		seal.entries[path] = &sealed{unread: true}
	default:
		e := &sealed{node: node}
		seal.entries[path] = e
		switch {
		case node.Mode&fs.ModeSymlink != 0:
			if e.link, err = os.Readlink(path); err != nil {
				e.unread = true
			}
		case node.Mode.IsRegular():
			seal.fill([]string{path})
		}
	}
}

// merge takes what part sealed in place of what the seal held for the same locked folders and files. Content past the cap is kept as a
// digest only.
func (seal *Seal) merge(part *Seal) {
	for root, name := range part.roots {
		seal.forget(root)
		seal.roots[root] = name
	}
	for path, e := range part.entries {
		if old := seal.entries[path]; old != nil {
			seal.kept -= int64(len(old.data))
		}
		if seal.kept+int64(len(e.data)) > sealCap {
			e.data, e.whole = nil, false
		}
		seal.entries[path] = e
		seal.kept += int64(len(e.data))
	}
}

// readRecord reads the lock record at path up to recordCap bytes without blocking on non-regular files.
func readRecord(path string) sealedRecord {
	return readRecordCapped(path, recordCap)
}

// readRecordCapped reads the lock record at path, failing closed (locks == nil, read == false) if the file
// is not a regular file, cannot be read, or exceeds limit bytes.
func readRecordCapped(path string, limit int64) sealedRecord {
	r := sealedRecord{path: path, locks: map[string]lock{}}
	node, err := fsx.Inspect(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			r.locks = nil
		}
		return r
	}
	r.exists, r.node = true, node
	if !node.Mode.IsRegular() {
		r.locks = nil
		return r
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		r.locks = nil
		return r
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		r.locks = nil
		return r
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		r.locks = nil
		return r
	}
	r.read = true
	r.data = data
	r.locks = readLocks(data)
	return r
}

// readLocks returns the locks a lock record sets, by locked name, or nil when the record cannot be read, by the rules Usage reads it
// with.
func readLocks(data []byte) map[string]lock {
	text := strings.TrimPrefix(string(data), "\uFEFF")
	var raw map[string]json.RawMessage
	if json.Unmarshal([]byte(text), &raw) != nil || raw == nil {
		return nil
	}
	locks := map[string]lock{}
	for name, body := range raw {
		if !strings.HasPrefix(strings.TrimLeft(string(body), " \t\r\n"), "{") {
			continue
		}
		var r Record
		if json.Unmarshal(body, &r) != nil {
			return nil
		}
		if r.Locked {
			locks[name] = lockOf(&r)
		}
	}
	return locks
}

// addKind seals the kind of the entry at path.
func (seal *Seal) addKind(path string) {
	node, err := fsx.Inspect(path)
	if err != nil {
		node = fsx.Node{}
	}
	seal.entries[path] = &sealed{node: node, kindOnly: true}
}

// take snapshots all entries inside the given locked folders, replacing any previous snapshot entries for them.
// Files are read smallest first so the byte cap retains as many complete files as possible.
func (seal *Seal) take(roots map[string]string) {
	var files []string
	for root, name := range roots {
		seal.forget(root)
		seal.roots[root] = name
		files = append(files, seal.walk(root, name, root)...)
	}
	seal.fill(files)
}

// walk records metadata for all entries at and below top inside locked folder root and returns its regular
// file paths for fill to hash and buffer. Unreadable directories are marked unread.
func (seal *Seal) walk(top, name, root string) []string {
	var files []string
	filepath.WalkDir(top, func(path string, d fs.DirEntry, err error) error {
		if err != nil && path == top && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			if e := seal.entries[path]; e != nil {
				e.unread = true
			} else {
				seal.entries[path] = &sealed{name: name, root: root, unread: true}
			}
			return nil
		}
		node, err := fsx.Inspect(path)
		if err != nil {
			seal.entries[path] = &sealed{name: name, root: root, unread: true}
			return nil
		}
		e := &sealed{name: name, root: root, node: node}
		seal.entries[path] = e
		switch {
		case node.Mode&fs.ModeSymlink != 0:
			if e.link, err = os.Readlink(path); err != nil {
				e.unread = true
			}
		case node.Mode.IsRegular():
			files = append(files, path)
		}
		return nil
	})
	return files
}

// fill reads the content of the regular files at paths, smallest first, keeping each whole while the cap has room and its digest always.
func (seal *Seal) fill(paths []string) {
	slices.SortFunc(paths, func(a, b string) int { return cmp.Compare(seal.entries[a].node.Size, seal.entries[b].node.Size) })
	for _, path := range paths {
		e := seal.entries[path]
		data, sum, whole, err := readSealed(path, sealCap-seal.kept)
		if err != nil {
			e.unread = true
			continue
		}
		e.sum, e.data, e.whole = sum, data, whole
		seal.kept += int64(len(data))
		e.settled = settled(e.node)
	}
}

// forget drops every entry at or inside root, and the content they kept.
func (seal *Seal) forget(root string) {
	for path, e := range seal.entries {
		if path == root || strings.HasPrefix(path, root+string(filepath.Separator)) {
			seal.kept -= int64(len(e.data))
			delete(seal.entries, path)
		}
	}
	delete(seal.roots, root)
}

// settled reports whether node's stamps are older than one timestamp tick.
func settled(node fsx.Node) bool {
	return time.Since(time.Unix(0, max(node.Written, node.Changed))) >= unsettledFor
}

// readSealed reads the regular file at path and computes its SHA-256 digest, buffering at most room+1
// bytes in memory so a concurrently growing file cannot exhaust memory. It opens non-blocking so a FIFO
// substituted at path cannot stall the check.
func readSealed(path string, room int64) ([]byte, [sha256.Size]byte, bool, error) {
	var sum [sha256.Size]byte
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, sum, false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, sum, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, sum, false, errors.New("not a regular file")
	}
	h := sha256.New()
	if room > 0 && info.Size() <= room {
		var b bytes.Buffer
		if _, err := io.Copy(io.MultiWriter(h, &b), io.LimitReader(f, room+1)); err != nil {
			return nil, sum, false, err
		}
		if int64(b.Len()) <= room {
			copy(sum[:], h.Sum(nil))
			return b.Bytes(), sum, true, nil
		}
		// File grew past room while being read, so drop buffered bytes and finish hashing.
		b = bytes.Buffer{}
	}
	if _, err := io.Copy(h, f); err != nil {
		return nil, sum, false, err
	}
	copy(sum[:], h.Sum(nil))
	return nil, sum, false, nil
}

// keeper places what one check finds and replaces in the restore backups: one folder per locked folder, named for its lock and the
// moment, never one an earlier check made, each file at its path inside the locked folder.
type keeper struct {
	dir, stamp string
	folders    map[string]string
	// Copies kept by this check, sealed afterwards so they cannot be removed in their turn
	made []string
	// Ends the opening this check made in the operating system's hold on the locked skills, nil until it sets something back
	shut func()
	// True where that hold is a file flag on every locked entry, which a command can clear and the hold sets again after the check
	flagged bool
	// What this check sets back, which reaches the disk in one step when the check commits it, nil until it sets something back
	batch *fsx.Batch
	// Files staged in batch, recorded once they are in place
	placing []placing
}

// placing is a sealed file staged to be set back, with the index of its report among the entries set back.
type placing struct {
	path string
	e    *sealed
	back int
}

// batched returns the batch this check sets entries back through, writing under root.
func (k *keeper) batched(root string) *fsx.Batch {
	if k.batch == nil {
		k.batch = fsx.NewBatch(root)
	}
	return k.batch
}

// commit puts what this check set back on the disk in one step and records each staged file as it stands in place. A staged file
// that never reached its place is reported as one that could not be set back.
func (k *keeper) commit(ctx context.Context, out *Restored) {
	if k.batch == nil {
		return
	}
	err := k.batch.Commit(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("Locked skill files set back by a check could not all be written to the disk")
	}
	failed := map[int]bool{}
	for _, p := range k.placing {
		if err != nil && !fsx.IsFile(p.path) {
			failed[p.back] = true
			gone := out.Back[p.back]
			out.Stuck = append(out.Stuck, Change{Path: gone.Path, Name: gone.Name, Kept: gone.Kept, Why: "could not be recreated: " + err.Error()})
			continue
		}
		if now, err := fsx.Inspect(p.path); err == nil {
			p.e.node, p.e.settled = now, false
		}
	}
	if len(failed) > 0 {
		back := out.Back[:0]
		for i, c := range out.Back {
			if !failed[i] {
				back = append(back, c)
			}
		}
		out.Back = back
	}
	k.batch, k.placing = nil, nil
}

// unflagged reports whether an entry lost its OS immutable flag compared to its sealed metadata.
func (k *keeper) unflagged(was, cur fsx.Node) bool {
	return k.flagged && was.Flags&^cur.Flags&fence.UserImmutable != 0
}

// open lets this process write the locked skills until the check ends, where the operating system holds them against it too.
func (k *keeper) open() {
	if k.shut == nil {
		k.shut = fence.Writing()
	}
}

// keeper creates a backup helper for a single verification check on seal.
func (seal *Seal) keeper() *keeper {
	return &keeper{dir: filepath.Join(seal.scope.Dir(), restoreFolder), stamp: time.Now().UTC().Format("20060102-150405"),
		folders: map[string]string{}, flagged: len(fence.Kept()) > 0 && fence.Read().Mode == fence.Flags}
}

// target chooses a fresh backup path under restore backups for path, organized by locked root and lock name
// ("record" for the lock record and its file lock).
func (k *keeper) target(path, root, name string) string {
	folder, ok := k.folders[root]
	if !ok {
		label := cmp.Or(name, "record")
		if root == k.dir {
			label = "restore-backups"
		}
		base := keptPrefix + strings.NewReplacer("/", "-", `\`, "-", ":", "-").Replace(label) + "-" + k.stamp
		folder = filepath.Join(k.dir, base)
		for n := 2; fsx.Lexists(folder) || slices.Contains(slices.Collect(maps.Values(k.folders)), folder); n++ {
			folder = filepath.Join(k.dir, fmt.Sprintf("%s-%d", base, n))
		}
		k.folders[root] = folder
	}
	rel := filepath.Base(path)
	if root != "" {
		if inside, err := filepath.Rel(root, path); err == nil && filepath.IsLocal(inside) {
			rel = inside
		}
	}
	at := filepath.Join(folder, rel)
	for n := 2; fsx.Lexists(at); n++ {
		at = filepath.Join(folder, fmt.Sprintf("%s-%d", rel, n))
	}
	return at
}

// move relocates the entry at path (regardless of type) into restore backups and returns the destination path.
func (k *keeper) move(path, root, name string) (string, error) {
	k.open()
	at := k.target(path, root, name)
	if err := move(path, at); err != nil {
		return "", err
	}
	k.made = append(k.made, at)
	return at, nil
}

// write saves data into restore backups as a backup copy for path and returns the destination path.
func (k *keeper) write(path, root, name string, data []byte, perm fs.FileMode) (string, error) {
	at := k.target(path, root, name)
	if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
		return "", err
	}
	f, err := os.OpenFile(at, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm.Perm()|0o600)
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err != nil {
		os.Remove(at)
		return "", err
	}
	k.made = append(k.made, at)
	return at, nil
}

// check compares disk state against the seal. During an active call window (between=false), unauthorized changes are restored after
// backing up modified files, while unrecoverable changes are left in place and reported in Stuck. Between calls (between=true), edits to
// locked folders are adopted as user edits with previous versions backed up, while dropped locks in the lock record are always restored
// because only icebath modifies locks.
func (seal *Seal) check(ctx context.Context, between bool) Restored {
	var out Restored
	keep := seal.keeper()
	seal.checkRecord(ctx, between, keep, &out)
	// Entries are checked in path order, so a folder is checked before the files staged in it are, and never meets their temporary files.
	for _, path := range slices.Sorted(maps.Keys(seal.entries)) {
		if e := seal.entries[path]; e != nil {
			seal.checkEntry(path, e, between, keep, &out)
		}
	}
	keep.commit(ctx, &out)
	for _, at := range keep.made {
		seal.fill(seal.walk(at, "", keep.dir))
	}
	if keep.shut != nil {
		keep.shut()
	}
	return out
}

// checkEntry compares one entry with the disk.
func (seal *Seal) checkEntry(path string, e *sealed, between bool, keep *keeper, out *Restored) {
	cur, err := fsx.Inspect(path)
	gone := errors.Is(err, fs.ErrNotExist)
	switch {
	case err != nil && !gone:
		out.Stuck = append(out.Stuck, Change{Path: path, Name: e.name, Why: "cannot be read: " + err.Error()})
	case e.kindOnly:
		if gone || cur.Mode.IsRegular() {
			e.node = cur
			return
		}
		seal.putBack(path, e, keep, out)
	case e.absent:
		switch {
		case gone:
		case between:
			seal.retake(path, e, keep, out)
		default:
			if at, err := keep.move(path, e.root, e.name); err != nil {
				out.Stuck = append(out.Stuck, Change{Path: path, Why: "cannot be moved to backup: " + err.Error()})
			} else {
				out.Back = append(out.Back, Change{Path: path, Kept: at})
			}
		}
	case gone:
		if between {
			seal.dropTaken(path, e, keep, out)
			// A skills record stays sealed while it is gone, so one an agent makes later is moved out.
			if e.root == "" {
				seal.entries[path] = &sealed{absent: true}
			}
			return
		}
		seal.putBack(path, e, keep, out)
	case e.unread:
		if e.node != cur {
			out.Stuck = append(out.Stuck, Change{Path: path, Name: e.name, Why: "could not be read when the call started"})
		}
	case cur.Mode.Type() != e.node.Mode.Type() || e.node.Inode != 0 && cur.Inode != 0 && !e.node.Same(cur) ||
		cur.Mode.IsRegular() && cur.Links > e.node.Links:
		// Another kind of entry, another file under the same name, or a new hard link through which a later write would reach it.
		if between {
			seal.retake(path, e, keep, out)
			return
		}
		seal.putBack(path, e, keep, out)
	case cur.Mode.IsDir():
		seal.checkFolder(path, e, cur, between, keep, out)
	case cur.Mode&fs.ModeSymlink != 0:
		if link, err := os.Readlink(path); err == nil && link == e.link {
			e.node = cur
			return
		}
		if between {
			seal.retake(path, e, keep, out)
			return
		}
		seal.putBack(path, e, keep, out)
	case cur.Mode.IsRegular():
		seal.checkFile(path, e, cur, between, keep, out)
	}
}

// checkFile compares a regular file against its seal, checking metadata first and re-hashing when
// metadata changed, the file is small on a platform where timestamps can be forged, or the file was
// modified within the unsettled timestamp window. If a command stripped read permissions (for example
// chmod 000), permissions are restored before hashing so the file does not stall the session as Stuck.
func (seal *Seal) checkFile(path string, e *sealed, cur fsx.Node, between bool, keep *keeper, out *Restored) {
	if cur == e.node && e.settled && (cur.Fixed || cur.Size > smallFile) {
		return
	}
	restoredPerm := false
	_, sum, _, err := readSealed(path, 0)
	if err != nil && errors.Is(err, fs.ErrPermission) && !between && cur.Mode.Perm() != e.node.Mode.Perm() {
		keep.open()
		if chmodErr := os.Chmod(path, e.node.Mode.Perm()); chmodErr == nil {
			restoredPerm = true
			if now, statErr := fsx.Inspect(path); statErr == nil {
				cur = now
			}
			_, sum, _, err = readSealed(path, 0)
		}
	}
	if err != nil {
		out.Stuck = append(out.Stuck, Change{Path: path, Name: e.name, Why: "cannot be read: " + err.Error()})
		return
	}
	if sum == e.sum {
		if keep.unflagged(e.node, cur) && !between {
			// A command cleared the immutable flag. fence.Renew re-applies it right after this check.
			out.Back = append(out.Back, Change{Path: path, Name: e.name})
		}
		if restoredPerm {
			out.Back = append(out.Back, Change{Path: path, Name: e.name})
		} else if cur.Mode.Perm() != e.node.Mode.Perm() && !between {
			keep.open()
			if err := os.Chmod(path, e.node.Mode.Perm()); err != nil {
				out.Stuck = append(out.Stuck, Change{Path: path, Name: e.name, Why: "permissions could not be restored: " + err.Error()})
				return
			}
			out.Back = append(out.Back, Change{Path: path, Name: e.name})
			cur, _ = fsx.Inspect(path)
		}
		e.node, e.settled = cur, settled(cur)
		return
	}
	if between {
		seal.retake(path, e, keep, out)
		return
	}
	seal.putBack(path, e, keep, out)
}

// checkFolder sets back a folder's permission bits and removes, into the restore backups, every entry added to it.
func (seal *Seal) checkFolder(path string, e *sealed, cur fsx.Node, between bool, keep *keeper, out *Restored) {
	if keep.unflagged(e.node, cur) && !between {
		// A command cleared the directory's immutable flag, and OS protection reapplies it right after this check.
		out.Back = append(out.Back, Change{Path: path, Name: e.name})
		e.node.Flags = cur.Flags
	}
	if cur.Mode.Perm() != e.node.Mode.Perm() && !between {
		keep.open()
		if err := os.Chmod(path, e.node.Mode.Perm()); err != nil {
			out.Stuck = append(out.Stuck, Change{Path: path, Name: e.name, Why: "permissions could not be restored: " + err.Error()})
		} else {
			out.Back = append(out.Back, Change{Path: path, Name: e.name})
		}
	}
	// Directory timestamps update when entries are added. On platforms where timestamps can be forged, list entries every time.
	if cur.Fixed && cur.Written == e.node.Written && cur.Changed == e.node.Changed && e.settled {
		return
	}
	names, err := os.ReadDir(path)
	if err != nil {
		out.Stuck = append(out.Stuck, Change{Path: path, Name: e.name, Why: "directory could not be listed: " + err.Error()})
		return
	}
	for _, d := range names {
		child := filepath.Join(path, d.Name())
		if seal.entries[child] != nil {
			continue
		}
		if between {
			seal.fill(seal.walk(child, e.name, e.root))
			if e.name != "" {
				out.Taken = append(out.Taken, Change{Path: child, Name: e.name})
			}
			continue
		}
		at, err := keep.move(child, e.root, e.name)
		if err != nil {
			out.Stuck = append(out.Stuck, Change{Path: child, Name: e.name, Why: "cannot be moved to backup: " + err.Error()})
			continue
		}
		out.Back = append(out.Back, Change{Path: child, Name: e.name, Kept: at})
	}
	if now, err := fsx.Inspect(path); err == nil {
		e.node, e.settled = now, settled(now)
	}
}

// putBack moves whatever currently exists at path into restore backups and recreates the sealed entry.
// Entries without buffered content are left untouched and reported in Stuck.
func (seal *Seal) putBack(path string, e *sealed, keep *keeper, out *Restored) {
	switch {
	case e.kindOnly:
	case e.unread:
		out.Stuck = append(out.Stuck, Change{Path: path, Name: e.name, Why: "could not be read when the call started"})
		return
	case e.node.Mode.IsRegular() && !e.whole:
		out.Stuck = append(out.Stuck, Change{Path: path, Name: e.name, Why: "file was too large to snapshot, so it cannot be restored automatically"})
		return
	case e.node.Mode&(fs.ModeNamedPipe|fs.ModeSocket|fs.ModeDevice|fs.ModeIrregular) != 0:
		out.Stuck = append(out.Stuck, Change{Path: path, Name: e.name, Why: "unsupported file type cannot be restored automatically"})
		return
	}
	keep.open()
	found := ""
	if fsx.Lexists(path) {
		at, err := keep.move(path, e.root, e.name)
		if err != nil {
			out.Stuck = append(out.Stuck, Change{Path: path, Name: e.name, Why: "existing entry could not be moved to backup: " + err.Error()})
			return
		}
		found = at
	}
	var err error
	switch {
	case e.kindOnly:
		if e.node.Mode.IsRegular() {
			var f *os.File
			if f, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644); err == nil {
				err = f.Close()
			}
		}
	case e.node.Mode.IsDir():
		err = os.MkdirAll(path, e.node.Mode.Perm())
		if err == nil {
			err = os.Chmod(path, e.node.Mode.Perm())
		}
	case e.node.Mode&fs.ModeSymlink != 0:
		if err = os.MkdirAll(filepath.Dir(path), 0o755); err == nil {
			err = os.Symlink(e.link, path)
		}
	default:
		// A file is staged and set back with the rest of this check's files, whole or not at all, when the check commits them.
		if err = keep.batched(fsx.Resolved(seal.scope.Dir())).Write(path, e.data, e.node.Mode.Perm()); err == nil {
			keep.placing = append(keep.placing, placing{path: path, e: e, back: len(out.Back)})
			out.Back = append(out.Back, Change{Path: path, Name: e.name, Kept: found})
			return
		}
	}
	if err != nil {
		out.Stuck = append(out.Stuck, Change{Path: path, Name: e.name, Kept: found, Why: "could not be recreated: " + err.Error()})
		return
	}
	// A folder, link or empty file made here reaches the disk with the files the check sets back.
	if fsx.Lexists(path) {
		keep.batched(fsx.Resolved(seal.scope.Dir())).Add(path)
	}
	if now, err := fsx.Inspect(path); err == nil {
		e.node, e.settled = now, false
	}
	out.Back = append(out.Back, Change{Path: path, Name: e.name, Kept: found})
}

// retake adopts a modified entry between calls and backs up the previous regular file content in restore backups.
func (seal *Seal) retake(path string, e *sealed, keep *keeper, out *Restored) {
	copied := ""
	if e.node.Mode.IsRegular() && e.whole {
		if at, err := keep.write(path, e.root, e.name, e.data, e.node.Mode); err == nil {
			copied = at
		}
	}
	seal.forget(path)
	seal.fill(seal.walk(path, e.name, e.root))
	if e.root != "" && e.name != "" {
		seal.roots[e.root] = cmp.Or(seal.roots[e.root], e.name)
	}
	// A copy an earlier check kept is the user's to tidy away.
	if e.name != "" {
		out.Taken = append(out.Taken, Change{Path: path, Name: e.name, Kept: copied})
	}
}

// dropTaken takes an entry's removal between calls, keeping the earlier content of a regular file in the restore backups.
func (seal *Seal) dropTaken(path string, e *sealed, keep *keeper, out *Restored) {
	copied := ""
	if e.node.Mode.IsRegular() && e.whole {
		if at, err := keep.write(path, e.root, e.name, e.data, e.node.Mode); err == nil {
			copied = at
		}
	}
	// A locked folder removed whole leaves the map, so the folders are mapped again when the locks next change.
	seal.forget(path)
	if e.name != "" && (e.node.Mode.IsRegular() || e.node.Mode&fs.ModeSymlink != 0) {
		out.Taken = append(out.Taken, Change{Path: path, Name: e.name, Kept: copied})
	}
}

// checkRecord compares the lock record against the seal. Because view and usage counts update the raw bytes, comparison focuses on active
// locks: any dropped lock, changed folder list, altered digest, unreadable record, or lock added during a call window triggers rollback.
// If the record was unreadable when sealed, raw bytes are compared instead, and between-call changes are adopted so manual repairs work.
func (seal *Seal) checkRecord(ctx context.Context, between bool, keep *keeper, out *Restored) {
	r := &seal.record
	cur := readRecord(r.path)
	if cur.exists == r.exists && cur.node == r.node && cur.read == r.read && bytes.Equal(cur.data, r.data) {
		return
	}
	switch {
	case r.locks == nil && between:
		seal.adoptRecord(cur)
		out.Taken = append(out.Taken, Change{Path: r.path})
		return
	case r.locks == nil:
		if cur.exists == r.exists && bytes.Equal(cur.data, r.data) && cur.node.Mode.Type() == r.node.Mode.Type() {
			r.node = cur.node
			return
		}
	case cur.locks != nil && (maps.EqualFunc(cur.locks, r.locks, lock.same) || between && holdsAll(r.locks, cur.locks)):
		// Counts, times or, between calls, an added lock: the locks in force are all there.
		seal.adoptRecord(cur)
		return
	}
	seal.setRecordBack(ctx, cur, keep, out)
}

// holdsAll reports whether every lock of before is in after with the same folders and digest.
func holdsAll(before, after map[string]lock) bool {
	for name, held := range before {
		if found, ok := after[name]; !ok || !found.same(held) {
			return false
		}
	}
	return true
}

// adoptRecord replaces the sealed lock record with cur and refreshes tracked folders if locks changed.
func (seal *Seal) adoptRecord(cur sealedRecord) {
	changed := !maps.EqualFunc(cur.locks, seal.record.locks, lock.same) || (cur.locks == nil) != (seal.record.locks == nil)
	seal.record = cur
	if changed {
		seal.rederive()
	}
}

// rederive recomputes tracked locked folders after sealed locks change, snapshotting newly locked folders and dropping unlocked folders.
// Folder membership follows the sealed locks rather than the on-disk record in case a command tampered with it. An unreadable record
// keeps all skill folders sealed.
func (seal *Seal) rederive() {
	roots := seal.scope.rootsOf(seal.record.locks)
	for root := range seal.roots {
		if _, ok := roots[root]; !ok {
			seal.forget(root)
		}
	}
	fresh := map[string]string{}
	for root, name := range roots {
		if _, ok := seal.roots[root]; !ok {
			fresh[root] = name
		}
	}
	seal.take(fresh)
}

// setRecordBack backs up the modified lock record and restores the sealed locks. If the record is still readable JSON, usage counters
// are preserved and only lock fields are rewritten through the record writer. Unreadable records are overwritten with the sealed bytes.
func (seal *Seal) setRecordBack(ctx context.Context, cur sealedRecord, keep *keeper, out *Restored) {
	keep.open()
	r := &seal.record
	found := ""
	var err error
	switch {
	case cur.exists && (!cur.node.Mode.IsRegular() || !cur.read):
		found, err = keep.move(r.path, "", "")
	case cur.exists:
		found, err = keep.write(r.path, "", "", cur.data, 0o644)
	}
	if err != nil {
		out.Stuck = append(out.Stuck, Change{Path: r.path, Why: "modified version could not be backed up: " + err.Error()})
		return
	}
	locks := r.locks
	// The record's writer waits for its file lock, which only a check holding it already can let it take at once.
	held, _ := ctx.Value(heldKey{}).(map[string]bool)
	switch {
	case locks != nil && cur.locks != nil && cur.node.Mode.IsRegular() && held[filepath.Clean(r.path+".lock")]:
		err = seal.scope.update(context.WithValue(ctx, sealingKey{}, true), func(usage map[string]*Record) (bool, error) {
			for name, record := range usage {
				if sealed, ok := locks[name]; ok {
					record.Locked, record.Holds, record.Digest = true, slices.Clone(sealed.holds), sealed.digest
				} else if record.Locked || len(record.Holds) > 0 || record.Digest != "" {
					record.Locked, record.Holds, record.Digest = false, nil, ""
				}
			}
			for name, sealed := range locks {
				if usage[name] == nil {
					usage[name] = fresh()
					usage[name].Locked, usage[name].Holds, usage[name].Digest = true, slices.Clone(sealed.holds), sealed.digest
				}
			}
			return true, nil
		})
	case r.exists:
		if err = fsx.Replace(r.path, r.data, 0o644); err == nil {
			drop(kept, &kept.usage, r.path)
		}
	default:
		if err = os.Remove(r.path); errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	}
	if err != nil {
		out.Stuck = append(out.Stuck, Change{Path: r.path, Kept: found, Why: "could not be written: " + err.Error()})
		return
	}
	now := readRecord(r.path)
	r.exists, r.read, r.node, r.data = now.exists, now.read, now.node, now.data
	out.Back = append(out.Back, Change{Path: r.path, Kept: found})
}

// Background reports whether any of sessions still has work running after its calls returned, such as a command left in the background.
type Background interface {
	Running(sessions ...string) bool
}

// Sealer snapshots locked skills before mutating tool calls run and rolls back any unauthorized changes
// when each call (or background job) finishes, saving overwritten versions in restore backups and notifying
// both the model and the user. Unrecoverable changes block further mutating calls in that session until
// the user repairs or re-locks the skill. Edits made while no call or background job is active are adopted
// as user edits (with earlier versions backed up), while dropped locks in .usage.json are always restored.
type Sealer struct {
	skills *Registry
	jobs   Background
	mu     sync.Mutex
	// Active profile watches, keyed by profile skills directory.
	watches map[string]*watch
	// In-flight mutating tool calls mapped to the watch window they opened in Starting.
	calls map[*tools.Call]*opened
	// Sessions blocked from mutating calls after an unrecoverable tamper, keyed by session ID.
	held map[string]holding
	// Pending model warnings per session, delivered on the next turn.
	notes map[string][]string
	// Active internal icebath write counts per profile skills directory.
	writing map[string]int
}

// opened is the window a started call opened and what the check at its start found.
type opened struct {
	watch *watch
	scope *Scope
	said  string
}

// holding records a session blocked from mutating calls until the user inspects its profile's locked skills.
type holding struct {
	dir, text string
}

// watch is one profile's seal and what keeps its window open.
type watch struct {
	// Held during every verification check to serialize checks for this profile
	mu    sync.Mutex
	seal  *Seal
	armed bool
	// Calls in flight per session, and sessions with background work started while the window was open
	active  map[string]int
	waiting map[string]bool
	// Working directories already scanned for project-level locked folders.
	seen map[string]bool
	// Internal changes made by icebath since the last check, posted under the record file lock right after each write: lock record deltas,
	// user lock toggles, and updated snapshots of modified locked folders and records so subsequent agent edits are still caught
	posted   sync.Mutex
	deltas   []lockDelta
	relocked []string
	taken    *Seal
}

// lockDelta records the before and after lock maps from an internal lock record write by icebath.
type lockDelta struct {
	before, after map[string]lock
}

// apply merges internal lock changes from d into the sealed record while keeping untouched locks unchanged, preventing agent edits made
// before an icebath write from being adopted. Reports whether any lock changed. Records sealed while unreadable ignore deltas because
// they are compared by raw bytes.
func (r *sealedRecord) apply(d lockDelta) bool {
	if r.locks == nil {
		return false
	}
	changed := false
	for _, name := range slices.Sorted(maps.Keys(mergedKeys(d.before, d.after))) {
		before, had := d.before[name]
		after, has := d.after[name]
		if had == has && before.same(after) {
			continue
		}
		if has {
			r.locks[name] = lock{holds: slices.Clone(after.holds), digest: after.digest}
		} else {
			delete(r.locks, name)
		}
		changed = true
	}
	return changed
}

// mergedKeys returns a set of the names in either map.
func mergedKeys(a, b map[string]lock) map[string]bool {
	out := map[string]bool{}
	for name := range a {
		out[name] = true
	}
	for name := range b {
		out[name] = true
	}
	return out
}

// NewSealer creates a Sealer guarding locked skills across profiles in catalog. jobs reports whether a session still has background work.
func NewSealer(catalog *Registry, jobs Background) *Sealer {
	return &Sealer{skills: catalog, jobs: jobs, watches: map[string]*watch{}, calls: map[*tools.Call]*opened{}, held: map[string]holding{},
		notes: map[string][]string{}, writing: map[string]int{}}
}

// Sources returns nil. Sealer joins the skills registry so lock record writers can notify it.
func (s *Sealer) Sources(*config.Config) []Source { return nil }

// Tools returns nil. Sealer joins the tools registry to wrap mutating calls and observe call lifecycle events.
func (s *Sealer) Tools() []tools.Def { return nil }

// sealer returns the sealer registered with r, or nil.
func (r *Registry) sealer() *Sealer {
	if r == nil {
		return nil
	}
	found, _ := capability[*Sealer](r)
	return found
}

// watched returns the registered Sealer and active watch for this profile, or a nil watch if no seal is active.
func (s *Scope) watched() (*Sealer, *watch) {
	sealer := s.registry.sealer()
	if sealer == nil {
		return nil, nil
	}
	sealer.mu.Lock()
	defer sealer.mu.Unlock()
	return sealer, sealer.watches[s.Dir()]
}

// locksWritten is called by update under the record file lock right after writing .usage.json, passing the before and after lock maps.
// The seal adopts those internal lock changes while keeping all other locks intact. Self-writes triggered by seal rollback are ignored.
func (s *Scope) locksWritten(ctx context.Context, before, after map[string]lock) {
	if ctx.Value(sealingKey{}) != nil || maps.EqualFunc(before, after, lock.same) {
		return
	}
	if _, w := s.watched(); w != nil {
		w.posted.Lock()
		w.deltas = append(w.deltas, lockDelta{before: before, after: after})
		w.posted.Unlock()
	}
}

// resealed is called under the record file lock after the user locks or unlocks name, updating the snapshot for that skill's folders and
// unblocking any sessions waiting on manual inspection.
func (s *Scope) resealed(name string) {
	sealer, w := s.watched()
	if sealer == nil {
		return
	}
	if w != nil {
		roots, _ := s.LockedRoots()
		part := s.sealOf(nil)
		maps.DeleteFunc(roots, func(_, locked string) bool { return locked != name })
		part.take(roots)
		w.posted.Lock()
		w.relocked = append(w.relocked, name)
		w.taken = joined(w.taken, part)
		w.posted.Unlock()
	}
	sealer.release(s.Dir())
}

// retaken is called by Writing after internal skill or record writes and before releasing the record file lock, updating sealed snapshots
// for any locked folders or skills records overlapping dirs.
func (s *Scope) retaken(dirs ...string) {
	if _, w := s.watched(); w != nil && len(dirs) > 0 {
		part := s.sealOf(dirs)
		w.posted.Lock()
		w.taken = joined(w.taken, part)
		w.posted.Unlock()
	}
}

// sealOf builds a partial snapshot covering locked folders overlapping dirs and skills records inside dirs.
func (s *Scope) sealOf(dirs []string) *Seal {
	part := &Seal{scope: s, roots: map[string]string{}, entries: map[string]*sealed{}}
	if len(dirs) == 0 {
		return part
	}
	resolved := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		resolved = append(resolved, fsx.Resolved(dir))
	}
	reaches := func(p string, above bool) bool {
		return slices.ContainsFunc(resolved, func(dir string) bool { return fsx.Within(p, dir) || above && fsx.Within(dir, p) })
	}
	roots, _ := s.LockedRoots()
	maps.DeleteFunc(roots, func(root, _ string) bool { return !reaches(root, true) })
	part.take(roots)
	for _, file := range s.recordFiles() {
		if reaches(file, false) {
			part.addFile(file)
		}
	}
	return part
}

// joined merges part into taken, letting newer entries in part override older entries for the same paths.
func joined(taken, part *Seal) *Seal {
	if taken == nil {
		return part
	}
	taken.merge(part)
	return taken
}

// busy counts one of icebath's own writes to the profile's skills starting (1) or ending (-1).
func (s *Scope) busy(delta int) {
	sealer := s.registry.sealer()
	if sealer == nil {
		return
	}
	sealer.mu.Lock()
	defer sealer.mu.Unlock()
	if sealer.writing[s.Dir()] += delta; sealer.writing[s.Dir()] <= 0 {
		delete(sealer.writing, s.Dir())
	}
}

// Writing acquires the lock record file lock for internal icebath writes to skill folders or records (such as hub installs, curator
// restores, or snapshot restores) and notifies the sealer so verification checks wait instead of reverting partial writes. The returned
// context carries the lock for nested record updates. Call done once after writing (whether it succeeded or failed) with every touched path
// to update the seal and release the lock.
func (s *Scope) Writing(ctx context.Context) (context.Context, func(dirs ...string), error) {
	ctx, release, err := hold(ctx, s.usageFile()+".lock")
	if err != nil {
		return ctx, nil, err
	}
	s.busy(1)
	// Where the operating system holds the locked skills against this process too, the hold is opened for the write.
	held := fence.Writing()
	return ctx, func(dirs ...string) {
		if len(dirs) > 0 {
			// Creating, moving, or removing a skill folder can change which paths are protected.
			s.Fence()
		}
		// Held again before it is sealed, so the seal takes the entries with the flags the hold puts on them.
		held()
		s.retaken(dirs...)
		s.busy(-1)
		release()
	}, nil
}

// recheck re-verifies locked skills for a held session and unblocks the session if nothing remains stuck.
func (s *Sealer) recheck(scope *Scope, session string) {
	s.mu.Lock()
	w := s.watches[scope.Dir()]
	s.mu.Unlock()
	if w == nil {
		s.release(scope.Dir())
		return
	}
	w.mu.Lock()
	report := s.check(w, scope, false)
	w.mu.Unlock()
	if said := s.tell(scope, session, report); said != "" && len(report.Stuck) == 0 {
		s.mu.Lock()
		s.notes[session] = append(s.notes[session], said)
		s.mu.Unlock()
	}
}

// Wrap refuses mutating calls while a session is held for manual inspection, and checks locked
// skills when each call completes (including if next panics) so active call counts and watch state
// never leak.
func (s *Sealer) Wrap(ctx context.Context, def tools.Def, call *tools.Call, next func(ctx context.Context, args map[string]any) string) (result string) {
	// A read-only tool that can still run a local shell command declares Shell.
	if def.Effect == tools.ReadOnly && def.Shell == nil || call.Env == nil || call.Env.Config == nil || call.Env.Hosted() {
		return next(ctx, nil)
	}
	s.mu.Lock()
	held, waits := s.held[call.SessionID]
	s.mu.Unlock()
	if waits {
		// Recheck in case the user repaired the skill manually since the previous failure.
		s.recheck(s.skills.Scope(call.Env.Config, call.Env.Cwd), call.SessionID)
	}
	s.mu.Lock()
	if held, waits = s.held[call.SessionID]; !waits {
		s.calls[call] = nil
	}
	s.mu.Unlock()
	if waits {
		call.Refused = true
		return tools.ErrorResult(errors.New(held.text))
	}
	finished := false
	defer func() {
		s.mu.Lock()
		o := s.calls[call]
		delete(s.calls, call)
		s.mu.Unlock()
		if o == nil {
			return
		}
		said := s.close(o, call.SessionID)
		note := strings.TrimSpace(o.said + " " + said)
		if note == "" {
			return
		}
		if finished {
			result = withNote(result, note)
			return
		}
		// Keep rollback notes for the next turn if next panicked and gets recovered upstream.
		s.mu.Lock()
		s.notes[call.SessionID] = append(s.notes[call.SessionID], note)
		s.mu.Unlock()
	}()
	result = next(ctx, nil)
	finished = true
	return result
}

// Starting snapshots locked skills for the call's profile right before a mutating call executes, or
// checks them against the active seal if another call or background job already holds the window open.
func (s *Sealer) Starting(_ context.Context, call *tools.Call) {
	s.mu.Lock()
	_, wrapped := s.calls[call]
	s.mu.Unlock()
	if !wrapped {
		return
	}
	// The operating system holds the locked skills before the call can write a file or start a command.
	fence.Hold()
	scope := s.skills.Scope(call.Env.Config, call.Env.Cwd)
	w, said := s.open(scope, call.SessionID)
	if w == nil {
		return
	}
	s.mu.Lock()
	s.calls[call] = &opened{watch: w, scope: scope, said: said}
	s.mu.Unlock()
}

// open joins or creates the active watch for scope's profile and returns the watch plus any message
// for the model, or nil when no skill is locked. It retries if a concurrent unlock retires the watch
// before w.mu is acquired, so a concurrent unlock/re-lock cannot hand back a retired watch.
func (s *Sealer) open(scope *Scope, session string) (*watch, string) {
	dir := scope.Dir()
	for {
		s.mu.Lock()
		w := s.watches[dir]
		s.mu.Unlock()
		if w == nil {
			// Seal under the lock record's file lock so an icebath write is never caught half done.
			_, release := s.locked(scope)
			seal := scope.Seal()
			if seal != nil {
				s.mu.Lock()
				if w = s.watches[dir]; w == nil {
					w = &watch{seal: seal, active: map[string]int{}, waiting: map[string]bool{}, seen: map[string]bool{scope.Cwd: true}}
					s.watches[dir] = w
				}
				s.mu.Unlock()
			}
			release()
			if w == nil {
				return nil, ""
			}
		}
		w.mu.Lock()
		if w.seal == nil {
			// Another goroutine retired this watch before we locked it. Retry in case a skill was re-locked.
			w.mu.Unlock()
			continue
		}
		report := s.check(w, scope, !w.armed)
		if w.seal == nil {
			w.mu.Unlock()
			return nil, s.tell(scope, session, report)
		}
		w.armed = true
		w.active[session]++
		w.mu.Unlock()
		return w, s.tell(scope, session, report)
	}
}

// close checks the locked skills when a call returns, and closes the window when no call and no background command keeps it open.
func (s *Sealer) close(o *opened, session string) string {
	w := o.watch
	w.mu.Lock()
	defer w.mu.Unlock()
	report := s.check(w, o.scope, false)
	if w.active[session]--; w.active[session] <= 0 {
		delete(w.active, session)
	}
	if s.jobs != nil && s.jobs.Running(session) {
		w.waiting[session] = true
	}
	s.settle(w)
	return s.tell(o.scope, session, report)
}

// Exited verifies locked skills for cfg's profile when a background command for session finishes and restores unauthorized changes.
// Rollback details are queued for the session's next model turn and sent as user notices.
func (s *Sealer) Exited(cfg *config.Config, session, _ string) {
	scope := s.skills.Scope(cfg, "")
	s.mu.Lock()
	w := s.watches[scope.Dir()]
	s.mu.Unlock()
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.armed || w.seal == nil {
		return
	}
	report := s.check(w, scope, false)
	if s.jobs == nil || !s.jobs.Running(session) {
		delete(w.waiting, session)
	}
	s.settle(w)
	if said := s.tell(scope, session, report); said != "" {
		s.mu.Lock()
		s.notes[session] = append(s.notes[session], said)
		s.mu.Unlock()
	}
}

// Notes returns rollback warnings recorded for session while no tool call was active (such as changes made by background commands).
func (s *Sealer) Notes(_ context.Context, session string, _ time.Time) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	notes := s.notes[session]
	delete(s.notes, session)
	return notes
}

// settle closes the watch's window once no call is in flight and no session that left background work still runs it.
func (s *Sealer) settle(w *watch) {
	if len(w.active) > 0 {
		return
	}
	for session := range w.waiting {
		if s.jobs == nil || !s.jobs.Running(session) {
			delete(w.waiting, session)
		}
	}
	if len(w.waiting) == 0 {
		w.armed = false
	}
}

// check applies pending internal icebath updates, scans newly seen working directories for locked folders, and compares disk state against
// the seal under the record file lock when available so internal writes are never caught mid-flight. Empty seals are retired.
func (s *Sealer) check(w *watch, scope *Scope, between bool) Restored {
	if w.seal == nil {
		return Restored{}
	}
	ctx, release := s.locked(scope)
	defer release()
	w.posted.Lock()
	deltas, relocked, taken := w.deltas, w.relocked, w.taken
	w.deltas, w.relocked, w.taken = nil, nil, nil
	w.posted.Unlock()
	seal := w.seal
	moved := false
	for _, d := range deltas {
		moved = seal.record.apply(d) || moved
	}
	if moved {
		seal.rederive()
	}
	if taken != nil {
		seal.merge(taken)
	}
	if len(relocked) > 0 {
		s.release(scope.Dir())
	}
	if !w.seen[scope.Cwd] {
		w.seen[scope.Cwd] = true
		if roots := scope.rootsOf(seal.record.locks); len(roots) > 0 {
			fresh := map[string]string{}
			for root, name := range roots {
				if _, ok := seal.roots[root]; !ok {
					fresh[root] = name
				}
			}
			seal.take(fresh)
		}
	}
	report := seal.check(ctx, between)
	if !report.empty() {
		// Catalogs cached while the record or a locked folder was modified may have resolved stale paths and are reused briefly,
		// so clear cached catalogs and notify clients.
		s.skills.Forget()
	}
	if len(report.Stuck) == 0 {
		s.release(scope.Dir())
	}
	if len(seal.roots) == 0 && seal.record.locks != nil && len(seal.record.locks) == 0 {
		w.seal = nil
		s.mu.Lock()
		if s.watches[scope.Dir()] == w {
			delete(s.watches, scope.Dir())
		}
		s.mu.Unlock()
		scope.fenceSeal(nil)
		return report
	}
	// Refresh OS protection for all sealed paths (including project folders in this working directory) and repair any dropped flags or mounts.
	scope.fenceSeal(seal)
	fence.Renew()
	return report
}

// locked acquires the lock record file lock for scope's profile, waiting up to recordWait (or longer while an internal icebath write is
// active). Returns a context carrying the lock and a release function. If an external process holds the lock past the timeout, checks
// proceed without it.
func (s *Sealer) locked(scope *Scope) (context.Context, func()) {
	ctx := context.Background()
	lock := filepath.Clean(scope.usageFile() + ".lock")
	release, err := fsx.Lock(ctx, lock, recordWait)
	for err != nil && s.busy(scope.Dir()) {
		release, err = fsx.Lock(ctx, lock, recordWait)
	}
	if err != nil {
		return ctx, func() {}
	}
	return context.WithValue(ctx, heldKey{}, map[string]bool{lock: true}), release
}

// busy reports whether icebath has an active internal write for the profile skills directory dir.
func (s *Sealer) busy(dir string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writing[dir] > 0
}

// release unblocks held sessions belonging to the profile skills directory dir.
func (s *Sealer) release(dir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for session, h := range s.held {
		if h.dir == dir {
			delete(s.held, session)
		}
	}
}

// tell reports what a check did: a warning in the log, a notice to the user, and the text the model gets, which it returns. When some
// change could not be set back it holds the session's calls that can change files until the user locks the skill again.
func (s *Sealer) tell(scope *Scope, session string, r Restored) string {
	if r.empty() {
		return ""
	}
	profile := scope.Config.Profile()
	log.Warn().Str("profile", profile).Str("session", session).Int("set_back", len(r.Back)).Int("stuck", len(r.Stuck)).
		Int("taken", len(r.Taken)).Msg("skills: locked skill verification detected changes")
	if tell := s.skills.shared().tell; tell != nil {
		for _, notice := range r.notices() {
			tell(profile, notice)
		}
	}
	if len(r.Stuck) > 0 {
		text := "Blocked: an earlier call modified a locked skill or the skills lock record, and icebath could not restore all of it: " +
			recounted(r.Stuck, "modified version saved at ") + ". Ask the user to inspect their locked skills. Until they lock each skill again " +
			"with /curator lock <skill>, icebath blocks file-modifying calls in this session."
		s.mu.Lock()
		s.held[session] = holding{dir: scope.Dir(), text: text}
		s.mu.Unlock()
	}
	return r.toModel()
}

// toModel formats rollback and failure details for the model, or returns "" if neither occurred.
func (r Restored) toModel() string {
	var parts []string
	if len(r.Back) > 0 {
		parts = append(parts, "The command modified a locked skill or the skills lock record, and icebath restored it: "+
			recounted(r.Back, "modified version saved at ")+". Do not retry or work around it. Tell the user what you wanted to change.")
	}
	if len(r.Stuck) > 0 {
		parts = append(parts, "Some changes could not be restored: "+recounted(r.Stuck, "modified version saved at ")+". Ask the user to "+
			"inspect their locked skills. Until they lock each skill again with /curator lock <skill>, icebath blocks file-modifying calls in "+
			"this session.")
	}
	return strings.Join(parts, " ")
}

// notices formats user-facing notifications for restored, stuck, and adopted skill changes.
func (r Restored) notices() []string {
	var out []string
	if len(r.Back) > 0 {
		out = append(out, "icebath restored changes an agent call made to your locked skills: "+recounted(r.Back, "modified version saved at ")+
			". If you made the edit yourself, unlock the skill with /curator unlock <skill>, restore your version from that backup, and lock it "+
			"again with /curator lock <skill>.")
	}
	if len(r.Stuck) > 0 {
		out = append(out, "icebath could not restore changes to your locked skills: "+recounted(r.Stuck, "modified version saved at ")+
			". Inspect them, then lock each skill again with /curator lock <skill>. Until then, file-modifying agent calls are blocked in "+
			"that session.")
	}
	if len(r.Taken) > 0 {
		out = append(out, "Your locked skills changed while no agent call was running: "+recounted(r.Taken, "previous version saved at ")+
			". If you did not make these changes, restore the previous versions from the backups.")
	}
	return out
}

// recounted formats changes into a comma-separated summary listing each path, any failure reason, and any backup path prefixed by said.
func recounted(changes []Change, said string) string {
	var out []string
	for _, c := range changes {
		var notes []string
		if c.Why != "" {
			notes = append(notes, c.Why)
		}
		if c.Kept != "" {
			notes = append(notes, said+c.Kept)
		}
		text := c.Path
		if len(notes) > 0 {
			text += " (" + strings.Join(notes, "; ") + ")"
		}
		out = append(out, text)
	}
	return strings.Join(out, ", ")
}

// withNote adds text to a tool result: to its _warning field when the result is a JSON object, after it otherwise.
func withNote(result, text string) string {
	if text == "" {
		return result
	}
	if decoded, err := jsonx.Decode([]byte(result)); err == nil {
		if payload, ok := decoded.(*jsonx.Object); ok {
			if previous, ok := payload.Value("_warning").(string); ok && previous != "" {
				text = previous + "\n" + text
			}
			payload.Set("_warning", text)
			if data, err := jsonx.Encode(payload); err == nil {
				return string(data)
			}
		}
	}
	return result + "\n\n" + text
}
