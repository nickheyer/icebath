package logx

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// File is a multi-process append-only log file that rotates when a write would exceed its size limit. Rotated backups are numbered .1
// through .keep under a file lock. New files are owner-only and inherit directory ownership when created as root.
type File struct {
	path string

	mu sync.Mutex
	// Parent directory boundary above which missing directories are not created.
	root string
	// Rotation size threshold (0 disables rotation) and retained backup count.
	size int64
	keep int
	// Currently open file handle and FileInfo, or nil when closed.
	f  *os.File
	at os.FileInfo
	// Most recent write error and when the failure streak began.
	failed error
	since  time.Time
}

// NewFile configures a rotating log File at path.
func NewFile(path string, size int64, keep int) *File {
	return &File{path: path, root: filepath.Dir(filepath.Dir(path)), size: size, keep: max(keep, 0)}
}

// Within sets the root directory boundary above which missing directories will not be created, and returns f.
func (f *File) Within(root string) *File {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.root = root
	return f
}

// Limit updates the rotation size threshold and retained backup count.
func (f *File) Limit(size int64, keep int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.size, f.keep = size, max(keep, 0)
}

func (f *File) Path() string {
	return f.path
}

// Older returns existing rotated backup paths for f, newest first.
func (f *File) Older() []string {
	f.mu.Lock()
	keep := f.keep
	f.mu.Unlock()
	return Older(f.path, keep)
}

// Older returns existing rotated backup paths for path within keep, newest first.
func Older(path string, keep int) []string {
	var out []string
	for i := 1; i <= keep; i++ {
		if name := numbered(path, i); fsx.Exists(name) {
			out = append(out, name)
		}
	}
	return out
}

// Failed returns the last write error and when failures started, or (nil, zero) after a successful write.
func (f *File) Failed() (error, time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failed, f.since
}

func (f *File) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := f.write(p)
	if err != nil {
		if f.failed == nil {
			f.since = time.Now()
		}
		f.failed = err
		return n, err
	}
	f.failed = nil
	return n, nil
}

// write reopens the file if rotated externally, rotates before exceeding size, and appends p.
func (f *File) write(p []byte) (int, error) {
	if f.f != nil {
		if now, err := os.Stat(f.path); err != nil || !os.SameFile(now, f.at) {
			f.release()
		}
	}
	if f.f == nil {
		if err := f.open(); err != nil {
			return 0, err
		}
	}
	if f.size > 0 {
		if info, err := os.Stat(f.path); err == nil && info.Size() > 0 && info.Size()+int64(len(p)) > f.size {
			f.release()
			turnOver(f.path, f.size-int64(len(p)), f.keep)
			if err := f.open(); err != nil {
				return 0, err
			}
		}
	}
	n, err := f.f.Write(p)
	if !held {
		f.release()
	}
	return n, err
}

// open creates missing parent directories under root, opens the log file for append, and adopts ownership if newly created.
func (f *File) open() error {
	if err := folders(filepath.Dir(f.path), f.root); err != nil {
		return err
	}
	made := !fsx.Lexists(f.path)
	opened, err := openAppend(f.path)
	if err != nil {
		return err
	}
	// The identity comes from the descriptor: when a rotation renames the log between the open and this look, the next write sees it and
	// opens the fresh log. Every later write would go to the renamed file otherwise.
	at, err := opened.Stat()
	if err != nil {
		opened.Close()
		return err
	}
	if made {
		Adopt(f.path)
	}
	f.f, f.at = opened, at
	return nil
}

// release closes the open file handle.
func (f *File) release() {
	if f.f != nil {
		f.f.Close()
		f.f, f.at = nil, nil
	}
}

func (f *File) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.f == nil {
		return nil
	}
	err := f.f.Close()
	f.f, f.at = nil, nil
	return err
}

// numbered returns the rotated backup path for index i.
func numbered(path string, i int) string {
	return path + "." + strconv.Itoa(i)
}

// turnOver rotates path under its lock if its size still exceeds below.
func turnOver(path string, below int64, keep int) {
	release, ok, err := fsx.TryLock(path + ".lock")
	if err != nil || !ok {
		return
	}
	defer release()
	if info, err := os.Stat(path); err != nil || info.Size() <= max(below, 0) {
		return
	}
	leftovers(path)
	shift(path, keep)
}

// shift rotates path by renaming it to the first backup, which a writer that opens the log by path follows, or drops it when keep is 0.
// It rotates the log in place when the system refuses the rename.
func shift(path string, keep int) error {
	if keep <= 0 {
		return drop(path)
	}
	older := up(path, keep)
	if fsx.RenameFresh(path, numbered(path, 1)) == nil {
		older.kept()
		return nil
	}
	older.back()
	return copyOut(path, keep)
}

// drop removes the log at path for a rotation with keep at 0, so the next write starts a fresh file and never continues a line the old
// file left unfinished. The log moves to a temporary name first, which frees path at once even where a process still has the old file
// open, and it is emptied in place when the system refuses the move.
func drop(path string) error {
	spare, err := temporary(path)
	if err != nil {
		return copyOut(path, 0)
	}
	spare.Close()
	if err := os.Rename(path, spare.Name()); err != nil {
		os.Remove(spare.Name())
		return copyOut(path, 0)
	}
	// A file a process still holds open on Windows goes once that process closes it, or at the next rotation through leftovers.
	os.Remove(spare.Name())
	return nil
}

// temporary makes a new file beside path, under a name leftovers recognizes, for a rotation of path to fill or to rename a backup onto.
func temporary(path string) (*os.File, error) {
	return os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
}

// leftovers removes the files a rotation of path that was cut short left beside it under the names temporary gives.
func leftovers(path string) {
	dir, prefix := filepath.Dir(path), "."+filepath.Base(path)+"."
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		middle, ok := strings.CutPrefix(entry.Name(), prefix)
		if !ok {
			continue
		}
		// os.CreateTemp fills the star with digits only. A log named app.log.x keeps its temporary files when path is app.log.
		if middle, ok = strings.CutSuffix(middle, ".tmp"); ok && middle != "" && strings.Trim(middle, "0123456789") == "" {
			os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

// shifted is one step up for every numbered backup, which makes room for a new first backup. A rotation keeps it once the new backup
// is in place, or takes it back.
type shifted struct {
	path string
	keep int
	// Backup indexes that moved up one, in the order they moved.
	moved []int
	// Backup at keep, moved to a temporary path until the move is kept, "" when there was none.
	aside string
}

// up moves the backups of path up one index, the backup at keep aside under a temporary name. It stops at a backup that does not move,
// since none below it can move then, and never moves a backup onto another.
func up(path string, keep int) *shifted {
	s := &shifted{path: path, keep: keep}
	if last := numbered(path, keep); fsx.Lexists(last) {
		spare, err := temporary(path)
		if err != nil {
			return s
		}
		spare.Close()
		if err := os.Rename(last, spare.Name()); err != nil {
			os.Remove(spare.Name())
			return s
		}
		s.aside = spare.Name()
	}
	for i := keep - 1; i >= 1; i-- {
		if !fsx.Lexists(numbered(path, i)) {
			continue
		}
		if fsx.RenameFresh(numbered(path, i), numbered(path, i+1)) != nil {
			break
		}
		s.moved = append(s.moved, i)
	}
	return s
}

// kept removes the backup that fell beyond keep, and the backups a larger keep left beyond it.
func (s *shifted) kept() {
	if s.aside != "" {
		os.Remove(s.aside)
	}
	for i := s.keep + 1; fsx.Lexists(numbered(s.path, i)); i++ {
		os.Remove(numbered(s.path, i))
	}
}

// back moves the backups down one index again and renames the oldest back to keep.
func (s *shifted) back() {
	for _, i := range slices.Backward(s.moved) {
		fsx.RenameFresh(numbered(s.path, i+1), numbered(s.path, i))
	}
	if s.aside != "" {
		fsx.RenameFresh(s.aside, numbered(s.path, s.keep))
	}
}

// copyOut rotates the log at path in place, for processes that write it through a descriptor they keep open: the whole lines at its
// start move into a new first backup (nowhere when keep is 0) and leave the log, and every descriptor on the log stays valid. A line
// still being written stays in the log, so no line is ever split between two files. The backup is in place before the log changes. A
// rotation that fails before the log changes, or never finds a moment to empty the log, is taken back: the log and its backups stay
// unchanged.
func copyOut(path string, keep int) error {
	r, err := take(path, keep)
	if err != nil || r == nil {
		return err
	}
	defer r.close()
	if err := r.publish(); err != nil {
		r.back()
		return err
	}
	cut, err := r.blocks()
	if !cut && err == nil {
		cut, err = r.rest()
	}
	if cut {
		r.done()
	} else {
		r.back()
	}
	return err
}

// restMost is how long an in-place rotation waits for a line being written to end before it leaves the log for a later rotation. The
// wait only decides how soon a log rotates, never whether a line stays whole, and it stays short because a server rotates its logs
// on the goroutine that also flushes its log records.
const restMost = 250 * time.Millisecond

// rotation is an in-place rotation in progress. It copies the whole lines at the start of a log into a backup, which then becomes the
// first backup, and removes them from the log.
type rotation struct {
	path string
	keep int
	// Live log, open for reading and writing.
	in *os.File
	// Backup file and its temporary name, nil and "" when keep is 0. After publish, out is the first numbered backup, open for appending.
	out *os.File
	tmp string
	// Bytes at the start of in already copied into the backup. They end at a line end, or where a run too long for one line was cut.
	moved int64
	// Backups moved up one index for this one, and whether this one is in place as the first backup.
	older     *shifted
	published bool
}

// take opens the log at path for an in-place rotation and copies the whole lines at its start into a new backup beside it (none when
// keep is 0). It returns nil while the log is a single line still being written.
func take(path string, keep int) (*rotation, error) {
	in, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	info, err := in.Stat()
	if err != nil {
		in.Close()
		return nil, err
	}
	end, added, err := ends(in, 0, info.Size())
	if err != nil || end == 0 {
		in.Close()
		return nil, err
	}
	r := &rotation{path: path, keep: keep, in: in}
	if keep > 0 {
		out, err := temporary(path)
		if err != nil {
			in.Close()
			return nil, err
		}
		r.out, r.tmp = out, out.Name()
		// The copy is this account's alone before the first line is in it: on Windows a new file takes the access list of its folder.
		if err := fsx.Restrict(out, 0o600); err != nil {
			r.close()
			return nil, err
		}
	}
	if err := r.more(end, added); err != nil {
		r.close()
		return nil, err
	}
	return r, nil
}

// ends returns the offset just past the last line end among the bytes of f between start and stop, or start if the bytes lack a line
// end. A run of lineMost bytes or more after the last line end counts as one line: it ends at stop, or before an unfinished UTF-8
// character there, and added is true so the backup adds a line end after it.
func ends(f *os.File, start, stop int64) (end int64, added bool, err error) {
	span := min(stop-start, lineMost)
	if span <= 0 {
		return start, false, nil
	}
	last := make([]byte, span)
	if _, err := f.ReadAt(last, stop-span); err != nil {
		return start, false, err
	}
	if at := bytes.LastIndexByte(last, '\n'); at >= 0 {
		return stop - span + int64(at) + 1, false, nil
	}
	if span < lineMost {
		return start, false, nil
	}
	return stop - span + int64(utf8SafeCut(last)), true, nil
}

// more copies the bytes of the live log between moved and end into the backup, followed by a line end when added is true.
func (r *rotation) more(end int64, added bool) error {
	if r.out != nil {
		copied, err := io.Copy(r.out, io.NewSectionReader(r.in, r.moved, end-r.moved))
		if err == nil && copied < end-r.moved {
			// The log shrank under the copy, so the backup misses bytes the rotation would remove.
			err = io.ErrUnexpectedEOF
		}
		if err != nil {
			return err
		}
		if added {
			if _, err := r.out.Write([]byte{'\n'}); err != nil {
				return err
			}
		}
	}
	r.moved = end
	return nil
}

// publish makes the backup the first numbered backup of the log, the others moved up one index.
func (r *rotation) publish() error {
	if r.out == nil {
		return nil
	}
	_ = r.out.Chmod(0o600)
	err := r.out.Close()
	r.out = nil
	if err != nil {
		return err
	}
	r.older = up(r.path, r.keep)
	first := numbered(r.path, 1)
	// Retries outlast the brief locks other processes take, such as a virus scanner on Windows.
	if err := fsx.Retry(func() error { return fsx.RenameFresh(r.tmp, first) }); err != nil {
		return err
	}
	r.published = true
	Adopt(first)
	out, err := openAppend(first)
	if err != nil {
		return err
	}
	r.out = out
	return nil
}

// blocks removes the moved bytes from the start of the live log where the file system can collapse a range of a file: whole blocks go
// in one step that keeps every byte a writer appends meanwhile, and the moved bytes that stay become one blank line. It reports whether
// the log changed.
func (r *rotation) blocks() (bool, error) {
	info, err := r.in.Stat()
	if err != nil {
		return false, err
	}
	if info.Size() < r.moved {
		// Something else emptied the log, so the lines in the backup are in no other file.
		return true, nil
	}
	cut := collapse(r.in, min(r.moved, info.Size()-1))
	if cut <= 0 {
		return false, nil
	}
	return true, blank(r.in, r.moved-cut)
}

// blank turns the first n bytes of f, bytes a rotation already moved out of it, into one line of spaces.
func blank(f *os.File, n int64) error {
	if n <= 0 {
		return nil
	}
	line := bytes.Repeat([]byte{' '}, int(n))
	line[n-1] = '\n'
	_, err := f.WriteAt(line, 0)
	return err
}

// rest empties the live log once the backup has every byte in it and its last line has ended. Whole lines written meanwhile join the
// backup first, and rest waits up to restMost for a line still being written to end. Emptying the log right after a look that finds
// it ending where the backup ends keeps every line whole, since the system finishes a write it has begun before it empties the file. A
// write that lands between that look and the emptying is lost: only a collapse removes the start of a file a writer appends to without
// that gap. It reports whether the log changed.
func (r *rotation) rest() (bool, error) {
	until := time.Now().Add(restMost)
	pause := time.Millisecond
	for time.Now().Before(until) {
		info, err := r.in.Stat()
		if err != nil {
			return false, err
		}
		switch size := info.Size(); {
		case size < r.moved:
			// Something else emptied the log, so the lines in the backup are in no other file.
			return true, nil
		case size == r.moved:
			if err := r.in.Truncate(0); err != nil {
				return false, err
			}
			return true, nil
		default:
			end, added, err := ends(r.in, r.moved, size)
			if err != nil {
				return false, err
			}
			if end > r.moved {
				if err := r.more(end, added); err != nil {
					return false, err
				}
				pause = time.Millisecond
				continue
			}
		}
		time.Sleep(pause)
		pause = min(pause*2, 50*time.Millisecond)
	}
	return false, nil
}

// done keeps the rotation once the live log changed.
func (r *rotation) done() {
	if r.older != nil {
		r.older.kept()
		r.older = nil
	}
}

// back takes the rotation back while the live log is unchanged: the backup leaves the numbered backups and the others move down again.
func (r *rotation) back() {
	if r.out != nil {
		r.out.Close()
		r.out = nil
	}
	if r.published {
		first := numbered(r.path, 1)
		if fsx.RenameFresh(first, r.tmp) != nil {
			os.Remove(first)
		}
		r.published = false
	}
	if r.older != nil {
		r.older.back()
		r.older = nil
	}
}

// close closes the files the rotation opened and removes a backup that publish did not put in place.
func (r *rotation) close() {
	if r.out != nil {
		r.out.Close()
		r.out = nil
	}
	if r.tmp != "" && !r.published {
		os.Remove(r.tmp)
	}
	r.in.Close()
}

// folders creates missing directories between root and dir with 0700 permissions and adopts ownership.
func folders(dir, root string) error {
	if fsx.IsDir(dir) {
		return nil
	}
	rel, err := filepath.Rel(root, dir)
	if root == "" || err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return os.MkdirAll(dir, 0o700)
	}
	if !fsx.IsDir(root) {
		return fmt.Errorf("directory %s no longer exists", root)
	}
	at := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		at = filepath.Join(at, part)
		if fsx.IsDir(at) {
			continue
		}
		if err := os.Mkdir(at, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		Adopt(at)
	}
	return nil
}

// Trim rotates the log at path once it has grown past size, keeping keep older files. heldOpen says how the log is written.
//
// A log written through File or Note is opened by path for its writes, so it rotates by rename: a write in progress finishes in the
// renamed file and the next write opens a fresh log. A log a process writes through a descriptor it keeps open (the Go runtime's crash
// output, the output of a child process) rotates in place so that descriptor stays valid, and every line stays whole: the lines at the
// start of the log that have ended move into the backup and leave the log, and a line still being written stays in the log. Where the
// file system can collapse a range of a file (ext4, XFS and F2FS on Linux) they leave in one step that keeps every byte the writer adds
// meanwhile. On other file systems the log is emptied once the backup has every byte in it and its last line has ended. A line counts
// as ended after 64 KiB even without a line end.
func Trim(path string, size int64, keep int, heldOpen bool) error {
	info, err := os.Stat(path)
	if err != nil || size <= 0 || info.Size() <= size {
		return nil
	}
	release, ok, err := fsx.TryLock(path + ".lock")
	if err != nil || !ok {
		return err
	}
	defer release()
	// Another process may have rotated the log while this one waited to look.
	if info, err := os.Stat(path); err != nil || info.Size() <= size {
		return nil
	}
	leftovers(path)
	if !heldOpen {
		return shift(path, keep)
	}
	return copyOut(path, keep)
}

// Capture rotates any existing log at path and opens it for append for a child process.
func Capture(path string, keep int) (*os.File, error) {
	if err := folders(filepath.Dir(path), filepath.Dir(filepath.Dir(path))); err != nil {
		return nil, err
	}
	if info, err := os.Stat(path); err == nil && info.Size() > 0 {
		turnOver(path, 0, keep)
	}
	made := !fsx.Lexists(path)
	f, err := openAppend(path)
	if err != nil {
		return nil, err
	}
	if made {
		Adopt(path)
	}
	return f, nil
}

// Note writes a complete report to path with owner-only permissions and adopts ownership.
func Note(path string, text []byte) error {
	if err := folders(filepath.Dir(path), filepath.Dir(filepath.Dir(path))); err != nil {
		return err
	}
	if err := fsx.Write(path, text, 0o600); err != nil {
		return err
	}
	Adopt(path)
	return nil
}

// Prune removes files in dir matching pattern beyond the newest retained count by modification time.
func Prune(dir, pattern string, kept int) {
	matched, _ := filepath.Glob(filepath.Join(dir, pattern))
	type written struct {
		path string
		at   time.Time
	}
	var files []written
	for _, path := range matched {
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
			files = append(files, written{path: path, at: info.ModTime()})
		}
	}
	slices.SortFunc(files, func(a, b written) int { return b.at.Compare(a.at) })
	for _, stale := range files[min(max(kept, 0), len(files)):] {
		os.Remove(stale.path)
	}
}
