package memlock

import (
	"fmt"
	"sync"
)

// RW is a reader/writer lock for in-memory state. It records every goroutine that holds it for writing or for reading, and the code
// that took each lock, so that Check can report storage I/O by a holder. Any goroutine may release a read lock or the write lock,
// like sync.RWMutex. The zero RW is an unnamed, unlocked lock. An RW must not be copied after first use
type RW struct {
	state
	mu sync.RWMutex
}

// NewRW returns an unlocked RW with the given name, which begins each section that the lock records
func NewRW(name string) *RW {
	return &RW{state: state{name: name}}
}

// Lock takes the lock for writing and records the calling goroutine and the code that called Lock. It waits while another goroutine
// holds the lock
func (l *RW) Lock() {
	pc, g := site(), goid()
	l.mu.Lock()
	took(&l.state, g, pc, false)
}

// TryLock takes the lock for writing when no goroutine holds it, and reports whether it did
func (l *RW) TryLock() bool {
	pc, g := site(), goid()
	if !l.mu.TryLock() {
		return false
	}
	took(&l.state, g, pc, false)
	return true
}

// Unlock releases the write lock. It panics when the lock is not locked for writing, and the panic leaves the lock and its records
// unchanged
func (l *RW) Unlock() {
	if release(&l.state, 0) {
		l.mu.Unlock()
	}
}

// RLock takes the lock for reading and records the calling goroutine and the code that called RLock. It waits while a goroutine
// holds the lock for writing
func (l *RW) RLock() {
	l.rlock(site())
}

// rlock takes a read lock for the code at pc
func (l *RW) rlock(pc uintptr) {
	g := goid()
	l.mu.RLock()
	took(&l.state, g, pc, true)
}

// TryRLock takes the lock for reading when no goroutine holds it for writing, and reports whether it did
func (l *RW) TryRLock() bool {
	pc, g := site(), goid()
	if !l.mu.TryRLock() {
		return false
	}
	took(&l.state, g, pc, true)
	return true
}

// RUnlock releases one read lock and closes a read section: the last read section that the calling goroutine opened on the lock,
// otherwise a read section from another goroutine, since any goroutine may release a read lock. It panics when the lock has no read
// locks, and the panic leaves the lock and its records unchanged
func (l *RW) RUnlock() {
	unread(&l.state, goid())
	l.mu.RUnlock()
}

// RLocker returns a sync.Locker that takes and releases read locks on the lock
func (l *RW) RLocker() sync.Locker {
	return reader{l}
}

// Locked reports whether a goroutine holds the lock for writing or for reading
func (l *RW) Locked() bool {
	tracks.Lock()
	defer tracks.Unlock()
	return l.depth > 0 || l.readers > 0
}

// String returns the lock name and state for debugging, such as memlock "routes" read-locked 2 times
func (l *RW) String() string {
	tracks.Lock()
	depth, readers := l.depth, l.readers
	tracks.Unlock()
	switch {
	case depth > 0:
		return fmt.Sprintf("memlock %q locked", l.name)
	case readers > 0:
		return fmt.Sprintf("memlock %q read-locked %d times", l.name, readers)
	}
	return fmt.Sprintf("memlock %q unlocked", l.name)
}

// reader is the sync.Locker that RLocker returns
type reader struct {
	l *RW
}

// Lock takes a read lock for the code that called Lock
func (r reader) Lock() {
	r.l.rlock(site())
}

// Unlock releases a read lock
func (r reader) Unlock() {
	r.l.RUnlock()
}

// unread closes a read section on l: the last read section that goroutine g opened on l, otherwise a read section from another
// goroutine. It panics before it changes anything when l has no read locks
func unread(l *state, g int64) {
	tracks.Lock()
	defer tracks.Unlock()
	if l.readers == 0 {
		panic(fmt.Sprintf("memlock: read unlock of lock %q, which has no read locks", l.name))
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
