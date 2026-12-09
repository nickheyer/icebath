package config

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Longest a write waits for another write of the same settings file, in this process or another
const writeWait = 10 * time.Second

// Pause between tries of a file another write of this process holds
const writePoll = 20 * time.Millisecond

// A group of writes that holds each settings file it touches until the group ends, so no other write lands between them
type batch struct {
	mu   sync.Mutex
	held map[*fileLayer]func()
}

// Lets go of every file the batch holds
func (b *batch) end() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, release := range b.held {
		release()
	}
	clear(b.held)
}

// Settings whose writes form one group until the returned end is called. Used by plans of several writes
func (c *Config) together() (*Config, func()) {
	if c.batch != nil {
		return c, func() {}
	}
	b := &batch{held: map[*fileLayer]func(){}}
	joined := *c
	joined.batch = b
	return &joined, b.end
}

// File of a scope a write goes to, nil for Remote Config
func fileOf(store layer) *fileLayer {
	switch s := store.(type) {
	case *fileLayer:
		return s
	case *stoodLayer:
		f, _ := s.layer.(*fileLayer)
		return f
	}
	return nil
}

// Holds every file the keys are written to, in the order of the files' paths, so two groups that write the same files never hold one each
// while waiting for the other's. The settings must be those of a group, which keeps the files until it ends. A key whose scope can't be
// told is left to its write, which says why
func (c *Config) holdAll(keys []string) error {
	held := map[string]layer{}
	for _, key := range keys {
		store, err := c.store(key)
		if err != nil {
			continue
		}
		if f := fileOf(store); f != nil {
			held[f.path] = store
		}
	}
	for _, path := range slices.Sorted(maps.Keys(held)) {
		if _, err := c.holding(held[path]); err != nil {
			return err
		}
	}
	return nil
}

// Locks the scope's file for a write and returns the release. It does nothing for Remote Config or a file the group already holds
func (c *Config) holding(store layer) (func(), error) {
	f := fileOf(store)
	if f == nil {
		return func() {}, nil
	}
	return f.hold(c.batch)
}

// Locks the file in this process, then against other processes, waiting up to writeWait for each. A group locks it once and keeps it. A
// write made while the same goroutine already holds the file, such as a guard's write inside a plan, joins that hold instead of waiting
// on it
func (f *fileLayer) hold(b *batch) (func(), error) {
	if b != nil {
		b.mu.Lock()
		defer b.mu.Unlock()
		if _, ok := b.held[f]; ok {
			return func() {}, nil
		}
	}
	release, err := f.take()
	if err != nil {
		return nil, err
	}
	if b == nil {
		return release, nil
	}
	b.held[f] = release
	return func() {}, nil
}

// Takes the file for the calling goroutine and returns the release, which runs once: a goroutine that holds it already only counts one
// more hold. The first hold takes the in-process lock and then the lock beside the file, and the last release lets both go
func (f *fileLayer) take() (func(), error) {
	// An id that could not be read is 0, which never joins: two such goroutines can't be told apart
	me := goroutine()
	f.owning.Lock()
	if me != 0 && f.depth > 0 && f.owner == me {
		f.depth++
		f.owning.Unlock()
		return f.releaser(), nil
	}
	f.owning.Unlock()
	// The lock beside the file makes its folder, so a write into a named profile that is gone is refused before it is taken
	if err := f.gone(); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(writeWait)
	for !f.writing.TryLock() {
		if time.Now().After(deadline) {
			return nil, errors.New(f.path + " is locked by another settings change that did not finish in time.")
		}
		time.Sleep(writePoll)
	}
	unlock, err := fsx.Lock(context.Background(), fsx.LockPath(f.path), writeWait)
	if err != nil {
		f.writing.Unlock()
		return nil, err
	}
	f.owning.Lock()
	f.owner, f.depth, f.unlock = me, 1, unlock
	f.owning.Unlock()
	return f.releaser(), nil
}

// Release of one hold of the file, which does nothing when called again. The last hold lets go of both locks
func (f *fileLayer) releaser() func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			f.owning.Lock()
			f.depth--
			if f.depth > 0 {
				f.owning.Unlock()
				return
			}
			unlock := f.unlock
			f.owner, f.unlock = 0, nil
			f.owning.Unlock()
			unlock()
			f.writing.Unlock()
		})
	}
}

// Id of the calling goroutine, read from the first line of its stack ("goroutine 12 [running]:")
func goroutine() uint64 {
	var buf [64]byte
	head := buf[:runtime.Stack(buf[:], false)]
	head = bytes.TrimPrefix(head, []byte("goroutine "))
	if end := bytes.IndexByte(head, ' '); end > 0 {
		head = head[:end]
	}
	id, _ := strconv.ParseUint(string(head), 10, 64)
	return id
}
