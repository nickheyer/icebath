//go:build windows

package term

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestProcessReadEndsWhenChildExits(t *testing.T) {
	p, err := StartProcess(Command{Path: "cmd.exe", Args: []string{"/c", "exit 3"}}, 80, 24)
	if err != nil {
		t.Fatalf("StartProcess failed: %v", err)
	}

	readErr := make(chan error, 1)
	go func() {
		buf := make([]byte, 1024)
		for {
			_, err := p.Read(buf)
			if err != nil {
				readErr <- err
				return
			}
		}
	}()

	ctx := t.Context()
	select {
	case <-p.Done():
	case <-ctx.Done():
		p.Close()
		t.Fatal("timed out waiting for child process to finish")
	}
	if got := p.Exit(); got.Code != 3 {
		p.Close()
		t.Fatalf("Exit() = %+v, want Code 3", got)
	}

	select {
	case err := <-readErr:
		if !errors.Is(err, os.ErrClosed) {
			p.Close()
			t.Fatalf("Read error = %v, want os.ErrClosed", err)
		}
	case <-ctx.Done():
		p.Close()
		t.Fatal("Read never returned after child exited")
	}

	if err := p.Resize(80, 24); !errors.Is(err, os.ErrClosed) {
		p.Close()
		t.Fatalf("Resize after exit = %v, want os.ErrClosed", err)
	}
	p.Close()
}

func TestProcessDoneWithoutReader(t *testing.T) {
	p, err := StartProcess(Command{Path: "cmd.exe", Args: []string{"/c", "exit 3"}}, 80, 24)
	if err != nil {
		t.Fatalf("StartProcess failed: %v", err)
	}

	select {
	case <-p.Done():
	case <-t.Context().Done():
		p.Close()
		t.Fatal("timed out waiting for child process without reader")
	}
	if got := p.Exit(); got.Code != 3 {
		p.Close()
		t.Fatalf("Exit() = %+v, want Code 3", got)
	}

	p.Close()

	start := time.Now()
	p.Close()
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("second Close took %v, want immediate return", elapsed)
	}
}

func TestProcessCloseKeepsLastOutput(t *testing.T) {
	p, err := StartProcess(Command{Path: "cmd.exe", Args: []string{"/c", "echo marker-a"}}, 80, 24)
	if err != nil {
		t.Fatalf("StartProcess failed: %v", err)
	}

	type readResult struct {
		output string
		err    error
	}
	done := make(chan readResult, 1)
	go func() {
		var out bytes.Buffer
		buf := make([]byte, 1024)
		for {
			n, err := p.Read(buf)
			if n > 0 {
				out.Write(buf[:n])
			}
			if err != nil {
				done <- readResult{output: out.String(), err: err}
				return
			}
		}
	}()

	ctx := t.Context()
	select {
	case <-p.Done():
	case <-ctx.Done():
		p.Close()
		t.Fatal("timed out waiting for echo child to exit")
	}

	select {
	case res := <-done:
		if !strings.Contains(res.output, "marker-a") {
			p.Close()
			t.Fatalf("collected output %q did not contain marker-a (read err=%v)", res.output, res.err)
		}
	case <-ctx.Done():
		p.Close()
		t.Fatal("reader did not finish after echo child exited")
	}
	p.Close()
}
