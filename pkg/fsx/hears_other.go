//go:build !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package fsx

// NameWatchHearsWrites is true here, because a name watch hears writes in place through the folder.
const NameWatchHearsWrites = true
