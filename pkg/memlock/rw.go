package memlock

import (
	"fmt"
	"sync"
)

// RW is a reader/writer lock for in-memory state that tracks owning goroutines and acquisition sites for Check. A zero RW is ready to use
// and must not be copied after first use.
type RW struct {
	state
	mu sync.RWMutex
}

// NewRW returns an unlocked RW with the given name.
func NewRW(name string) *RW {
	return &RW{state: state{name: name}}
}

// Lock acquires the write lock and records the caller goroutine and site.
// A goroutine must not call Lock while owning a write or read lock on l, even if another goroutine will release it.
func (l *RW) Lock() {
	pc, g := site(), goid()
	checkSelfWriteLock(&l.state, g)
	l.mu.Lock()
	took(&l.state, g, pc, false)
}

// TryLock acquires the write lock without blocking and reports whether it succeeded.
func (l *RW) TryLock() bool {
	pc, g := site(), goid()
	if !l.mu.TryLock() {
		return false
	}
	took(&l.state, g, pc, false)
	return true
}

// Unlock releases the write lock, panicking if not write-locked.
func (l *RW) Unlock() {
	if release(&l.state, 0) {
		l.mu.Unlock()
	}
}

// RLock acquires a read lock and records the caller goroutine and site.
// A goroutine must not call RLock while owning the write lock on l, even if another goroutine will release it.
func (l *RW) RLock() {
	l.rlock(site())
}

// rlock acquires a read lock and records pc.
func (l *RW) rlock(pc uintptr) {
	g := goid()
	checkSelfLock(&l.state, g)
	l.mu.RLock()
	took(&l.state, g, pc, true)
}

// TryRLock acquires a read lock without blocking and reports whether it succeeded.
func (l *RW) TryRLock() bool {
	pc, g := site(), goid()
	if !l.mu.TryRLock() {
		return false
	}
	took(&l.state, g, pc, true)
	return true
}

// RUnlock releases a read lock and closes the matching read section, panicking if no read locks are active.
func (l *RW) RUnlock() {
	unread(&l.state, goid())
	l.mu.RUnlock()
}

// RLocker returns a sync.Locker for read locks on l.
func (l *RW) RLocker() sync.Locker {
	return reader{l}
}

// Locked reports whether the lock is write-locked or read-locked.
func (l *RW) Locked() bool {
	tracks.Lock()
	defer tracks.Unlock()
	return l.depth > 0 || l.readers > 0
}

// String returns a human-readable lock status.
func (l *RW) String() string {
	tracks.Lock()
	depth, readers, name := l.depth, l.readers, l.name
	tracks.Unlock()
	switch {
	case depth > 0:
		return fmt.Sprintf("memlock %q locked", name)
	case readers > 0:
		return fmt.Sprintf("memlock %q read-locked %d times", name, readers)
	}
	return fmt.Sprintf("memlock %q unlocked", name)
}

// reader implements sync.Locker for RW read locks.
type reader struct {
	l *RW
}

// Lock acquires a read lock.
func (r reader) Lock() {
	r.l.rlock(site())
}

// Unlock releases a read lock.
func (r reader) Unlock() {
	r.l.RUnlock()
}

// unread closes a read section on l, panicking if no read locks are active.
func unread(l *state, g int64) {
	tracks.Lock()
	defer tracks.Unlock()
	if l.readers == 0 {
		panic(fmt.Sprintf("memlock: read unlock of unlocked lock %q", l.name))
	}
	l.readers--
	if drop(l, g, true) {
		return
	}
	for other := range tracks.by {
		if drop(l, other, true) {
			return
		}
	}
}
