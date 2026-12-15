//go:build linux || solaris || illumos || aix

package tty

import "golang.org/x/sys/unix"

// ioctlGetTermios is the termios read ioctl request code on Linux, Solaris, illumos, and AIX. The filename avoids a _linux suffix
// because Go restricts OS-suffixed filenames to that OS regardless of build tags.
const ioctlGetTermios = unix.TCGETS

// flushInput discards unread input bytes buffered on fd.
func flushInput(fd int) error {
	return unix.IoctlSetInt(fd, unix.TCFLSH, unix.TCIFLUSH)
}
