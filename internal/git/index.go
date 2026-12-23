package git

import (
	"io"
	"os"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Index is a git index as a copy of it has to carry it: its bytes, and the time it was last written. Git takes a file for unchanged
// while its size and the times recorded for it still match, in whole seconds unless git is built and set to compare nanoseconds, and
// then only as finely as the filesystem keeps times. It tells a file or link changed to the same size within the time it was recorded
// in from an unchanged one only by that time being no earlier than the time of the index it reads (git's "racily clean" entries). A copy
// that took the time it was made at would be younger than every entry it holds once that time is over, and git reading the copy would
// pass such a file off as unchanged, which reading the index itself does not.
type Index struct {
	data    []byte
	written time.Time
}

// ReadIndex reads the git index at path with the time it was last written, both from the one file it opens, so an index git replaces
// meanwhile, which it does by renaming a new file into place, is read whole and with its own time.
func ReadIndex(path string) (Index, error) {
	file, err := os.Open(path)
	if err != nil {
		return Index{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return Index{}, err
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return Index{}, err
	}
	return Index{data: data, written: info.ModTime()}, nil
}

// CopyTo puts the index at path as git left the one it was read from, with its bytes and its time, and in one step as git writes an
// index: into path's lock file (path + ".lock"), which it refuses to take from a git that holds it, then renamed into place. Whatever
// fails leaves path as it was and no lock file behind, so an index is never left cut short, which git then refuses to read, or younger
// than the entries it holds.
func (i Index) CopyTo(path string) error {
	lock := path + ".lock"
	file, err := os.OpenFile(lock, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(i.data)
	if closed := file.Close(); err == nil {
		err = closed
	}
	if err == nil {
		err = os.Chtimes(lock, i.written, i.written)
	}
	if err == nil {
		err = fsx.Retry(func() error { return os.Rename(lock, path) })
	}
	if err != nil {
		os.Remove(lock)
	}
	return err
}
