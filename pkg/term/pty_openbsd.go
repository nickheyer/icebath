package term

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// ptmGet is the OpenBSD PTMGET ioctl constant from sys/tty.h.
const ptmGet = 0x40287401

// ptmget matches OpenBSD's struct ptmget from sys/tty.h.
type ptmget struct {
	cfd, sfd int32
	cn, sn   [16]byte
}

// ptmPair allocates a PTY from /dev/ptm descriptor fd. The pointer must be passed through a typed
// x/sys/unix ioctl wrapper rather than as a uintptr to unix.Syscall so stack growth cannot leave
// the kernel writing to freed memory. IoctlSetWinsize forwards the pointer directly to ioctl.
func ptmPair(fd int) (ends, error) {
	var pm ptmget
	if err := unix.IoctlSetWinsize(fd, ptmGet, (*unix.Winsize)(unsafe.Pointer(&pm))); err != nil {
		return ends{}, err
	}
	return ends{
		master: int(pm.cfd),
		slave:  int(pm.sfd),
		mname:  unix.ByteSliceToString(pm.cn[:]),
		sname:  unix.ByteSliceToString(pm.sn[:]),
	}, nil
}
