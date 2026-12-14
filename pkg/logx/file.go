package logx

import (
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
	if keep == 0 {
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

// copyOut copies path to an owner-only temporary sibling and atomically renames it over to, then truncates path.
func copyOut(path, to string) error {
	in, err := os.Open(path)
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
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	_ = out.Chmod(0o600)
	if err := out.Close(); err != nil {
		return err
	}
	if err := fsx.Retry(func() error { return os.Rename(tmp, to) }); err != nil {
		return err
	}
	Adopt(to)
	return os.Truncate(path, 0)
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

// Trim rotates path in place via copy-and-truncate when its size exceeds size.
func Trim(path string, size int64, keep int) error {
	info, err := os.Stat(path)
	if err != nil || size <= 0 || info.Size() <= size {
		return nil
	}
	release, ok, err := fsx.TryLock(path + ".lock")
	if err != nil || !ok {
		return err
	}
	defer release()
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
