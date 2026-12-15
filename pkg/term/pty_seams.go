//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly || solaris

package term

import "golang.org/x/sys/unix"

// windowSizeSet is the ioctl request code that updates terminal dimensions.
const windowSizeSet = unix.TIOCSWINSZ

// dupFd duplicates fd with close-on-exec set atomically.
func dupFd(fd int) (int, error) {
	return unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
}
