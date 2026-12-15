//go:build netbsd || openbsd || dragonfly

package term

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestOpenPtyDescriptorsAreClosedOnExec(t *testing.T) {
	raw, err := allocate()
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}
	defer unix.Close(raw.master)
	defer unix.Close(raw.slave)
	for name, fd := range map[string]int{"master": raw.master, "slave": raw.slave} {
		flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
		if err != nil {
			t.Fatalf("allocate %s F_GETFD failed: %v", name, err)
		}
		if flags&unix.FD_CLOEXEC == 0 {
			t.Errorf("allocate %s fd %d lacks FD_CLOEXEC", name, fd)
		}
	}

	master, slave, err := OpenPty()
	if err != nil {
		t.Fatalf("OpenPty failed: %v", err)
	}
	defer master.Close()
	defer slave.Close()
	for name, f := range map[string]*os.File{"master": master, "slave": slave} {
		var flags int
		if err := Control(f, func(fd int) error {
			var fcntlErr error
			flags, fcntlErr = unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
			return fcntlErr
		}); err != nil {
			t.Fatalf("OpenPty %s F_GETFD failed: %v", name, err)
		}
		if flags&unix.FD_CLOEXEC == 0 {
			t.Errorf("OpenPty %s lacks FD_CLOEXEC", name)
		}
	}
}

func TestOpenPtyPairCarriesBytes(t *testing.T) {
	master, slave, err := OpenPty()
	if err != nil {
		t.Fatalf("OpenPty failed: %v", err)
	}
	defer master.Close()
	defer slave.Close()

	var mfd, sfd int
	if err := Control(master, func(fd int) error { mfd = fd; return nil }); err != nil {
		t.Fatalf("master Control failed: %v", err)
	}
	if err := Control(slave, func(fd int) error { sfd = fd; return nil }); err != nil {
		t.Fatalf("slave Control failed: %v", err)
	}
	if mfd <= 2 || sfd <= 2 || mfd == sfd {
		t.Fatalf("unexpected PTY descriptors: master=%d slave=%d", mfd, sfd)
	}

	if _, err := master.Write([]byte("x\n")); err != nil {
		t.Fatalf("master.Write failed: %v", err)
	}
	line, err := bufio.NewReader(slave).ReadString('\n')
	if err != nil || !strings.Contains(line, "x") {
		t.Fatalf("slave read %q, err=%v; want line containing x", line, err)
	}

	if _, err := slave.Write([]byte("ok\n")); err != nil {
		t.Fatalf("slave.Write failed: %v", err)
	}
	var got bytes.Buffer
	buf := make([]byte, 64)
	for !bytes.Contains(got.Bytes(), []byte("ok")) {
		n, err := master.Read(buf)
		if n > 0 {
			got.Write(buf[:n])
		}
		if err != nil {
			t.Fatalf("master.Read failed before seeing ok (got %q): %v", got.String(), err)
		}
	}
}

func TestOpenPtyNamesAreDevices(t *testing.T) {
	raw, err := allocate()
	if err != nil {
		t.Fatalf("allocate failed: %v", err)
	}
	defer unix.Close(raw.master)
	defer unix.Close(raw.slave)

	if !strings.HasPrefix(raw.mname, "/dev/") || !strings.HasPrefix(raw.sname, "/dev/") {
		t.Fatalf("unexpected device names: mname=%q sname=%q", raw.mname, raw.sname)
	}
	info, err := os.Stat(raw.sname)
	if err != nil {
		t.Fatalf("os.Stat(%q) failed: %v", raw.sname, err)
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		t.Fatalf("%q is not a character device (mode=%v)", raw.sname, info.Mode())
	}
}

func TestMasterReadsTheHangup(t *testing.T) {
	master, slave, err := OpenPty()
	if err != nil {
		t.Fatalf("OpenPty failed: %v", err)
	}
	defer master.Close()

	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 64)
		_, readErr := master.Read(buf)
		done <- readErr
		close(done)
	}()

	if err := slave.Close(); err != nil {
		t.Fatalf("slave.Close failed: %v", err)
	}
	readErr := <-done
	if !errors.Is(readErr, io.EOF) && !errors.Is(readErr, unix.EIO) {
		t.Fatalf("master.Read after slave close = %v, want EOF or EIO", readErr)
	}
}

func TestPolledMasterMatchesTheKernel(t *testing.T) {
	first := hangupPolled()
	second := hangupPolled()
	if first != second {
		t.Fatalf("hangupPolled() was inconsistent: %v then %v", first, second)
	}

	master, slave, err := OpenPty()
	if err != nil {
		t.Fatalf("OpenPty failed: %v", err)
	}
	defer master.Close()
	defer slave.Close()

	if got := polled(master); got != first {
		t.Fatalf("polled(master) = %v, want %v (hangupPolled)", got, first)
	}
}
