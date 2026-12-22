//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly || solaris || aix

package pty

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Control invokes fn on f's file descriptor via SyscallConn without switching f to blocking mode.
// Calling os.File.Fd would force blocking mode permanently, preventing Close from interrupting a
// blocked read on a quiet PTY master.
func Control(f *os.File, fn func(fd int) error) error {
	raw, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var failed error
	if err := raw.Control(func(fd uintptr) { failed = fn(int(fd)) }); err != nil {
		return err
	}
	return failed
}

// pollable wraps raw PTY master descriptor fd in a netpoller-backed *os.File so Close unblocks
// pending reads. If the OS poller rejects fd, it reverts fd to blocking mode because unpolled
// non-blocking reads fail immediately.
func pollable(fd int, name string) *os.File {
	_ = unix.SetNonblock(fd, true)
	f := os.NewFile(uintptr(fd), name)
	if !polled(f) {
		_ = unix.SetNonblock(fd, false)
	}
	return f
}

// polled reports whether f is registered with Go's netpoller (only polled files accept deadlines).
func polled(f *os.File) bool {
	return f.SetReadDeadline(time.Time{}) == nil
}

// repolled returns master unchanged if already netpoller-backed, or duplicates it into a fresh
// pollable *os.File once the slave side exists and closes the original master.
func repolled(master *os.File, name string) *os.File {
	if polled(master) {
		return master
	}
	again := -1
	err := Control(master, func(fd int) error {
		var err error
		again, err = dupFd(fd)
		return err
	})
	if err != nil || again < 0 {
		return master
	}
	master.Close()
	return pollable(again, name)
}
