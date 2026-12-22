//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly || solaris || aix

package pty

import (
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestOpenPollingAndClosedControl(t *testing.T) {
	master, slave, err := Open()
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer slave.Close()

	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		if err := master.SetReadDeadline(time.Now()); err != nil {
			master.Close()
			t.Fatalf("master.SetReadDeadline failed on %s: %v", runtime.GOOS, err)
		}
		_ = master.SetReadDeadline(time.Time{})
	}

	if err := master.Close(); err != nil {
		t.Fatalf("master.Close failed: %v", err)
	}
	called := false
	if err := Control(master, func(int) error {
		called = true
		return nil
	}); err == nil {
		t.Fatal("Control on closed file succeeded, want error")
	}
	if called {
		t.Fatal("Control invoked callback on closed file")
	}
}

func TestPollableRestoresBlockingForUnpolledFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "regular.txt")
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC, 0o600)
	if err != nil {
		t.Fatalf("unix.Open failed: %v", err)
	}
	f := pollable(fd, path)
	defer f.Close()

	if polled(f) {
		if runtime.GOOS == "linux" {
			t.Fatal("expected Linux runtime poller to reject a regular file")
		}
		t.Skip("runtime poller accepted regular file on this OS")
	}

	var flags int
	if err := Control(f, func(raw int) error {
		var fcntlErr error
		flags, fcntlErr = unix.FcntlInt(uintptr(raw), unix.F_GETFL, 0)
		return fcntlErr
	}); err != nil {
		t.Fatalf("F_GETFL failed: %v", err)
	}
	if flags&unix.O_NONBLOCK != 0 {
		t.Fatalf("unpolled file left in non-blocking mode (flags=%#x)", flags)
	}
}
