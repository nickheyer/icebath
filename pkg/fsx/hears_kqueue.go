//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package fsx

// NameWatchHearsWrites is false here, because a kqueue name watch hears no write in place.
const NameWatchHearsWrites = false
