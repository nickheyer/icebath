package fsx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"go.yaml.in/yaml/v3"
)

// updateWait is the default lock acquisition timeout for Update.
const updateWait = 10 * time.Second

// keepWait is the lock acquisition timeout for UpdateKeep (longer for shared config files such as .env).
const keepWait = 15 * time.Second

// unsettled is the timestamp granularity margin (2s on FAT) within which two edits could share a timestamp.
const unsettled = 2 * time.Second

// LockPath returns the sibling lock file path for path.
func LockPath(path string) string {
	return path + ".lock"
}

// Update runs change under LockPath(path) and atomically writes any modified bytes with perm.
// Missing files pass nil to change.
func Update(path string, perm os.FileMode, change func(old []byte) ([]byte, error)) error {
	return update(path, updateWait, change, func(next []byte) error { return Write(path, next, perm) })
}

// UpdateKeep behaves like Update but waits up to keepWait and writes via Keep to preserve existing file permissions.
func UpdateKeep(path string, perm os.FileMode, others bool, change func(old []byte) ([]byte, error)) error {
	return update(path, keepWait, change, func(next []byte) error { return Keep(path, next, perm, others) })
}

// update acquires LockPath(path) up to wait, passes existing file bytes to change, and saves only if created or modified.
func update(path string, wait time.Duration, change func(old []byte) ([]byte, error), save func(next []byte) error) error {
	release, err := Lock(context.Background(), LockPath(path), wait)
	if err != nil {
		return err
	}
	defer release()
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	missing := err != nil
	next, err := change(old)
	if err != nil {
		return err
	}
	if !missing && bytes.Equal(old, next) {
		return nil
	}
	return save(next)
}

// UpdateJSON loads JSON from path (or a zero T if missing/empty), passes it to change under lock, and writes indented JSON back.
func UpdateJSON[T any](path string, perm os.FileMode, change func(value *T) error) error {
	return Update(path, perm, changeJSON(path, change))
}

// PublishJSON behaves like UpdateJSON but writes the result with Publish, without waiting for the disk, for files only running processes
// read.
func PublishJSON[T any](path string, perm os.FileMode, change func(value *T) error) error {
	return update(path, updateWait, changeJSON(path, change), func(next []byte) error { return Publish(path, next, perm) })
}

// changeJSON adapts change to the bytes of the JSON file at path: it decodes the old bytes into a T (zero when missing or empty), passes
// it to change, and encodes the result as indented JSON.
func changeJSON[T any](path string, change func(value *T) error) func(old []byte) ([]byte, error) {
	return func(old []byte) ([]byte, error) {
		var value T
		if len(bytes.TrimSpace(old)) > 0 {
			if err := json.Unmarshal(old, &value); err != nil {
				return nil, fmt.Errorf("%s is not valid JSON: %w", path, err)
			}
		}
		if err := change(&value); err != nil {
			return nil, err
		}
		data, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			return nil, err
		}
		return append(data, '\n'), nil
	}
}

// UpdateYAML loads YAML from path (or a zero T if missing/empty), passes it to change under lock, and writes YAML back.
func UpdateYAML[T any](path string, perm os.FileMode, change func(value *T) error) error {
	return Update(path, perm, func(old []byte) ([]byte, error) {
		var value T
		if len(bytes.TrimSpace(old)) > 0 {
			if err := yaml.Unmarshal(old, &value); err != nil {
				return nil, fmt.Errorf("%s is not valid YAML: %w", path, err)
			}
		}
		if err := change(&value); err != nil {
			return nil, err
		}
		return yaml.Marshal(value)
	})
}

// ReadJSON reads and decodes JSON from path, returning a zero T if missing or empty.
// No lock is taken because writes atomically replace the file.
func ReadJSON[T any](path string) (T, error) {
	var value T
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return value, nil
	}
	if err != nil {
		return value, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return value, nil
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return value, fmt.Errorf("%s is not valid JSON: %w", path, err)
	}
	return value, nil
}

// Version returns a stat-based identity stamp for path, or empty if missing.
// Callers caching across coarse filesystem timestamp ticks should prefer Settled.
func Version(path string) string {
	stamp, _ := version(path)
	return stamp
}

// Identity returns a stamp for the file at path that only its contents and its place on disk decide, or empty if missing. It leaves out
// the status change time that Version counts, since a rename, a new link or a permission change moves that time while the file stays
// the same.
func Identity(path string) string {
	return identity(path)
}

// Settled returns Version(path) and whether its modification time is outside the unsettled timestamp window (missing files count as settled).
func Settled(path string) (string, bool) {
	stamp, changed := version(path)
	if stamp == "" {
		return "", true
	}
	age := time.Since(changed)
	return stamp, age >= unsettled || age <= -unsettled
}

// Locked reports whether another descriptor currently holds the advisory lock on path (returns false if missing).
// Opens read-write when possible because some network filesystems only allow locking on writable descriptors, and never waits on the
// open, so a FIFO planted at path cannot stall the probe.
func Locked(path string) (bool, error) {
	f, err := openLockFile(path, os.O_RDWR, 0)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		var unsafe *UnsafeLockError
		if errors.As(err, &unsafe) {
			return false, err
		}
		f, err = openLockFile(path, os.O_RDONLY, 0)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	free, err := tryLock(f)
	if err != nil {
		return false, err
	}
	if free {
		_ = unlock(f)
	}
	return !free, nil
}
