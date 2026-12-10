//go:build freebsd || netbsd || openbsd || dragonfly

package fsx

import "golang.org/x/sys/unix"

// watchOpen opens a path in read-only non-blocking mode for kqueue event monitoring.
const watchOpen = unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK
