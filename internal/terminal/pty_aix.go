package terminal

import "golang.org/x/sys/unix"

// termiosRequest is the ioctl request code to read terminal attributes on AIX.
const termiosRequest = unix.TCGETS

// ptyWinsizeSet is the ioctl request code to set PTY window dimensions. AIX defines TIOCSWINSZ sign-extended to 64 bits
// (0xffffffff80087467), which overflows a signed int, so the code is its low 32 bits read as a signed 32-bit number.
const ptyWinsizeSet = (unix.TIOCSWINSZ&0xffffffff ^ 1<<31) - 1<<31

// ptyWerase is the termios Cc index for word erase (named VWERSE on AIX).
const ptyWerase = unix.VWERSE

const (
	// ptyIUTF8 is 0 because AIX termios has no IUTF8 flag.
	ptyIUTF8 = 0
	// ptyVdisable is the control character value that disables a control function (_POSIX_VDISABLE on AIX).
	ptyVdisable byte = 0xff
	// ptyLinuxWords selects n_tty's word erase rule over the BSD rule.
	ptyLinuxWords = false
)
