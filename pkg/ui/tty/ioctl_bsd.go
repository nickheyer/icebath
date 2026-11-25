//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package tty

import "golang.org/x/sys/unix"

// Termios ioctl request of this platform that reads the modes
const ioctlGetTermios = unix.TIOCGETA
