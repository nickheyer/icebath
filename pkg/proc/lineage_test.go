//go:build linux

package proc

import (
	"bufio"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Verify process lineage, session, cgroup, and start-time helpers on Linux.
func TestLineageLinux(t *testing.T) {
	if !LineageKnown() {
		t.Fatal("LineageKnown() = false on Linux")
	}

	// Start a direct child in its own session with no controlling terminal.
	child := exec.Command("/bin/sh", "-c", "sleep 30")
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-child.Process.Pid, syscall.SIGKILL)
		_ = child.Wait()
	})

	// Start a child that spawns a grandchild and reports the grandchild PID.
	parent := exec.Command("/bin/sh", "-c", `sleep 30 & echo $!; wait`)
	parent.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := parent.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-parent.Process.Pid, syscall.SIGKILL)
		_ = parent.Wait()
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("reading grandchild PID: %v", err)
	}
	grandchild, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || grandchild <= 0 {
		t.Fatalf("invalid grandchild PID %q: %v", line, err)
	}

	self := os.Getpid()
	if !Descends(child.Process.Pid, self) {
		t.Errorf("Descends(child=%d, self=%d) = false, want true", child.Process.Pid, self)
	}
	if !Descends(grandchild, self) {
		t.Errorf("Descends(grandchild=%d, self=%d) = false, want true", grandchild, self)
	}
	if Descends(1, self) {
		t.Errorf("Descends(1, self=%d) = true, want false", self)
	}
	if ppid := os.Getppid(); ppid != self && Descends(ppid, self) {
		t.Errorf("Descends(ppid=%d, self=%d) = true, want false", ppid, self)
	}

	if Started(self) {
		t.Error("Started(self) = true, want false")
	}
	if !Started(child.Process.Pid) {
		t.Errorf("Started(child=%d) = false, want true", child.Process.Pid)
	}
	if !Started(grandchild) {
		t.Errorf("Started(grandchild=%d) = false, want true", grandchild)
	}

	if anchor, ok := Seated(child.Process.Pid); ok {
		t.Errorf("Seated(setsid child with no tty) = (%d, true), want false", anchor)
	}
	if sid, ok := Session(child.Process.Pid); !ok || sid != child.Process.Pid {
		t.Errorf("Session(setsid child=%d) = (%d, %v), want (%d, true)", child.Process.Pid, sid, ok, child.Process.Pid)
	}

	if cgroups := Cgroups(self); len(cgroups) == 0 {
		t.Error("Cgroups(self) returned empty slice")
	}

	bornSelf1, ok1 := Born(self)
	bornSelf2, ok2 := Born(self)
	if !ok1 || !ok2 || bornSelf1 != bornSelf2 {
		t.Errorf("Born(self) not stable: (%d, %v) vs (%d, %v)", bornSelf1, ok1, bornSelf2, ok2)
	}
	// Start another child after a brief wait so kernel clock ticks advance cleanly.
	time.Sleep(30 * time.Millisecond)
	later := exec.Command("/bin/sh", "-c", "sleep 30")
	if err := later.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = later.Process.Kill()
		_ = later.Wait()
	})
	bornLater, okLater := Born(later.Process.Pid)
	if !okLater || bornLater == bornSelf1 {
		t.Errorf("Born(later=%d) = (%d, %v), Born(self) = %d; want distinct live start times", later.Process.Pid, bornLater, okLater, bornSelf1)
	}
}
