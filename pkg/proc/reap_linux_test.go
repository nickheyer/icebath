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

// How the process stood before any test asked it to take up orphans
var before Reaping

// Runs the tests on the program goroutine of Main, so the first thread is the reaper's as it is in icebath
func TestMain(m *testing.M) {
	code := 0
	Main(func() {
		before, _ = Adopted()
		code = m.Run()
	})
	os.Exit(code)
}

// Makes the test process the reaper of its descendants, skipping where no shell is there to make orphans with
func adopt(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("No shell here to make orphans with.")
	}
	if as, err := Adopt(); err != nil || as != Adopting {
		t.Fatalf("Adopt() = %v, %v; want Adopting", as, err)
	}
}

// Runs the script in a shell, whose programs left in the background are handed to this process as the shell exits
func leave(t *testing.T, script string) {
	t.Helper()
	if err := exec.Command("sh", "-c", script).Run(); err != nil {
		t.Fatalf("sh -c %q: %v", script, err)
	}
}

// Waits up to the bound for the condition, failing the test when it does not hold by then
func within(t *testing.T, bound time.Duration, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(bound); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within %s", what, bound)
		}
	}
}

// Orphans of the first thread that have not ended and run the named program, looked at on that thread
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

// Before any test asked the process takes up nothing. Asked twice it answers the same and stays the reaper of its descendants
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

// An orphan handed to the process is reaped once it ends: counted, and no zombie of the process left
func TestOrphanReaped(t *testing.T) {
	adopt(t)
	_, was := Adopted()
	leave(t, "sleep 0.2 & exit 0")
	within(t, 10*time.Second, "the reaping of the orphan", func() bool {
		_, now := Adopted()
		return now > was && Unreaped(os.Getpid()) == 0
	})
}

// Children the program starts and waits for itself keep their own exit status while orphans come and go and are reaped: started from
// many goroutines at once, waited for after they ended or at once, through Run and Output, none is taken by the reaper or fails with ECHILD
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
	within(t, 10*time.Second, "the reaping of the orphans", func() bool {
		_, now := Adopted()
		return now > was && Unreaped(os.Getpid()) == 0
	})
}

// Starts one child the way given and checks it ends with its own code: started and waited for once it ended, as a zombie of a thread that
// is not the first, started and waited for at once, through Run, through Output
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
		return fmt.Errorf("exit %d, way %d: its status was taken: %v", code, way, err)
	case !ok:
		return fmt.Errorf("exit %d, way %d: %v", code, way, err)
	case exit.ExitCode() != code:
		return fmt.Errorf("exit %d, way %d: ended with %d", code, way, exit.ExitCode())
	}
	return nil
}

// Waits until the kernel lists the child among those of the first thread, as it does once the thread that started it ended. Where the
// kernel keeps no such list there is nothing to look at
func moved(t *testing.T, pid int) {
	t.Helper()
	self := os.Getpid()
	path := fmt.Sprintf("/proc/%d/task/%d/children", self, self)
	if _, err := os.Stat(path); err != nil {
		t.Log("The kernel keeps no list of the children of a thread, so the move of the child is not seen.")
		return
	}
	within(t, 5*time.Second, "the move of the child to the first thread", func() bool {
		data, _ := os.ReadFile(path)
		return slices.Contains(strings.Fields(string(data)), strconv.Itoa(pid))
	})
}

// A child started from a goroutine locked to its thread that ends without unlocking, so the thread ends and the child moves to the first
// thread, is reaped by its own Wait and never by the reaper: a wait begun before it ended, and, where the system gives pidfds, one begun
// after it ended and the reaper looked at it
func TestChildOfEndedThread(t *testing.T) {
	adopt(t)
	for _, late := range []bool{false, true} {
		t.Run(map[bool]string{false: "waited", true: "waited after its end"}[late], func(t *testing.T) {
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
				t.Fatal("The child did not start.")
			}
			moved(t, cmd.Process.Pid)
			if late {
				if !holding()[cmd.Process.Pid] {
					cmd.Wait()
					t.Skip("No pidfds here, so only a wait begun before the end is left alone.")
				}
				within(t, 5*time.Second, "the end of the child", func() bool { return zombie(cmd.Process.Pid) })
				time.Sleep(300 * time.Millisecond)
			}
			err := cmd.Wait()
			if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 7 {
				t.Fatalf("Wait() = %v; want exit status 7", err)
			}
		})
	}
}

// The end of the processes left, as a subreaper, ends an orphan that ends on TERM and one that ignores TERM by the KILL after the grace,
// counts both, and leaves a child the program holds running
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
		t.Errorf("orphans %v still run after Sweep()", left)
	}
	if err := held.Process.Signal(syscall.Signal(0)); err != nil {
		t.Errorf("the child the test holds was ended: %v", err)
	}
}
