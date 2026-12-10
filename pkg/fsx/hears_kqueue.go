//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package fsx

// NameWatchHearsWrites is false on kqueue platforms because name watches do not detect in-place writes.
const NameWatchHearsWrites = false
