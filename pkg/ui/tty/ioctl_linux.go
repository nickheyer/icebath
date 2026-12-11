//go:build linux || solaris || illumos || aix

package tty

import "golang.org/x/sys/unix"

// ioctlGetTermios is the ioctl request code for reading termios on Linux, Solaris, illumos, and AIX.
const ioctlGetTermios = unix.TCGETS

// flushInput discards the bytes the terminal received on fd that nothing has read yet.
func flushInput(fd int) error {
	return unix.IoctlSetInt(fd, unix.TCFLSH, unix.TCIFLUSH)
}
