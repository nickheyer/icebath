//go:build darwin

package terminal

import "golang.org/x/sys/unix"

// termiosRequest is the ioctl request code to read terminal attributes.
const termiosRequest = unix.TIOCGETA
