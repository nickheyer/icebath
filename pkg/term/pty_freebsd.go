package term

import (
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// OpenPty opens a PTY master and slave file pair via posix_openpt on FreeBSD.
func OpenPty() (*os.File, *os.File, error) {
	fd, _, errno := unix.Syscall(unix.SYS_POSIX_OPENPT, uintptr(os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC), 0, 0)
	if errno != 0 {
		return nil, nil, errno
	}
	unix.CloseOnExec(int(fd))
	n, err := unix.IoctlGetInt(int(fd), unix.TIOCGPTN)
	master := pollable(int(fd), "/dev/ptmx")
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	name := "/dev/pts/" + strconv.Itoa(n)
	slave, err := os.OpenFile(name, os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	return master, slave, nil
}
