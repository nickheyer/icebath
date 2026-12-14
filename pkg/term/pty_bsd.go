//go:build netbsd || openbsd || dragonfly

package term

import (
	"errors"
	"os"
	"runtime"
	"strconv"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	openbsdPtmGet       = 0x40287401
	netbsdPtmGet        = 0x48087446
	netbsdPtmGetShort   = 0x40287446
	dragonflyIsPtMaster = 0x20007455
)

// OpenPty opens a PTY master and slave file pair via /dev/ptm, /dev/ptmx, or classic BSD PTY devices.
func OpenPty() (*os.File, *os.File, error) {
	if master, slave, ok := openPtm(); ok {
		return master, slave, nil
	}
	if master, slave, ok := openDragonflyPtmx(); ok {
		return master, slave, nil
	}
	const letters = "pqrstuvwxyzabcdePQRSTUVWXYZABCDE"
	const digits = "0123456789abcdefghijklmnopqrstuv"
	for i := 0; i < len(letters); i++ {
		for j := 0; j < len(digits); j++ {
			suffix := string([]byte{letters[i], digits[j]})
			master, err := os.OpenFile("/dev/pty"+suffix, os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
			if err != nil {
				continue
			}
			slave, err := os.OpenFile("/dev/tty"+suffix, os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
			if err != nil {
				master.Close()
				continue
			}
			return master, slave, nil
		}
	}
	return nil, nil, errors.New("term: no available pty devices")
}

// openPtm allocates a master/slave pair through /dev/ptm on OpenBSD and NetBSD using libc-backed ioctl wrappers.
func openPtm() (*os.File, *os.File, bool) {
	var reqs []uint
	switch runtime.GOOS {
	case "openbsd":
		reqs = []uint{openbsdPtmGet}
	case "netbsd":
		reqs = []uint{netbsdPtmGet, netbsdPtmGetShort}
	default:
		return nil, nil, false
	}
	ptm, err := os.OpenFile("/dev/ptm", os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, false
	}
	defer ptm.Close()
	var buf [2056]byte
	for _, req := range reqs {
		err := unix.IoctlSetInt(int(ptm.Fd()), req, int(uintptr(unsafe.Pointer(&buf[0]))))
		runtime.KeepAlive(&buf)
		if err != nil {
			continue
		}
		cfd := int(*(*int32)(unsafe.Pointer(&buf[0])))
		sfd := int(*(*int32)(unsafe.Pointer(&buf[4])))
		unix.CloseOnExec(cfd)
		unix.CloseOnExec(sfd)
		return os.NewFile(uintptr(cfd), "pty-master"), os.NewFile(uintptr(sfd), "pty-slave"), true
	}
	return nil, nil, false
}

// openDragonflyPtmx allocates a master/slave pair through cloning /dev/ptmx on DragonFlyBSD.
func openDragonflyPtmx() (*os.File, *os.File, bool) {
	if runtime.GOOS != "dragonfly" {
		return nil, nil, false
	}
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, false
	}
	var st unix.Stat_t
	if unix.IoctlSetInt(int(master.Fd()), dragonflyIsPtMaster, 0) != nil || unix.Fstat(int(master.Fd()), &st) != nil {
		master.Close()
		return nil, nil, false
	}
	name := "/dev/pts/" + strconv.FormatUint(uint64(unix.Minor(uint64(st.Rdev))), 10)
	slave, err := os.OpenFile(name, os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		master.Close()
		return nil, nil, false
	}
	return master, slave, true
}
