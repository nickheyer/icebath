//go:build freebsd || netbsd || openbsd || dragonfly

package terminal

import "golang.org/x/sys/unix"

// ioctl request to read terminal termios settings.
const termiosRequest = unix.TIOCGETA

const (
	// ptyIUTF8 is the input flag that makes erase remove a whole UTF-8 character; these systems have none.
	ptyIUTF8 = 0
	// ptyVdisable is the control character value that disables a control function.
	ptyVdisable byte = 0xff
	// ptyLinuxWords selects n_tty's word erase rule over the BSD one.
	ptyLinuxWords = false
)
