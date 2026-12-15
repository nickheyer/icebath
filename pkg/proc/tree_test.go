package proc

import (
	"context"
	"os/exec"
	"runtime"
	"sync"
	"testing"
	"time"
)

// sleepCmd builds a long-running command bound to ctx for the current OS.
func sleepCmd(ctx context.Context) *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.CommandContext(ctx, "cmd", "/c", "ping -n 30 127.0.0.1 >nul")
	}
	return exec.CommandContext(ctx, "/bin/sh", "-c", "sleep 30")
}

// Verify concurrent Tree.Kill during Tree.Start has no data races and never leaves a started process alive.
func TestTreeStartAndKillConcurrent(t *testing.T) {
	for range 20 {
		ctx, cancel := context.WithCancel(context.Background())
		cmd := sleepCmd(ctx)
		tree := &Tree{}
		cmd.Cancel = tree.Kill

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			cancel()
			_ = tree.Kill()
		}()

		err := tree.Start(cmd)
		wg.Wait()
		if err == nil {
			_ = tree.Kill()
			done := make(chan struct{})
			go func() {
				_ = tree.Wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				_ = tree.Close()
				t.Fatal("Tree.Wait did not finish promptly after concurrent Kill during Start")
			}
		}
		_ = tree.Close()
	}
}

// Verify unstarted Trees return an error from Wait and treat Kill and Close as no-ops.
func TestTreeUnstarted(t *testing.T) {
	var tree Tree
	if err := tree.Wait(); err == nil {
		t.Fatal("Wait on unstarted Tree returned nil")
	}
	if err := tree.Kill(); err != nil {
		t.Fatalf("Kill on unstarted Tree returned %v", err)
	}
	if err := tree.Close(); err != nil {
		t.Fatalf("Close on unstarted Tree returned %v", err)
	}
}
