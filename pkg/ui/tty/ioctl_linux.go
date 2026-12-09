//go:build linux || solaris || illumos || aix

package tty

import "golang.org/x/sys/unix"

// ioctlGetTermios is the ioctl request that reads the termios modes on Linux, Solaris, illumos and AIX
const ioctlGetTermios = unix.TCGETS
