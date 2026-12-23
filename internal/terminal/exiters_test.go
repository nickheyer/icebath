package terminal

import (
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// lost tracks a job recovered after a restart whose process has ended since, the way adoption leaves one with no output log, and
// returns it. The next look at the running jobs is the first to see that it ended.
func lost(t *testing.T, tm *Terminal, id, session, call string) *Job {
	t.Helper()
	child := exec.Command(os.Args[0], "-test.run=^$")
	if err := child.Run(); err != nil {
		t.Fatalf("running a process to its end: %v", err)
	}
	j := newJob(id, "serve", tm.config.Profile())
	j.Pid, j.hostPid, j.Detached, j.StartedAt = child.Process.Pid, true, true, time.Now()
	// A start time no process has, so a process that took the PID since reads as another one and the job still ends.
	j.start = 1
	j.Session, j.origin, j.Call, j.Config = session, session, call, tm.config
	tm.Jobs.mu.Lock()
	tm.Jobs.insertRunning(j)
	tm.Jobs.mu.Unlock()
	return j
}

// relooking is an Exiter that takes a lock of its own and looks up the running jobs under it, as the seal of the locked skills does.
type relooking struct {
	mu   *sync.Mutex
	jobs *Jobs
	done chan struct{}
}

func (relooking) Backends() []Backend { return nil }

func (l relooking) Exited(_ *config.Config, session, _ string) {
	l.mu.Lock()
	l.jobs.Running(session)
	l.mu.Unlock()
	close(l.done)
}

// TestJobEndSeenUnderAnExitersLockIsToldOffIt looks up the running jobs while holding the lock an Exiter takes, which is the first to
// see a recovered job gone, and checks that the look returns and the Exiter hears of the job once the lock is free, instead of the
// look calling the Exiter itself and waiting for a lock it holds.
func TestJobEndSeenUnderAnExitersLockIsToldOffIt(t *testing.T) {
	tm := heldHost(t)
	lost(t, tm, "proc_lost", "session-a", "call-1")
	var mu sync.Mutex
	listener := relooking{mu: &mu, jobs: tm.Jobs, done: make(chan struct{})}
	tm.Register(listener)
	looked := make(chan bool, 1)
	go func() {
		mu.Lock()
		running := tm.Jobs.Running("session-a")
		mu.Unlock()
		looked <- running
	}()
	select {
	case running := <-looked:
		if running {
			t.Fatal("Running reports a job whose process is gone")
		}
	case <-time.After(time.Minute):
		t.Fatal("looking up the running jobs under an Exiter's lock never returned")
	}
	select {
	case <-listener.done:
	case <-time.After(time.Minute):
		t.Fatal("the Exiter never heard of the job that ended")
	}
}

// panicking is an Exiter that panics on every job.
type panicking struct{}

func (panicking) Backends() []Backend { return nil }

func (panicking) Exited(*config.Config, string, string) { panic("an Exiter that fails") }

// naming is an Exiter that sends the session and tool call of each job it hears of.
type naming chan [2]string

func (naming) Backends() []Backend { return nil }

func (n naming) Exited(_ *config.Config, session, call string) { n <- [2]string{session, call} }

// TestExiterAfterAPanickingOneStillHearsTheJob registers an Exiter that panics ahead of one that listens, and checks the second hears
// of a job that ends, with its session and tool call.
func TestExiterAfterAPanickingOneStillHearsTheJob(t *testing.T) {
	tm := heldHost(t)
	tm.Register(panicking{})
	told := make(naming, 1)
	tm.Register(told)
	lost(t, tm, "proc_lost", "session-a", "call-1")
	tm.Jobs.Running("session-a")
	select {
	case got := <-told:
		if got != [2]string{"session-a", "call-1"} {
			t.Fatalf("heard of %q, want the job of session-a that call-1 started", got)
		}
	case <-time.After(time.Minute):
		t.Fatal("the Exiter registered after a panicking one never heard of the job")
	}
}

// slow is an Exiter that reports it was entered and returns only once released.
type slow struct {
	entered, release chan struct{}
	heard            *atomic.Bool
}

func (slow) Backends() []Backend { return nil }

func (s slow) Exited(*config.Config, string, string) {
	close(s.entered)
	<-s.release
	s.heard.Store(true)
}

// TestCloseWaitsForEveryExiterToHear ends a job whose Exiter is still busy, closes the jobs, and checks Close returns only once the
// Exiter returned, so a shutdown never drops what an ended job is still to be recorded with.
func TestCloseWaitsForEveryExiterToHear(t *testing.T) {
	tm := heldHost(t)
	listener := slow{entered: make(chan struct{}), release: make(chan struct{}), heard: &atomic.Bool{}}
	tm.Register(listener)
	lost(t, tm, "proc_lost", "session-a", "call-1")
	tm.Jobs.Running("session-a")
	select {
	case <-listener.entered:
	case <-time.After(time.Minute):
		t.Fatal("the Exiter never heard of the job that ended")
	}
	closed := make(chan struct{})
	go func() {
		tm.Jobs.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("Close returned while an Exiter was still hearing of a job")
	case <-time.After(200 * time.Millisecond):
	}
	close(listener.release)
	select {
	case <-closed:
	case <-time.After(time.Minute):
		t.Fatal("Close never returned after the Exiter did")
	}
	if !listener.heard.Load() {
		t.Fatal("Close returned before the Exiter finished")
	}
}

// TestHandedOverJobStillCountsForTheSessionThatStartedIt hands a running job to another session and checks that the tool call that
// started it still reads as running for the session that made the call, and for the session that owns the job since.
func TestHandedOverJobStillCountsForTheSessionThatStartedIt(t *testing.T) {
	tm := heldHost(t)
	j := newJob("proc_handed", "serve", tm.config.Profile())
	// This process is running for as long as the test is, and its start time is not compared.
	j.Pid, j.hostPid, j.Detached, j.StartedAt = os.Getpid(), true, true, time.Now()
	j.Session, j.origin, j.Call, j.Config = "session-child", "session-child", "call-1", tm.config
	tm.Jobs.mu.Lock()
	tm.Jobs.insertRunning(j)
	tm.Jobs.mu.Unlock()
	// The job is dropped before the host closes, so closing never signals this process.
	t.Cleanup(func() {
		tm.Jobs.mu.Lock()
		delete(tm.Jobs.running, j.ID)
		tm.Jobs.mu.Unlock()
	})
	if tm.Jobs.Transfer(tm.config, "session-child", j.ID, "session-parent", nil, "serves the pages") == nil {
		t.Fatal("Transfer refused a running job of the session")
	}
	for _, session := range []string{"session-child", "session-parent"} {
		if !tm.Jobs.Calling(session, "call-1") {
			t.Errorf("Calling(%q) = false for a handed-over job that still runs", session)
		}
	}
	if tm.Jobs.Calling("session-other", "call-1") {
		t.Error("Calling reports the job for a session that neither started nor owns it")
	}
}
