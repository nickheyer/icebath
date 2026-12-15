//go:build windows

package terminal

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// TestConPTYReaderEndsOnExitAndClose verifies Windows ConPTY ReadLive reads output until process exit and wakes with
// io.EOF when Close interrupts an idle live read.
func TestConPTYReaderEndsOnExitAndClose(t *testing.T) {
	if !ptyAvailable() {
		t.Skip("ConPTY unavailable")
	}

	t.Run("exit", func(t *testing.T) {
		p, err := startPty([]string{"cmd", "/c", "echo hi"}, t.TempDir(), os.Environ(), 30, 120)
		if err != nil {
			t.Fatalf("startPty failed: %v", err)
		}
		defer p.Close()

		var out strings.Builder
		buf := make([]byte, 4096)
		for {
			n, ready, err := p.ReadLive(buf)
			if ready {
				out.Write(buf[:n])
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					t.Fatalf("ReadLive failed: %v", err)
				}
				break
			}
			if !ready {
				break
			}
		}
		for {
			n, ready, err := p.ReadWithin(buf, 200*time.Millisecond)
			if ready {
				out.Write(buf[:n])
			}
			if !ready || err != nil {
				break
			}
		}
		p.Wait()
		code := p.ExitStatus()
		if code == nil || *code != 0 {
			t.Fatalf("ExitStatus() = %v, want 0", code)
		}
		if !strings.Contains(out.String(), "hi") {
			t.Fatalf("output = %q, want it to contain \"hi\"", out.String())
		}
	})

	t.Run("close", func(t *testing.T) {
		p, err := startPty([]string{"cmd", "/c", "pause"}, t.TempDir(), os.Environ(), 30, 120)
		if err != nil {
			t.Fatalf("startPty failed: %v", err)
		}

		got := make(chan error, 1)
		go func() {
			buf := make([]byte, 4096)
			for {
				_, ready, err := p.ReadLive(buf)
				if err != nil {
					got <- err
					return
				}
				if !ready {
					got <- nil
					return
				}
			}
		}()

		time.Sleep(100 * time.Millisecond)
		if err := p.Close(); err != nil {
			t.Fatalf("Close() failed: %v", err)
		}
		select {
		case err := <-got:
			if err == nil {
				buf := make([]byte, 64)
				_, _, err = p.ReadWithin(buf, time.Second)
			}
			if !errors.Is(err, io.EOF) {
				t.Fatalf("ReadLive after Close err = %v, want io.EOF", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("ReadLive hung after Close")
		}
	})
}

// TestOutputPipeTakesDeadlines verifies Windows OutputPipe read ends support SetReadDeadline and time out with
// os.ErrDeadlineExceeded.
func TestOutputPipeTakesDeadlines(t *testing.T) {
	r, w, err := OutputPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	if err := r.SetReadDeadline(time.Now().Add(time.Millisecond)); err != nil {
		t.Fatalf("SetReadDeadline failed: %v", err)
	}
	var buf [16]byte
	_, err = r.Read(buf[:])
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Read() err = %v, want os.ErrDeadlineExceeded", err)
	}
}
