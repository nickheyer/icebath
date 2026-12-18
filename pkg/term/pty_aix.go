package term

import (
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// windowSizeSet converts x/sys/unix's sign-extended 64-bit TIOCSWINSZ constant back to a signed
// 32-bit int as expected by AIX ioctl: the low 31 bits less the weight of bit 31 when it is set.
const windowSizeSet = unix.TIOCSWINSZ&0x7fffffff - unix.TIOCSWINSZ&0x80000000

// dupFd duplicates fd with close-on-exec set, holding ForkLock because AIX lacks F_DUPFD_CLOEXEC.
func dupFd(fd int) (int, error) {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	again, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD, 0)
	if err != nil {
		return -1, err
	}
	unix.CloseOnExec(again)
	return again, nil
}

// OpenPty allocates a PTY master/slave pair via /dev/ptc on AIX, deriving the matching /dev/pts/<n>
// slave path from the master's minor device number.
func OpenPty() (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptc", os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	number := uint32(0)
	err = Control(master, func(fd int) error {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return err
		}
		number = unix.Minor(uint64(st.Rdev))
		return nil
	})
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	slave, err := os.OpenFile("/dev/pts/"+strconv.FormatUint(uint64(number), 10), os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	return repolled(master, "/dev/ptc"), slave, nil
}
