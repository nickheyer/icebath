package terminal

import (
	"bufio"
	"context"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeStreamEnv is a minimal Environment + Streamer that launches local commands via prefix.
type fakeStreamEnv struct {
	prefix  []string
	tempDir string
}

func (*fakeStreamEnv) Execute(context.Context, string, Exec) (*Result, error) { return &Result{}, nil }
func (*fakeStreamEnv) Cleanup(bool) error                                     { return nil }
func (*fakeStreamEnv) Backend() string                                        { return "fake-stream" }
func (*fakeStreamEnv) Cwd() string                                            { return "/" }
func (*fakeStreamEnv) SetCwd(string)                                          {}
func (e *fakeStreamEnv) TempDir() string                                      { return e.tempDir }
func (*fakeStreamEnv) Mount() (string, string)                                { return "", "" }
func (*fakeStreamEnv) SandboxHome() string                                    { return "" }
func (*fakeStreamEnv) Persistent() bool                                       { return true }
func (*fakeStreamEnv) SessionScoped() bool                                    { return false }
func (*fakeStreamEnv) HostFiles() bool                                        { return false }
func (*fakeStreamEnv) FetchFile(context.Context, string, string, int) error   { return nil }
func (*fakeStreamEnv) FetchRealpath(context.Context, string) string           { return "" }
func (e *fakeStreamEnv) ExecPrefix(string, bool) ([]string, error)            { return e.prefix, nil }
func (*fakeStreamEnv) ExecEnv() map[string]string                             { return nil }

// recordedSup wraps a Supervisor with an in-memory observer so tests track exact register/unregister calls.
type recordedSup struct {
	sup          *Supervisor
	mu           sync.Mutex
	registered   []int
	unregistered []int
	notify       chan struct{}
}

func newRecordedSupervisor() *recordedSup {
	r := &recordedSup{sup: NewSupervisor(), notify: make(chan struct{}, 32)}
	r.sup.observe = func(verb string, pids []int) {
		r.mu.Lock()
		if verb == "register" {
			r.registered = append(r.registered, pids...)
		} else {
			r.unregistered = append(r.unregistered, pids...)
		}
		r.mu.Unlock()
		select {
		case r.notify <- struct{}{}:
		default:
		}
	}
	return r
}

func (r *recordedSup) counts(pid int) (reg, unreg int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.registered {
		if p == pid {
			reg++
		}
	}
	for _, p := range r.unregistered {
		if p == pid {
			unreg++
		}
	}
	return reg, unreg
}

func (r *recordedSup) totals() (reg, unreg int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.registered), len(r.unregistered)
}

func (r *recordedSup) waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if cond() {
			return
		}
		select {
		case <-r.notify:
		case <-deadline:
			reg, unreg := r.totals()
			t.Fatalf("timed out waiting for supervisor condition (registered=%d, unregistered=%d)", reg, unreg)
		}
	}
}

func requireBash(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stream test")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash not installed: %v", err)
	}
	if _, err := exec.LookPath("env"); err != nil {
		t.Skipf("env not installed: %v", err)
	}
}

// TestOpenStreamSupervisionAndIdempotentClose verifies OpenStream registers its client group with the supervisor,
// Close kills the client and its child tree, concurrent and repeated Close calls unregister exactly once and leave
// both stdio pipes closed, and a nil supervisor still cleans up the tree.
func TestOpenStreamSupervisionAndIdempotentClose(t *testing.T) {
	requireBash(t)
	env := &fakeStreamEnv{prefix: []string{"env"}, tempDir: t.TempDir()}

	t.Run("supervised with child tree and concurrent close", func(t *testing.T) {
		rec := newRecordedSupervisor()
		s, err := OpenStream(env, []string{"sh", "-c", "sleep 60 & echo $!; wait"}, nil, "", nil, rec.sup)
		if err != nil {
			t.Fatalf("OpenStream failed: %v", err)
		}
		line, err := bufio.NewReader(s.Stdout).ReadString('\n')
		if err != nil {
			s.Close(2 * time.Second)
			t.Fatalf("reading child pid failed: %v", err)
		}
		childPID, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil || childPID <= 0 {
			s.Close(2 * time.Second)
			t.Fatalf("unexpected child pid %q: %v", line, err)
		}
		clientPID := s.Cmd.Process.Pid
		if reg, unreg := rec.counts(clientPID); reg != 1 || unreg != 0 {
			s.Close(2 * time.Second)
			t.Fatalf("supervisor counts before Close = (%d, %d), want (1, 0)", reg, unreg)
		}
		if !Running(childPID) {
			s.Close(2 * time.Second)
			t.Fatalf("child sleep %d is not running before Close", childPID)
		}

		// Close twice and concurrently from two goroutines.
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			s.Close(2 * time.Second)
		}()
		go func() {
			defer wg.Done()
			s.Close(2 * time.Second)
		}()
		wg.Wait()
		s.Close(2 * time.Second)

		if reg, unreg := rec.counts(clientPID); reg != 1 || unreg != 1 {
			t.Fatalf("supervisor counts after repeated Close = (%d, %d), want (1, 1)", reg, unreg)
		}
		// Wait briefly for kernel reaping of the child process.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && (Running(clientPID) || Running(childPID)) {
			time.Sleep(20 * time.Millisecond)
		}
		if Running(clientPID) || Running(childPID) {
			t.Fatalf("processes still running after Close: client=%v child=%v", Running(clientPID), Running(childPID))
		}
		if _, err := s.Stdin.Write([]byte("x")); err == nil {
			t.Error("expected Stdin to be closed after Close")
		}
		buf := make([]byte, 1)
		if _, err := s.Stdout.Read(buf); err == nil {
			t.Error("expected Stdout to be closed after Close")
		}
	})

	t.Run("nil supervisor still ends child tree", func(t *testing.T) {
		s, err := OpenStream(env, []string{"sh", "-c", "sleep 60 & echo $!; wait"}, nil, "", nil, nil)
		if err != nil {
			t.Fatalf("OpenStream(nil supervisor) failed: %v", err)
		}
		line, err := bufio.NewReader(s.Stdout).ReadString('\n')
		if err != nil {
			s.Close(2 * time.Second)
			t.Fatalf("reading child pid failed: %v", err)
		}
		childPID, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil || childPID <= 0 {
			s.Close(2 * time.Second)
			t.Fatalf("unexpected child pid %q: %v", line, err)
		}
		s.Close(2 * time.Second)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && Running(childPID) {
			time.Sleep(20 * time.Millisecond)
		}
		if Running(childPID) {
			t.Fatalf("child sleep %d still running after Close with nil supervisor", childPID)
		}
	})
}

// TestForwardUnregistersOnDisconnectAndClose verifies Forward.serve unregisters its client when a connection closes
// and Forward.close unregisters every remaining active client.
func TestForwardUnregistersOnDisconnectAndClose(t *testing.T) {
	requireBash(t)
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("sh not installed: %v", err)
	}
	// Run a simple cat client via ExecPrefix so stdin EOF terminates the stream cleanly without requiring python3.
	env := &fakeStreamEnv{prefix: []string{sh, "-c", "exec cat", "sh"}, tempDir: t.TempDir()}
	rec := newRecordedSupervisor()
	fwd, err := newForward(env, "127.0.0.1", 1, "", rec.sup)
	if err != nil {
		t.Fatalf("newForward failed: %v", err)
	}
	addr := "127.0.0.1:" + strconv.Itoa(fwd.Local)

	// 1. Single connection disconnects -> Forward.serve unregisters its client.
	conn1, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		fwd.close()
		t.Fatalf("dial 1 failed: %v", err)
	}
	rec.waitFor(t, func() bool {
		reg, _ := rec.totals()
		return reg >= 1
	})
	conn1.Close()
	rec.waitFor(t, func() bool {
		reg, unreg := rec.totals()
		return reg == 1 && unreg == 1
	})

	// 2. Two active connections -> Forward.close unregisters both.
	conn2, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		fwd.close()
		t.Fatalf("dial 2 failed: %v", err)
	}
	defer conn2.Close()
	conn3, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		fwd.close()
		t.Fatalf("dial 3 failed: %v", err)
	}
	defer conn3.Close()
	rec.waitFor(t, func() bool {
		reg, _ := rec.totals()
		return reg >= 3
	})
	fwd.close()
	rec.waitFor(t, func() bool {
		reg, unreg := rec.totals()
		return reg == 3 && unreg == 3
	})
}

// TestProcessTableSpawnAndReapUnregistersClient verifies processTable.spawn in a streaming sandbox registers the client
// with the supervisor and reap unregisters it.
func TestProcessTableSpawnAndReapUnregistersClient(t *testing.T) {
	requireBash(t)
	env := &fakeStreamEnv{prefix: []string{"env"}, tempDir: t.TempDir()}
	rec := newRecordedSupervisor()
	table := &processTable{supervisor: rec.sup}

	live, err := table.spawn(env, []string{"sleep", "60"}, nil)
	if err != nil {
		t.Fatalf("spawn failed: %v", err)
	}
	rec.waitFor(t, func() bool {
		reg, unreg := rec.totals()
		return reg == 1 && unreg == 0
	})
	table.reap(context.Background(), live)
	if reg, unreg := rec.totals(); reg != 1 || unreg != 1 {
		t.Fatalf("supervisor totals after reap = (%d, %d), want (1, 1)", reg, unreg)
	}
	if _, err := os.Stat(live.pidfile); err == nil {
		_ = os.Remove(live.pidfile)
	}
}
