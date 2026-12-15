package terminal

import "golang.org/x/sys/unix"

// termiosRequest is the ioctl request code to read terminal attributes on AIX.
const termiosRequest = unix.TCGETS

// ptyWinsizeSet is the ioctl request code to set PTY window dimensions.
// AIX defines TIOCSWINSZ sign-extended to 64 bits (0xffffffff80087467), which overflows signed int directly.
var ptyWinsizeSet = func() int {
	low := uint32(unix.TIOCSWINSZ & 0xffffffff)
	return int(int32(low))
}()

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
