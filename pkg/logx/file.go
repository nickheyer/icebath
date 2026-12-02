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

// A log file several processes write: each record appended in one write of its own, and the file turned over once it would grow past its
// size: it moves to .1, the one before to .2 and so on, the oldest past the count kept dropped, or it starts again empty when none are
// kept. The process that turns it over holds the lock beside it; every other finds the file it wrote to turned over and opens the new one
// before its next record. A new file is the owner's alone, given the owner of its folder when this process runs as root
type File struct {
	path string

	mu sync.Mutex
	// Folder below which the folders of the file are made as they are needed; the folder itself never is, so the log of a folder that went,
	// such as one of a profile deleted, is not written rather than the folder made again
	root string
	// Size it turns over at, none for zero, and the older files kept
	size int64
	keep int
	// File open now and what it was as it was opened; nil before the first record, after a failure to open it, and between records where a
	// file is opened for each
	f  *os.File
	at os.FileInfo
	// Last failure to write it and when the failures began, nil once a record went through again
	failed error
	since  time.Time
}

// File of the log at the path, turned over past size bytes with keep older files kept, opened with its first record; its folder is made
// when missing, the one above it never
func NewFile(path string, size int64, keep int) *File {
	return &File{path: path, root: filepath.Dir(filepath.Dir(path)), size: size, keep: max(keep, 0)}
}

// Has the folders between root and the file made as they are needed, root itself never; the file, for chaining
func (f *File) Within(root string) *File {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.root = root
	return f
}

// Turns the file over past size bytes with keep older files kept from its next record on
func (f *File) Limit(size int64, keep int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.size, f.keep = size, max(keep, 0)
}

func (f *File) Path() string {
	return f.path
}

// The files of the log turned over, the newest first, as far as they are there
func (f *File) Older() []string {
	f.mu.Lock()
	keep := f.keep
	f.mu.Unlock()
	return Older(f.path, keep)
}

// The files the log at the path turned over, the newest first, as far as they are there among the count kept
func Older(path string, keep int) []string {
	var out []string
	for i := 1; i <= keep; i++ {
		if name := numbered(path, i); fsx.Exists(name) {
			out = append(out, name)
		}
	}
	return out
}

// Why the file could not be written last and since when its writes fail, nil while records go through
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

// Appends p in one write to the file as it should be: opened the first time and again once another process turned it over, and turned
// over first when p would take it past its size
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

// Opens the file to append to, made with the folders it needs below the root when missing, and given the owner of its folder when this
// process made it as root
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

// Lets the file go, the next record opening it again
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

// Name of the file a log turned over to so many times ago
func numbered(path string, i int) string {
	return path + "." + strconv.Itoa(i)
}

// Turns the log at the path over under the lock beside it, unless another process holds that lock, or turned it over meanwhile so it holds
// no more than below bytes now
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

// Moves the log to .1, each older one a number up and the oldest past keep removed, or empties it when none are kept. A log that can't be
// moved, as on Windows while another program holds it without letting it move, is copied to .1 and emptied instead. Called holding the
// lock beside it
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

// Moves each file the log turned over a number up, the oldest past keep removed, so .1 is free
func older(path string, keep int) {
	os.Remove(numbered(path, keep))
	for i := keep - 1; i >= 1; i-- {
		if fsx.Lexists(numbered(path, i)) {
			os.Rename(numbered(path, i), numbered(path, i+1))
		}
	}
}

// Copies the log to the file given, owner-only, then empties it
func copyOut(path, to string) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	// A link put where the copy goes would have it written to a file the link names
	if info, err := os.Lstat(to); err == nil && info.Mode()&os.ModeSymlink != 0 {
		os.Remove(to)
	}
	out, err := os.OpenFile(to, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	Adopt(to)
	return os.Truncate(path, 0)
}

// Makes the folders of dir below root that are missing, owner-only, each given the owner of the folder above it when this process runs as
// root; root itself must be there. Every missing folder is made where dir is not below root
func folders(dir, root string) error {
	if fsx.IsDir(dir) {
		return nil
	}
	rel, err := filepath.Rel(root, dir)
	if root == "" || err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return os.MkdirAll(dir, 0o700)
	}
	if !fsx.IsDir(root) {
		return fmt.Errorf("%s is no longer there, so nothing is written under it", root)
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

// Turns over the log at the path that another program writes, such as a child that outlives icebath, once it holds more than size bytes:
// copied to .1, each older one a number up and the oldest past keep removed, then emptied, so the program goes on writing to the file it
// holds. What it writes between the copy and the emptying is lost. Nothing for a file that is not there or a zero size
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

// The file a child that outlives this process writes its output to, appended to as its standard output and error: what the child before
// it wrote turned over first, as many kept as given, so what the last one said stays beside what this one says. Made as log files are:
// owner-only, its folder made when missing, the one above it never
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

// Writes a whole report to a file of its own, such as the output of a failed step, made as log files are: owner-only, its folder made
// when missing, the one above it never, given the owner of its folder when this process runs as root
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

// Removes the files of the folder whose names the pattern matches past the kept newest, the newest by when each was written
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
