//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly || solaris || aix

package term

import (
	"bytes"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestCloseHangsUpSessionWhileReadWaits(t *testing.T) {
	// If the test runner started with SIGHUP ignored, catch it temporarily so exec resets SIGHUP to SIG_DFL in the child shell.
	if signal.Ignored(syscall.SIGHUP) {
		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		t.Cleanup(func() { signal.Stop(hup) })
	}

	p, err := StartProcess(Command{
		Path: "/bin/sh",
		Args: []string{"-c", `trap "exit 7" HUP; printf ready; sleep 30 & wait`},
	}, 80, 24)
	if err != nil {
		t.Fatalf("StartProcess failed: %v", err)
	}

	ready := make(chan struct{})
	var markReady sync.Once
	readErr := make(chan error, 1)
	go func() {
		var seen bytes.Buffer
		buf := make([]byte, 256)
		for {
			n, err := p.Read(buf)
			if n > 0 {
				seen.Write(buf[:n])
				if bytes.Contains(seen.Bytes(), []byte("ready")) {
					markReady.Do(func() { close(ready) })
				}
			}
			if err != nil {
				readErr <- err
				return
			}
		}
	}()

	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		p.Close()
		t.Fatal("shell did not become ready")
	}

	// Give the reader goroutine a moment to park inside the next Read call.
	time.Sleep(25 * time.Millisecond)

	start := time.Now()
	p.Close()
	elapsed := time.Since(start)
	if elapsed >= closeGrace {
		t.Fatalf("Close took %v, want well under %v", elapsed, closeGrace)
	}
	if got := p.Exit(); got.Code != 7 {
		t.Fatalf("Exit() = %+v, want Code 7 from HUP trap", got)
	}
	select {
	case err := <-readErr:
		if err == nil {
			t.Fatal("Read returned nil error after Close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Read goroutine did not unblock after Close")
	}
	if err := p.Resize(80, 24); err == nil {
		t.Fatal("Resize after Close succeeded, want error")
	}
}

func TestOpenPtyPollingAndClosedControl(t *testing.T) {
	master, slave, err := OpenPty()
	if err != nil {
		t.Fatalf("OpenPty failed: %v", err)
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
	if err := setSize(master, 80, 24); err == nil {
		t.Fatal("setSize on closed master succeeded, want error")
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
