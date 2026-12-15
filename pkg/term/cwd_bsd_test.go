//go:build freebsd || netbsd || openbsd || dragonfly

package term

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// TestPathInBSD verifies NUL termination and absolute-path validation for sysctl cwd buffers.
func TestPathInBSD(t *testing.T) {
	cases := []struct {
		raw  []byte
		want string
	}{
		{[]byte("/a/b\x00junk"), "/a/b"},
		{[]byte(""), ""},
		{[]byte("relative\x00"), ""},
		{[]byte("/no/nul/here"), "/no/nul/here"},
		{[]byte("not/absolute"), ""},
	}
	for _, tc := range cases {
		if got := pathIn(tc.raw); got != tc.want {
			t.Errorf("pathIn(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

// TestCwdTracksShellDirectoryOnBSD verifies StartProcess/Cwd tracks initial directory, reflects cd changes, and
// returns "" once the process is reaped.
func TestCwdTracksShellDirectoryOnBSD(t *testing.T) {
	first := fsx.Resolved(t.TempDir())
	second := fsx.Resolved(t.TempDir())
	p, err := StartProcess(Command{Path: "/bin/sh", Dir: first}, 80, 24)
	if err != nil {
		t.Fatalf("StartProcess failed: %v", err)
	}
	defer p.Close()

	// Drain PTY output so the shell never blocks on writes.
	go func() {
		buf := make([]byte, 4096)
		for {
			if _, err := p.Read(buf); err != nil {
				return
			}
		}
	}()

	waitCwd := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if got := p.Cwd(); got != "" && fsx.Resolved(got) == want {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("Cwd() = %q, want %q", p.Cwd(), want)
	}

	waitCwd(first)

	if _, err := p.Write([]byte("cd " + second + "\n")); err != nil {
		t.Fatal(err)
	}
	waitCwd(second)

	if _, err := p.Write([]byte("exit 0\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.reaped:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for shell to be reaped")
	}
	if got := p.Cwd(); got != "" {
		t.Fatalf("Cwd() after reap = %q, want empty", got)
	}
	// Ensure filepath import is used cleanly across platforms.
	_ = filepath.Clean(first)
	_ = os.Getpid()
}
