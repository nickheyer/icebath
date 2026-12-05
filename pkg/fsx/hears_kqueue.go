//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package fsx

// NameWatchHearsWrites is false here, because a kqueue name watch does not detect in-place writes.
const NameWatchHearsWrites = false
