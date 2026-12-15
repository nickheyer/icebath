//go:build netbsd || openbsd || dragonfly

package term

import (
	"errors"
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

// ends is one PTY as raw descriptors, both blocking and both marked close-on-exec, with the device names they answer to
type ends struct {
	master, slave int
	mname, sname  string
}

// hangup remembers whether this kernel's poll filter for a PTY master fires when the slave side closes, once a spare PTY has shown it
var hangup struct {
	sync.Mutex
	shown, polled bool
}

// OpenPty allocates a PTY master/slave pair. The master uses Go's netpoller only when kqueue
// reports slave hangup (hangupPolled), otherwise staying in blocking mode. The slave stays blocking
// because child processes inherit it.
func OpenPty() (*os.File, *os.File, error) {
	e, err := allocate()
	if err != nil {
		return nil, nil, err
	}
	slave := os.NewFile(uintptr(e.slave), e.sname)
	if hangupPolled() {
		return pollable(e.master, e.mname), slave, nil
	}
	return os.NewFile(uintptr(e.master), e.mname), slave, nil
}

// allocate returns one PTY from the system's own allocator, or the first free pair of classic devices where that allocator is missing.
func allocate() (ends, error) {
	if e, ok := native(); ok {
		return e, nil
	}
	const letters = "pqrstuvwxyzabcdePQRSTUVWXYZABCDE"
	const digits = "0123456789abcdefghijklmnopqrstuv"
	for i := range len(letters) {
		for j := range len(digits) {
			suffix := string([]byte{letters[i], digits[j]})
			master, err := open("/dev/pty" + suffix)
			if err != nil {
				continue
			}
			slave, err := open("/dev/tty" + suffix)
			if err != nil {
				unix.Close(master)
				continue
			}
			return ends{master: master, slave: slave, mname: "/dev/pty" + suffix, sname: "/dev/tty" + suffix}, nil
		}
	}
	return ends{}, errors.New("No free PTY device available on this system. Close an unused terminal session and try again.")
}

// open opens the PTY device at path for reading and writing, closed on exec and without making it the controlling terminal.
func open(path string) (int, error) {
	for {
		fd, err := unix.Open(path, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
		if err != unix.EINTR {
			return fd, err
		}
	}
}

// hangupPolled probes a temporary PTY with kqueue EVFILT_READ to check whether closing the slave
// wakes Go's netpoller. Kernels where EVFILT_READ stays silent on hangup would deadlock polled
// readers after session exit, so masters remain blocking there.
func hangupPolled() bool {
	hangup.Lock()
	defer hangup.Unlock()
	if hangup.shown {
		return hangup.polled
	}
	e, err := allocate()
	if err != nil {
		return false
	}
	defer unix.Close(e.master)
	// Kqueue descriptors are not inherited across fork, so close-on-exec is unnecessary.
	kq, err := unix.Kqueue()
	if err != nil {
		unix.Close(e.slave)
		return false
	}
	defer unix.Close(kq)
	var watch unix.Kevent_t
	unix.SetKevent(&watch, e.master, unix.EVFILT_READ, unix.EV_ADD|unix.EV_CLEAR)
	_, err = kevent(kq, []unix.Kevent_t{watch}, nil)
	unix.Close(e.slave)
	if err != nil {
		return false
	}
	n, err := kevent(kq, nil, make([]unix.Kevent_t, 1))
	if err != nil {
		return false
	}
	hangup.shown, hangup.polled = true, n > 0
	return hangup.polled
}

// kevent applies changes to the queue kq and collects the events that already wait on it, without waiting for more.
func kevent(kq int, changes, events []unix.Kevent_t) (int, error) {
	for {
		n, err := unix.Kevent(kq, changes, events, &unix.Timespec{})
		if err != unix.EINTR {
			return n, err
		}
	}
}
