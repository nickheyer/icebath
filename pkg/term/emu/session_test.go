//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly || solaris || aix

package emu

import (
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/term"
)

func TestSessionCloseHangsUpIdleShellPromptly(t *testing.T) {
	// If the test runner started with SIGHUP ignored, catch it temporarily so exec resets SIGHUP to SIG_DFL in the child shell.
	if signal.Ignored(syscall.SIGHUP) {
		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		t.Cleanup(func() { signal.Stop(hup) })
	}

	t.Run("trapped HUP", func(t *testing.T) {
		s, err := Open(term.Command{
			Path: "/bin/sh",
			Args: []string{"-c", `trap "exit 9" HUP; printf ready; sleep 30 & wait`},
		}, 80, 24, Options{})
		if err != nil {
			t.Fatalf("Open failed: %v", err)
		}

		deadline := time.After(5 * time.Second)
		for s.Bytes() == 0 {
			select {
			case <-s.Wake():
			case <-deadline:
				s.Close()
				t.Fatal("shell produced no ready output")
			}
		}

		start := time.Now()
		s.Close()
		elapsed := time.Since(start)
		if elapsed >= 2*time.Second {
			t.Fatalf("Close took %v, want well under 2s", elapsed)
		}
		exit := s.Exit()
		if exit.Signal == syscall.SIGKILL.String() {
			t.Fatalf("shell was killed with SIGKILL instead of HUP: %+v", exit)
		}
		if exit.Code != 9 {
			t.Fatalf("Exit() = %+v, want Code 9 from HUP trap", exit)
		}
	})

	t.Run("default HUP", func(t *testing.T) {
		s, err := Open(term.Command{
			Path: "/bin/sh",
			Args: []string{"-c", `printf ready; exec sleep 30`},
		}, 80, 24, Options{})
		if err != nil {
			t.Fatalf("Open failed: %v", err)
		}

		deadline := time.After(5 * time.Second)
		for s.Bytes() == 0 {
			select {
			case <-s.Wake():
			case <-deadline:
				s.Close()
				t.Fatal("shell produced no ready output")
			}
		}

		start := time.Now()
		s.Close()
		elapsed := time.Since(start)
		if elapsed >= 2*time.Second {
			t.Fatalf("Close took %v, want well under 2s", elapsed)
		}
		exit := s.Exit()
		if exit.Signal == syscall.SIGKILL.String() {
			t.Fatalf("shell was killed with SIGKILL instead of HUP: %+v", exit)
		}
		if exit.Signal != syscall.SIGHUP.String() && exit.Code != 128+int(syscall.SIGHUP) {
			t.Fatalf("Exit() = %+v, want hangup signal", exit)
		}
	})
}
