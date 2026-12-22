//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly || solaris

package pty

import "golang.org/x/sys/unix"

// dupFd duplicates fd with close-on-exec set atomically.
func dupFd(fd int) (int, error) {
	return unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
}
