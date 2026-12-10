//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package tty

import "golang.org/x/sys/unix"

// ioctlGetTermios is the ioctl request code for reading termios on macOS and BSD.
const ioctlGetTermios = unix.TIOCGETA
