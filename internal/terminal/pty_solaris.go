package terminal

import "golang.org/x/sys/unix"

// termiosRequest is the ioctl request code to read terminal attributes on Solaris and illumos.
const termiosRequest = unix.TCGETS

// ptyWinsizeSet is the ioctl request code to set PTY window dimensions.
const ptyWinsizeSet = unix.TIOCSWINSZ

// ptyWerase is the termios Cc index for word erase.
const ptyWerase = unix.VWERASE

const (
	// ptyIUTF8 is 0 because Solaris and illumos termios have no IUTF8 flag.
	ptyIUTF8 = 0
	// ptyVdisable is the control character value that disables a control function (_POSIX_VDISABLE on Solaris/illumos).
	ptyVdisable byte = 0
	// ptyLinuxWords selects n_tty's word erase rule over the BSD rule.
	ptyLinuxWords = false
)
