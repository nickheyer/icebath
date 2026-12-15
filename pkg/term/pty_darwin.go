package term

import (
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// OpenPty opens a PTY master and slave file pair via /dev/ptmx.
func OpenPty() (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	var name [128]byte
	err = Control(master, func(fd int) error {
		if err := ioctl(uintptr(fd), unix.TIOCPTYGRANT, 0); err != nil {
			return err
		}
		if err := ioctl(uintptr(fd), unix.TIOCPTYUNLK, 0); err != nil {
			return err
		}
		return ioctl(uintptr(fd), unix.TIOCPTYGNAME, uintptr(unsafe.Pointer(&name[0])))
	})
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	n := 0
	for n < len(name) && name[n] != 0 {
		n++
	}
	slave, err := os.OpenFile(string(name[:n]), os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	return repolled(master, "/dev/ptmx"), slave, nil
}

func ioctl(fd, req, arg uintptr) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, fd, req, arg)
	if errno != 0 {
		return errno
	}
	return nil
}
