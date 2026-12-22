//go:build linux

package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Initial reaping mode observed before tests invoke Adopt.
var before Reaping

// The main goroutine of the test binary keeps the initial OS thread from the start of the process, as the icebath program's does.
func init() {
	runtime.LockOSThread()
}

// Run tests under Main so the initial OS thread is reserved for orphan collection.
func TestMain(m *testing.M) {
	code := 0
	Main(func() {
		before, _ = Adopted()
		code = m.Run()
	})
	os.Exit(code)
}

// adopt enables subreaper mode for the test or skips if sh is unavailable.
func adopt(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is unavailable")
	}
	if as, err := Adopt(); err != nil || as != Adopting {
		t.Fatalf("Adopt() = %v, %v; want Adopting", as, err)
	}
}

// leave runs a shell script that leaves backgrounded children as orphans when the shell exits.
func leave(t *testing.T, script string) {
	t.Helper()
	if err := exec.Command("sh", "-c", script).Run(); err != nil {
		t.Fatalf("sh -c %q: %v", script, err)
	}
}

// within polls done until bound expires, failing the test on timeout.
func within(t *testing.T, bound time.Duration, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(bound); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within %s", what, bound)
		}
	}
}

// running returns live orphan PIDs executing program.
func running(program string) []int {
	var out []int
	onFirst(func() {
		for _, pid := range orphans() {
			if living(pid) && Command(pid) == program {
				out = append(out, pid)
			}
		}
	})
	return out
}

// Verify initial Unadopted state and idempotency of Adopt.
func TestAdoptOnce(t *testing.T) {
	if before != Unadopted {
		t.Fatalf("Adopted() before Adopt = %v; want Unadopted", before)
	}
	adopt(t)
	_, was := Adopted()
	if as, err := Adopt(); err != nil || as != Adopting {
		t.Fatalf("second Adopt() = %v, %v; want Adopting", as, err)
	}
	var flag int32
	if err := unix.Prctl(unix.PR_GET_CHILD_SUBREAPER, uintptr(unsafe.Pointer(&flag)), 0, 0, 0); err != nil || flag != 1 {
		t.Fatalf("PR_GET_CHILD_SUBREAPER = %d, %v; want 1", flag, err)
	}
	if as, now := Adopted(); as != Adopting || now < was {
		t.Fatalf("Adopted() = %v, %d after a second Adopt; want Adopting and at least %d", as, now, was)
	}
}

// Verify exited orphans are collected and leave no zombies.
func TestOrphanReaped(t *testing.T) {
	adopt(t)
	_, was := Adopted()
	leave(t, "sleep 0.2 & exit 0")
	within(t, 10*time.Second, "orphan collection", func() bool {
		_, now := Adopted()
		return now > was && Unreaped(os.Getpid()) == 0
	})
}

// Verify awaited children retain their exit codes concurrently with orphan collection.
func TestChildrenKeepTheirStatus(t *testing.T) {
	adopt(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_, was := Adopted()
	stop := make(chan struct{})
	var churn sync.WaitGroup
	churn.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			exec.CommandContext(ctx, "sh", "-c", "sleep 0.005 & sleep 0.01 & exit 0").Run()
		}
	})
	const workers, each = 8, 48
	failures := make(chan string, workers*each)
	var children sync.WaitGroup
	for w := range workers {
		children.Go(func() {
			for i := range each {
				if err := child(ctx, i%4, (w*each+i)%250+1); err != nil {
					failures <- err.Error()
				}
			}
		})
	}
	children.Wait()
	close(stop)
	churn.Wait()
	close(failures)
	for failure := range failures {
		t.Error(failure)
	}
	within(t, 10*time.Second, "orphan collection", func() bool {
		_, now := Adopted()
		return now > was && Unreaped(os.Getpid()) == 0
	})
}

// child runs a subprocess via one of four wait patterns and verifies its exit code.
func child(ctx context.Context, way, code int) error {
	script := "sleep 0.002; exit " + strconv.Itoa(code)
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	var err error
	switch way {
	case 0:
		if err = cmd.Start(); err != nil {
			return err
		}
		time.Sleep(15 * time.Millisecond)
		err = cmd.Wait()
	case 1:
		if err = cmd.Start(); err != nil {
			return err
		}
		err = cmd.Wait()
	case 2:
		err = cmd.Run()
	default:
		cmd = exec.CommandContext(ctx, "sh", "-c", "echo "+strconv.Itoa(code)+"; "+script)
		var out []byte
		if out, err = cmd.Output(); strings.TrimSpace(string(out)) != strconv.Itoa(code) {
			return fmt.Errorf("exit %d: printed %q", code, out)
		}
	}
	exit, ok := errors.AsType[*exec.ExitError](err)
	switch {
	case errors.Is(err, syscall.ECHILD):
		return fmt.Errorf("exit %d, way %d: exit status lost (ECHILD): %v", code, way, err)
	case !ok:
		return fmt.Errorf("exit %d, way %d: %v", code, way, err)
	case exit.ExitCode() != code:
		return fmt.Errorf("exit %d, way %d: ended with %d", code, way, exit.ExitCode())
	}
	return nil
}

// moved waits for pid to appear in the initial thread's /proc children list when supported.
func moved(t *testing.T, pid int) {
	t.Helper()
	self := os.Getpid()
	path := fmt.Sprintf("/proc/%d/task/%d/children", self, self)
	if _, err := os.Stat(path); err != nil {
		t.Log("kernel does not expose per-thread children list; skipping reparenting check")
		return
	}
	within(t, 5*time.Second, "child reparenting to initial thread", func() bool {
		data, _ := os.ReadFile(path)
		return slices.Contains(strings.Fields(string(data)), strconv.Itoa(pid))
	})
}

// Verify children reparented after their spawning thread exits are still collected by their own Cmd.Wait.
func TestChildOfEndedThread(t *testing.T) {
	adopt(t)
	for _, late := range []bool{false, true} {
		t.Run(map[bool]string{false: "waited before exit", true: "waited after exit"}[late], func(t *testing.T) {
			started := make(chan *exec.Cmd, 1)
			go func() {
				runtime.LockOSThread()
				cmd := exec.Command("sh", "-c", "sleep 0.4; exit 7")
				if cmd.Start() != nil {
					cmd = nil
				}
				started <- cmd
			}()
			cmd := <-started
			if cmd == nil {
				t.Fatal("failed to start child process")
			}
			moved(t, cmd.Process.Pid)
			if late {
				if !holding()[cmd.Process.Pid] {
					cmd.Wait()
					t.Skip("pidfd unavailable; skipping post-exit Wait check")
				}
				within(t, 5*time.Second, "child exit", func() bool { return zombie(cmd.Process.Pid) })
				time.Sleep(300 * time.Millisecond)
			}
			err := cmd.Wait()
			if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 7 {
				t.Fatalf("Wait() = %v; want exit status 7", err)
			}
		})
	}
}

// Verify Sweep terminates orphans (escalating from SIGTERM to SIGKILL) without killing awaited children.
func TestSweepEndsOrphans(t *testing.T) {
	adopt(t)
	held := exec.Command("sleep", "30")
	if err := held.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		held.Process.Kill()
		held.Wait()
	}()
	leave(t, "sleep 30 & (trap '' TERM; exec sleep 30) & exit 0")
	within(t, 5*time.Second, "two orphans running sleep", func() bool { return len(running("sleep")) >= 2 })
	const grace = 300 * time.Millisecond
	began := time.Now()
	ended := Sweep(grace)
	took := time.Since(began)
	if ended < 2 {
		t.Errorf("Sweep() = %d; want at least the 2 orphans", ended)
	}
	if took < grace {
		t.Errorf("Sweep() took %s, but the orphan that ignores TERM should have delayed it for the %s grace period", took, grace)
	}
	if left := running("sleep"); len(left) > 0 {
		t.Errorf("orphans %v still running after Sweep()", left)
	}
	if err := held.Process.Signal(syscall.Signal(0)); err != nil {
		t.Errorf("awaited child process was unexpectedly terminated: %v", err)
	}
}
