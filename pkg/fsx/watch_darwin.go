//go:build darwin

package fsx

import "golang.org/x/sys/unix"

// watchOpen uses O_EVTONLY on macOS so watched descriptors do not block volume unmounting.
const watchOpen = unix.O_EVTONLY | unix.O_CLOEXEC | unix.O_NONBLOCK
