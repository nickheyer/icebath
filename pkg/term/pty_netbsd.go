package term

import (
	"golang.org/x/sys/unix"
)

// TIOCPTMGET ioctl numbers for current long-path device names and older 16-byte names.
const (
	ptmGetLong  = 0x48087446
	ptmGetShort = 0x40287446
)

// ptmPair allocates a PTY from /dev/ptm descriptor fd. unix.IoctlGetPtmget provides a buffer sized
// for the long layout, which fits both replies (the short layout packs both 16-byte names into the
// first 32 bytes of Cn).
func ptmPair(fd int) (ends, error) {
	if pm, err := unix.IoctlGetPtmget(fd, ptmGetLong); err == nil {
		return ends{
			master: int(pm.Cfd),
			slave:  int(pm.Sfd),
			mname:  unix.ByteSliceToString(pm.Cn[:]),
			sname:  unix.ByteSliceToString(pm.Sn[:]),
		}, nil
	}
	pm, err := unix.IoctlGetPtmget(fd, ptmGetShort)
	if err != nil {
		return ends{}, err
	}
	return ends{
		master: int(pm.Cfd),
		slave:  int(pm.Sfd),
		mname:  unix.ByteSliceToString(pm.Cn[:16]),
		sname:  unix.ByteSliceToString(pm.Cn[16:32]),
	}, nil
}
