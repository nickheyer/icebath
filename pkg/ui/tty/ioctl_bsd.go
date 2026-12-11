//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package tty

import "golang.org/x/sys/unix"

// ioctlGetTermios is the ioctl request code for reading termios on macOS and BSD.
const ioctlGetTermios = unix.TIOCGETA

// flushRead is FREAD from sys/fcntl.h, the TIOCFLUSH flag that selects the input queue.
const flushRead = 1

// flushInput discards the bytes the terminal received on fd that nothing has read yet.
func flushInput(fd int) error {
	return unix.IoctlSetPointerInt(fd, unix.TIOCFLUSH, flushRead)
}
