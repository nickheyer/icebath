//go:build linux || solaris || illumos || aix

package tty

import "golang.org/x/sys/unix"

// Termios ioctl request of this platform that reads the modes
const ioctlGetTermios = unix.TCGETS
