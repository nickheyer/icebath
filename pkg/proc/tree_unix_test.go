//go:build !windows

package proc

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// waitGone polls Gone(pid) for up to 2 seconds and reports whether the process disappeared.
func waitGone(pid int) bool {
	for range 200 {
		if Gone(pid) {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return Gone(pid)
}

// Verify Wait on a default Tree terminates background children left behind after the root exits.
func TestTreeEndsWhatTheCommandLeftRunning(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	cmd := exec.Command("sh", "-c", "sleep 300 & echo $!")
	cmd.Stdout = w
	tree := &Tree{}
	if err := tree.Start(cmd); err != nil {
		w.Close()
		t.Fatal(err)
	}
	w.Close()

	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil {
		_ = tree.Kill()
		_ = tree.Wait()
		t.Fatalf("reading child pid: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || childPID <= 0 {
		_ = tree.Kill()
		_ = tree.Wait()
		t.Fatalf("invalid child pid %q: %v", line, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })

	if err := tree.Wait(); err != nil {
		t.Fatalf("Tree.Wait() = %v, want nil", err)
	}
	if !waitGone(childPID) {
		t.Fatalf("leftover child pid %d is still alive after Tree.Wait()", childPID)
	}
	if err := tree.Close(); err != nil {
		t.Fatalf("Tree.Close() = %v, want nil", err)
	}
}

// Verify a Lasting Tree leaves background children running after Wait and ignores Kill once reaped.
func TestLastingTreeLeavesTheChildRunning(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	cmd := exec.Command("sh", "-c", "sleep 300 & echo $!")
	cmd.Stdout = w
	tree := &Tree{Lasting: true}
	if err := tree.Start(cmd); err != nil {
		w.Close()
		t.Fatal(err)
	}
	w.Close()

	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil {
		_ = tree.Kill()
		_ = tree.Wait()
		t.Fatalf("reading child pid: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || childPID <= 0 {
		_ = tree.Kill()
		_ = tree.Wait()
		t.Fatalf("invalid child pid %q: %v", line, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })

	if err := tree.Wait(); err != nil {
		t.Fatalf("Tree.Wait() = %v, want nil", err)
	}
	if Gone(childPID) {
		t.Fatalf("lasting tree terminated child pid %d on Wait()", childPID)
	}
	// Kill after Wait must be a no-op so it never signals a recycled PGID.
	if err := tree.Kill(); err != nil {
		t.Fatalf("Tree.Kill() after Wait() = %v, want nil", err)
	}
	time.Sleep(30 * time.Millisecond)
	if Gone(childPID) {
		t.Fatalf("Tree.Kill() after Wait() killed child pid %d", childPID)
	}
	if err := tree.Close(); err != nil {
		t.Fatalf("Tree.Close() = %v, want nil", err)
	}
}

// Verify Kill terminates the root command and all child processes in its process group while running.
func TestTreeKillEndsTheGroup(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	cmd := exec.Command("sh", "-c", "sleep 300 & p1=$!; sleep 300 & p2=$!; echo $p1 $p2; wait")
	cmd.Stdout = w
	tree := &Tree{}
	if err := tree.Start(cmd); err != nil {
		w.Close()
		t.Fatal(err)
	}
	w.Close()

	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil {
		_ = tree.Kill()
		_ = tree.Wait()
		t.Fatalf("reading child pids: %v", err)
	}
	parts := strings.Fields(line)
	if len(parts) != 2 {
		_ = tree.Kill()
		_ = tree.Wait()
		t.Fatalf("expected two child pids, got %q", line)
	}
	p1, err1 := strconv.Atoi(parts[0])
	p2, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || p1 <= 0 || p2 <= 0 {
		_ = tree.Kill()
		_ = tree.Wait()
		t.Fatalf("invalid child pids %q", line)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(p1, syscall.SIGKILL)
		_ = syscall.Kill(p2, syscall.SIGKILL)
	})

	if err := tree.Kill(); err != nil {
		t.Fatalf("Tree.Kill() = %v, want nil", err)
	}
	waitErr := tree.Wait()
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) || ExitCode(exitErr.ProcessState) >= 0 {
		t.Fatalf("Tree.Wait() after Kill = %v, want signal exit error", waitErr)
	}
	for _, pid := range []int{p1, p2} {
		if !waitGone(pid) {
			t.Fatalf("child pid %d survived Tree.Kill()", pid)
		}
	}
	if err := tree.Close(); err != nil {
		t.Fatalf("Tree.Close() = %v, want nil", err)
	}
}

// Verify Start delegates to Begin, sets Setpgid by default, and leaves Setpgid false when Setsid is preset.
func TestTreeStartsThroughBegin(t *testing.T) {
	called := false
	tree := &Tree{Begin: func(c *exec.Cmd) error {
		called = true
		return c.Start()
	}}
	cmd := exec.Command("sh", "-c", "true")
	if err := tree.Start(cmd); err != nil {
		t.Fatal(err)
	}
	if err := tree.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := tree.Close(); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("Tree.Begin was not called")
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Fatalf("cmd.SysProcAttr.Setpgid = false, want true")
	}

	called = false
	tree2 := &Tree{Begin: func(c *exec.Cmd) error {
		called = true
		return c.Start()
	}}
	cmd2 := exec.Command("sh", "-c", "true")
	cmd2.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := tree2.Start(cmd2); err != nil {
		t.Fatal(err)
	}
	if err := tree2.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := tree2.Close(); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("Tree.Begin was not called for Setsid command")
	}
	if cmd2.SysProcAttr.Setpgid {
		t.Fatal("cmd2.SysProcAttr.Setpgid = true when Setsid was preset, want false")
	}
}
