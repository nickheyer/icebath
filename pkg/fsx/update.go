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

// Longest an update waits for another process or goroutine changing the same file
const updateWait = 10 * time.Second

// Longest UpdateKeep waits for another writer of the same file, as long as a writer of a .env file waits, since another program of the same
// install may be changing it too
const keepWait = 15 * time.Second

// How long after a file or folder last changed another change may still leave its version as it is: a write in place of the same size, or
// an entry made and another removed, within the same tick of the times its file system keeps, two seconds on the coarsest (FAT)
const unsettled = 2 * time.Second

// Path of the lock file that guards the file at path
func LockPath(path string) string {
	return path + ".lock"
}

// Changes the file at path under the lock beside it. Change gets the file's bytes, nil when it is missing, and returns the new bytes,
// which are written whole with perm. A file change returns unchanged is not written. The lock is waited for up to ten seconds, across
// goroutines and processes alike
func Update(path string, perm os.FileMode, change func(old []byte) ([]byte, error)) error {
	return update(path, updateWait, change, func(next []byte) error { return Write(path, next, perm) })
}

// Update that writes the new bytes as Keep writes them: an existing file keeps its mode, setgid included, without the bits for others
// unless others keeps them, and a new file gets perm. The lock is waited for up to fifteen seconds
func UpdateKeep(path string, perm os.FileMode, others bool, change func(old []byte) ([]byte, error)) error {
	return update(path, keepWait, change, func(next []byte) error { return Keep(path, next, perm, others) })
}

// Changes the file at path under the lock beside it, waited for up to wait: change gets its bytes, nil when it is missing, and save writes
// the bytes change returns unless they are the bytes the file holds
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

// Changes the JSON file at path under its lock: change edits the value read from it, the zero value when the file is missing or empty,
// and the value is written back indented. An error from change writes nothing
func UpdateJSON[T any](path string, perm os.FileMode, change func(value *T) error) error {
	return Update(path, perm, func(old []byte) ([]byte, error) {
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
	})
}

// Changes the YAML file at path under its lock as UpdateJSON changes a JSON file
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

// Value of the JSON file at path, the zero value when it is missing or empty. Reads take no lock, since every write replaces the file whole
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

// Version of the file or folder at path as a reader compares it, from one look at it: its modification time and size, and what tells a
// file put in its place apart (its device and inode and its change time, on Windows its volume and file index). Empty when it is missing.
// Within one tick of the times the file system keeps, two writes in place of the same size, entries of a folder made and removed, or two
// replacements by rename whose second file takes the number the first freed can read the same: a reader that keeps what it read by the
// version takes Settled. A file in a folder rewritten in place moves no time of the folder
func Version(path string) string {
	stamp, _ := version(path)
	return stamp
}

// Version of the file or folder at path as Version gives it, and whether its last change is far enough from now (past the coarsest tick of
// the times file systems keep) that any change from now on moves it: a change now takes a time near now, which differs from one that far
// before or after it. A reader that keeps what it read by the version reads it again while it is not settled: what it read may already be
// older than the file though the version is the same. A time set ahead, as by an archive unpacked from a computer whose clock ran ahead,
// counts as settled rather than leaving the file unsettled until that time. A missing file is settled
func Settled(path string) (string, bool) {
	stamp, changed := version(path)
	if stamp == "" {
		return "", true
	}
	age := time.Since(changed)
	return stamp, age >= unsettled || age <= -unsettled
}

// Whether another handle holds the lock of the lock file at path now. A missing file is held by nobody. The file is never made, and a
// lock taken to test it is let go at once. The file is opened for writing where this process may, as a network file system locks a
// file for one holder only through a handle that can write, and nothing is written
func Locked(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR|noFollow, 0)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		f, err = os.OpenFile(path, os.O_RDONLY|noFollow, 0)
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
