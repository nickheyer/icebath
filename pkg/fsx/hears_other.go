//go:build !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package fsx

// NameWatchHearsWrites is true because directory watches report in-place file writes on this platform.
const NameWatchHearsWrites = true
