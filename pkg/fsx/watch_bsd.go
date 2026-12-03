//go:build freebsd || netbsd || openbsd || dragonfly

package fsx

import "golang.org/x/sys/unix"

// watchOpen opens a path to watch its events.
const watchOpen = unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK
