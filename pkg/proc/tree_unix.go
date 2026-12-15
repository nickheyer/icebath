//go:build !windows

package proc

import (
	"errors"
	"os/exec"
	"sync"
	"syscall"
)

// treeState tracks the started command and its process group ID.
type treeState struct {
	// Guards cmd, pid, collected, and killed across concurrent Start, Wait, Kill, and Close calls.
	mu        sync.Mutex
	cmd       *exec.Cmd
	pid       int
	collected bool
	killed    bool
}

// Start launches cmd as the leader of a new process group (or session when Setsid is set).
// If Kill is called concurrently while Start is in progress (such as from exec.Cmd.Cancel on
// context cancellation), the newly started process group is killed before Start returns.
func (t *Tree) Start(cmd *exec.Cmd) error {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	// A session leader already leads its own process group and cannot call setpgid.
	if !cmd.SysProcAttr.Setsid {
		cmd.SysProcAttr.Setpgid, cmd.SysProcAttr.Pgid = true, 0
	}
	if err := t.begin(cmd); err != nil {
		return err
	}
	t.mu.Lock()
	t.cmd = cmd
	if cmd.Process != nil {
		t.pid = cmd.Process.Pid
	}
	if t.killed && t.pid > 0 && !t.collected {
		_ = killGroup(t.pid, cmd.Process)
	}
	t.mu.Unlock()
	return nil
}

// killGroup sends SIGKILL to the process group -pid, falling back to killing proc directly if needed.
func killGroup(pid int, proc interface{ Kill() error }) error {
	err := syscall.Kill(-pid, syscall.SIGKILL)
	if err == nil || errors.Is(err, syscall.ESRCH) {
		return nil
	}
	if proc != nil {
		return proc.Kill()
	}
	return err
}

// Held returns nil on Unix because process groups do not require an external OS handle.
func (t *Tree) Held() error { return nil }

// Wait waits for the command to exit and returns cmd.Wait's result. Unless Lasting is set,
// any remaining processes in the process group are terminated once the root exits.
func (t *Tree) Wait() error {
	t.mu.Lock()
	cmd, pid := t.cmd, t.pid
	t.mu.Unlock()
	if cmd == nil || pid == 0 {
		return errors.New("proc: process tree command was not started")
	}
	// The process group is killed before reaping the leader so its PGID cannot be reused first.
	held := awaitExit(pid)
	t.mu.Lock()
	if held && !t.Lasting {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	t.collected = held
	t.mu.Unlock()
	err := cmd.Wait()
	if held {
		return err
	}
	// On systems without WNOWAIT waitid, kill any surviving members after Wait (a populated group keeps its PGID).
	t.mu.Lock()
	t.collected = true
	if !t.Lasting && syscall.Kill(-pid, 0) == nil {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	t.mu.Unlock()
	return err
}

// Kill terminates the command and every process remaining in its process group.
// If called while Start is still running, Start will kill the process group immediately after launch.
// Once the root has been reaped, Kill is a no-op so it never signals a recycled PGID.
func (t *Tree) Kill() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.killed = true
	if t.collected || t.pid == 0 || t.cmd == nil {
		return nil
	}
	return killGroup(t.pid, t.cmd.Process)
}

// Close terminates any remaining processes in a non-lasting tree if Wait was never called.
func (t *Tree) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.Lasting || t.collected {
		return nil
	}
	t.killed = true
	if t.pid == 0 {
		return nil
	}
	t.collected = true
	if err := syscall.Kill(-t.pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}
