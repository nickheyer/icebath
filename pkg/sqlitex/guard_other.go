//go:build !linux && !darwin && !windows && !freebsd && !netbsd && !openbsd && !dragonfly

package sqlitex

// Guarded reports false because this platform lacks OFD locks or SQLite-compatible flock.
func Guarded() bool { return false }

// OwnDescriptors reports false because this platform cannot enumerate open descriptors.
func OwnDescriptors() ([]Descriptor, bool) { return nil, false }

// guardLock is a no-op returning an empty lock map on unsupported platforms.
func guardLock(string) (map[guardFile]guardSpan, error) { return map[guardFile]guardSpan{}, nil }

// guardUnlock is a no-op on unsupported platforms.
func guardUnlock(map[guardFile]guardSpan) error { return nil }
