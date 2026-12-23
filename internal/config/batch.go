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

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// writeWait is the maximum time a write waits for a concurrent write to the same settings file.
const writeWait = 10 * time.Second

// writePoll is the retry interval while waiting for an in-process file lock.
const writePoll = 20 * time.Millisecond

// batch acquires file locks across multiple settings writes so concurrent writes cannot interleave.
type batch struct {
	mu   sync.Mutex
	held map[*fileLayer]func()
}

// end releases every file lock in the batch.
func (b *batch) end() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, release := range b.held {
		release()
	}
	clear(b.held)
}

// together returns a Config with writes serialized under a batch lock until the returned cleanup function runs.
func (c *Config) together() (*Config, func()) {
	if c.batch != nil {
		return c, func() {}
	}
	b := &batch{held: map[*fileLayer]func(){}}
	joined := *c
	joined.batch = b
	return &joined, b.end
}

// fileOf returns the underlying *fileLayer for store, or nil for Remote Config.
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

// holdAll acquires locks for all target files in sorted path order to prevent deadlocks across concurrent batches.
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

// holding locks the target file for a write and returns an unlock function, or a no-op for Remote Config or an already-locked file.
func (c *Config) holding(store layer) (func(), error) {
	f := fileOf(store)
	if f == nil {
		return func() {}, nil
	}
	return f.hold(c.batch)
}

// hold acquires both in-process and cross-process locks for f. Reentrant calls on the same goroutine join the existing lock.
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

// take acquires the file lock for the calling goroutine and returns an idempotent release function.
func (f *fileLayer) take() (func(), error) {
	// Goroutine ID 0 indicates lookup failure and never joins an existing lock.
	me := goroutine()
	f.owning.Lock()
	if me != 0 && f.depth > 0 && f.owner == me {
		f.depth++
		f.owning.Unlock()
		return f.releaser(), nil
	}
	f.owning.Unlock()
	// Verifies the profile exists before creating the lock file, which would recreate a deleted directory.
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

// releaser returns an idempotent unlock function that releases both locks when the lock depth reaches zero.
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

// goroutine returns the calling goroutine's ID from its stack header, or 0 on failure.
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
