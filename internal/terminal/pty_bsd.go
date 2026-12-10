//go:build freebsd || netbsd || openbsd || dragonfly

package terminal

import "golang.org/x/sys/unix"

// ioctl request to read terminal termios settings.
const termiosRequest = unix.TIOCGETA
