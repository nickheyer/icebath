//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package tty

import "golang.org/x/sys/unix"

// ioctlGetTermios is the ioctl request that reads the termios modes on macOS and the BSD systems
const ioctlGetTermios = unix.TIOCGETA
