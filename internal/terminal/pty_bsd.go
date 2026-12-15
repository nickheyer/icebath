//go:build freebsd || netbsd || openbsd || dragonfly

package terminal

import "golang.org/x/sys/unix"

// ioctl request to read terminal termios settings.
const termiosRequest = unix.TIOCGETA

// ptyWinsizeSet is the ioctl request code to set PTY window dimensions.
const ptyWinsizeSet = unix.TIOCSWINSZ

// ptyWerase is the termios Cc index for word erase.
const ptyWerase = unix.VWERASE

const (
	// ptyIUTF8 is the input flag that makes erase remove a whole UTF-8 character; these systems have none.
	ptyIUTF8 = 0
	// ptyVdisable is the control character value that disables a control function.
	ptyVdisable byte = 0xff
	// ptyLinuxWords selects n_tty's word erase rule over the BSD one.
	ptyLinuxWords = false
)
