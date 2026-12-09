//go:build !linux && !darwin && !windows && !freebsd && !netbsd && !openbsd && !dragonfly

package sqlitex

// Guarded reports whether the guard can lock on this system. This system offers neither an open file description lock nor a flock that
// SQLite's record locks respect, so Hold leaves every Guard unchanged here
func Guarded() bool { return false }

// OwnDescriptors reports false: this system has no way to list the descriptors a process has open
func OwnDescriptors() ([]Descriptor, bool) { return nil, false }

// guardLock returns an empty set of locks, because Hold never calls it on a system the guard can't lock
func guardLock(string) (map[guardFile]guardSpan, error) { return map[guardFile]guardSpan{}, nil }

// guardUnlock returns nil, because guardLock never takes a lock here
func guardUnlock(map[guardFile]guardSpan) error { return nil }
