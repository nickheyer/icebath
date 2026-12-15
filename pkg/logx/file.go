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

	"github.com/nickheyer/icebath/v2/pkg/fsx"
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
	at, err := os.Stat(f.path)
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
	shift(path, keep)
}

// shift rotates path to .1 (copying and truncating if rename fails, e.g. on Windows) and deletes backups beyond keep.
func shift(path string, keep int) error {
	if keep <= 0 {
		return os.Truncate(path, 0)
	}
	older(path, keep)
	if os.Rename(path, numbered(path, 1)) == nil {
		return nil
	}
	return copyOut(path, numbered(path, 1))
}

// older shifts existing backup files up by one index and deletes the oldest beyond keep.
func older(path string, keep int) {
	os.Remove(numbered(path, keep))
	for i := keep - 1; i >= 1; i-- {
		if fsx.Lexists(numbered(path, i)) {
			os.Rename(numbered(path, i), numbered(path, i+1))
		}
	}
}

// copyOut rotates a log file that cannot be renamed directly (because a process keeps an open descriptor or the
// OS refuses the rename) by copying its bytes to an owner-only temporary sibling, renaming it to the target path,
// and draining the copied prefix from path in place.
func copyOut(path, to string) error {
	in, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(to), "."+filepath.Base(to)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := out.Name()
	defer os.Remove(tmp)
	// The copy is this account's alone before the first line is in it: on Windows a new file takes the access list of its folder.
	if err := fsx.Restrict(out, 0o600); err != nil {
		out.Close()
		return err
	}
	copied, err := io.Copy(out, in)
	if err != nil {
		out.Close()
		return err
	}
	_ = out.Chmod(0o600)
	if err := out.Close(); err != nil {
		return err
	}
	// Renaming the rotated copy into place before modifying the live log keeps it intact on rename failure.
	// Retries tolerate brief locks by other processes, and bytes written during the rename are copied afterward in drain.
	if err := fsx.Retry(func() error { return os.Rename(tmp, to) }); err != nil {
		return err
	}
	Adopt(to)
	return drain(in, to, copied)
}

// collapseRange removes leading whole blocks from a log file (overridden in tests).
var collapseRange = collapse

// drain completes a copy-out rotation. in is the live log and to already contains its initial copied bytes.
// It keeps appending newly written bytes until the log size stabilizes across two checks, then removes the
// copied prefix from in.
//
// Where block collapsing is supported (collapse), only whole blocks before copied are removed so concurrent
// trailing writes stay untouched. The remaining partial block appears in both files: to keeps bytes through the
// newline crossing the cut, and the leading partial line left in in is blanked so neither file contains split or
// duplicate lines. Elsewhere, in is truncated to zero after copying finishes, minimizing the race window.
func drain(in *os.File, to string, copied int64) error {
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	defer out.Close()
	for calm := 0; calm < 2; {
		info, err := in.Stat()
		switch {
		case err != nil:
			return err
		case info.Size() < copied:
			// Another process truncated the log concurrently, so its current contents are newer than the copy.
			return nil
		case info.Size() == copied:
			calm++
			continue
		}
		more, err := io.Copy(out, io.NewSectionReader(in, copied, info.Size()-copied))
		copied += more
		if err != nil {
			return err
		}
		calm = 0
	}
	cut := collapseRange(in, copied)
	if cut <= 0 {
		return in.Truncate(0)
	}
	// After collapsing cut bytes, offsets [0, copied-cut) in in duplicate [cut, copied) in out.
	twice := make([]byte, copied-cut)
	if _, err := io.ReadFull(io.NewSectionReader(in, 0, copied-cut), twice); err != nil {
		return err
	}
	end := bytes.IndexByte(twice, '\n')
	if end < 0 {
		// The boundary line has not ended yet, so trim out back to cut and leave the whole line in in.
		return out.Truncate(cut)
	}
	if err := out.Truncate(cut + int64(end) + 1); err != nil {
		return err
	}
	if end == 0 {
		return nil
	}
	blank := bytes.Repeat([]byte{' '}, end+1)
	blank[end] = '\n'
	_, err = in.WriteAt(blank, 0)
	return err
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
// Logs written through File or Note reopen by path as needed, so plain rename rotation works without losing writes:
// in-flight writes finish in the renamed file and subsequent writes open a fresh log. Logs kept open via a persistent
// descriptor (such as Go runtime crash output or child process stdout/stderr) must be rotated in place via copyOut.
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
	if !heldOpen {
		return shift(path, keep)
	}
	if keep <= 0 {
		return os.Truncate(path, 0)
	}
	older(path, keep)
	return copyOut(path, numbered(path, 1))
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
