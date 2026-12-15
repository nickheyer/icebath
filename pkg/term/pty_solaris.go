package term

import (
	"os"
	"os/user"
	"runtime"
	"strconv"
	"unsafe"

	"golang.org/x/sys/unix"
)

// STREAMS ioctl constants from sys/stropts.h and PTY master driver ioctls from sys/ptms.h
// (not exported by x/sys/unix).
const (
	streamPush = 'S'<<8 | 0o2  // I_PUSH: push a STREAMS module onto the stream
	streamStr  = 'S'<<8 | 0o10 // I_STR: send a driver-specific ioctl
	streamFind = 'S'<<8 | 0o13 // I_FIND: check whether a module is on the stream
	ptmIs      = 'P'<<8 | 1    // ISPTM: verify fd is a PTY master
	ptmUnlock  = 'P'<<8 | 2    // UNLKPT: unlock the slave device
	ptmOwner   = 'P'<<8 | 5    // OWNERPT: set slave owner and group
)

// ptOwner matches the C pt_own_t payload passed to ptmOwner.
type ptOwner struct {
	uid, gid int32
}

// lineModules are the STREAMS modules required for terminal line discipline on a Solaris/illumos PTY slave.
var lineModules = []string{"ptem", "ldterm", "ttcompat"}

// OpenPty opens a PTY master/slave pair via /dev/ptmx on Solaris and illumos, replicating libc's
// grantpt, unlockpt, and ptsname directly via STREAMS ioctls and pushing any missing line modules.
func OpenPty() (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	number := uint64(0)
	err = Control(master, func(fd int) error {
		// Verify this is a PTY master and derive the slave number from its minor device number.
		if _, err := unix.IoctlSetStrioctlRetInt(fd, streamStr, &unix.Strioctl{Cmd: ptmIs}); err != nil {
			return err
		}
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return err
		}
		number = uint64(st.Rdev) & 0xffffffff
		// Set ownership to the current user and tty group. Ignore failure here because some kernels
		// assign slave ownership automatically when the master opens, so opening the slave decides.
		own := ptOwner{uid: int32(os.Getuid()), gid: int32(ttyGroup())}
		_, _ = unix.IoctlSetStrioctlRetInt(fd, streamStr, &unix.Strioctl{Cmd: ptmOwner, Len: int32(unsafe.Sizeof(own)),
			Dp: (*int8)(unsafe.Pointer(&own))})
		_, err := unix.IoctlSetStrioctlRetInt(fd, streamStr, &unix.Strioctl{Cmd: ptmUnlock})
		return err
	})
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	slave, err := os.OpenFile("/dev/pts/"+strconv.FormatUint(number, 10), os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	if err := Control(slave, lined); err != nil {
		master.Close()
		slave.Close()
		return nil, nil, err
	}
	return repolled(master, "/dev/ptmx"), slave, nil
}

// ttyGroup returns the "tty" group GID, or the current process's GID if no tty group exists.
func ttyGroup() int {
	if group, err := user.LookupGroup("tty"); err == nil {
		if id, err := strconv.Atoi(group.Gid); err == nil {
			return id
		}
	}
	return os.Getgid()
}

// lined pushes any missing terminal STREAMS modules onto PTY slave fd. Newer kernels auto-push
// them on open, and pushing a module twice corrupts terminal I/O.
func lined(fd int) error {
	for _, module := range lineModules {
		name := append([]byte(module), 0)
		// I_FIND takes a NUL-terminated string pointer and returns 1 if present, so pin the slice for the ioctl.
		var pin runtime.Pinner
		pin.Pin(&name[0])
		found, err := unix.IoctlSetIntRetInt(fd, streamFind, int(uintptr(unsafe.Pointer(&name[0]))))
		pin.Unpin()
		if err != nil {
			return err
		}
		if found == 1 {
			continue
		}
		if err := unix.IoctlSetString(fd, streamPush, module); err != nil {
			return err
		}
	}
	return nil
}
