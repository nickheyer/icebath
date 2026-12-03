//go:build darwin

package fsx

import "golang.org/x/sys/unix"

// watchOpen opens a path only for its events, so the open descriptor does not block unmounting the volume.
const watchOpen = unix.O_EVTONLY | unix.O_CLOEXEC | unix.O_NONBLOCK
