//go:build darwin

package terminal

import "golang.org/x/sys/unix"

// termiosRequest is the ioctl request code to read terminal attributes.
const termiosRequest = unix.TIOCGETA

const (
	// ptyIUTF8 is the input flag that makes erase remove a whole UTF-8 character.
	ptyIUTF8 = unix.IUTF8
	// ptyVdisable is the control character value that disables a control function.
	ptyVdisable byte = 0xff
	// ptyLinuxWords selects n_tty's word erase rule over the BSD one.
	ptyLinuxWords = false
)
