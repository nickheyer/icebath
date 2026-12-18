package speech

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"runtime"
	"testing"
	"time"
)

func TestWorkerAskCancelsHungProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell worker test runs on Unix")
	}
	w, err := startWorker(exec.Command("/bin/sh", "-c", "exec sleep 60"), "test-hang")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if !w.Alive() {
		t.Fatal("fresh worker reported Alive() = false")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	var reply map[string]any
	start := time.Now()
	err = w.Ask(ctx, map[string]any{"ping": true}, &reply)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Ask(hung) err = %v, want context.DeadlineExceeded", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("Ask(hung) took %v to cancel", time.Since(start))
	}
	if w.Alive() {
		t.Fatal("worker still reported Alive() = true after canceled Ask")
	}
}

func TestWorkerCloseUnblocksHungAsk(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell worker test runs on Unix")
	}
	w, err := startWorker(exec.Command("/bin/sh", "-c", "exec sleep 60"), "test-close")
	if err != nil {
		t.Fatal(err)
	}
	w.closeGrace = 100 * time.Millisecond

	askDone := make(chan error, 1)
	go func() {
		var reply map[string]any
		askDone <- w.Ask(context.Background(), map[string]any{"ping": true}, &reply)
	}()

	// Wait briefly until Ask holds the worker gate and is blocked reading stdout.
	deadline := time.Now().Add(2 * time.Second)
	for len(w.gate) > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	closed := make(chan struct{})
	go func() {
		w.Close()
		close(closed)
	}()

	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("Close deadlocked behind hung Ask")
	}
	select {
	case err := <-askDone:
		if err == nil {
			t.Fatal("hung Ask unexpectedly succeeded after Close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hung Ask did not return after Close killed worker")
	}
	if w.Alive() {
		t.Fatal("worker reported Alive() = true after Close")
	}
}

func TestWorkerAliveTracksIdleExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell worker test runs on Unix")
	}
	w, err := startWorker(exec.Command("/bin/sh", "-c", "exit 0"), "test-exit")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	select {
	case <-w.done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker done channel did not close after process exited")
	}
	if w.Alive() {
		t.Fatal("exited worker reported Alive() = true")
	}
}

// askHeld starts a request the worker never answers and returns once it holds the worker gate, with the channel its result arrives on.
func askHeld(t *testing.T, w *Worker) <-chan error {
	t.Helper()
	asked := make(chan error, 1)
	go func() {
		var reply map[string]any
		asked <- w.Ask(context.Background(), map[string]any{"ping": true}, &reply)
	}()
	for deadline := time.Now().Add(5 * time.Second); len(w.gate) > 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("Ask never took the worker gate")
		}
	}
	return asked
}

// closeWithin closes w and fails the test when Close has not returned within limit.
func closeWithin(t *testing.T, w *Worker, limit time.Duration) {
	t.Helper()
	closed := make(chan struct{})
	go func() {
		w.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(limit):
		t.Fatal("Close did not return")
	}
}

// A process the worker started and left running ends with the worker, so a request in flight reads the end of the pipe that process
// held open instead of waiting on it.
func TestWorkerEndsWhatItStartedWithItself(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell worker test runs on Unix")
	}
	w, err := startWorker(exec.Command("/bin/sh", "-c", "sleep 30 & sleep 60"), "test-grandchild")
	if err != nil {
		t.Fatal(err)
	}
	w.closeGrace = time.Second
	asked := askHeld(t, w)
	closeWithin(t, w, 10*time.Second)
	select {
	case err := <-asked:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("Ask after Close = %v, want the end of a pipe nothing holds open any more", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Ask did not return after Close")
	}
}

// A process that left the worker's process tree and holds its pipe open outlives the worker, and neither Close nor a canceled request
// waits on the pipe it holds.
func TestWorkerNeverWaitsOnAPipeHeldOutsideItsTree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell worker test runs on Unix")
	}
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid is not installed")
	}
	const script = "setsid sleep 5 & sleep 60"

	w, err := startWorker(exec.Command("/bin/sh", "-c", script), "test-escaped-close")
	if err != nil {
		t.Fatal(err)
	}
	w.closeGrace = 100 * time.Millisecond
	asked := askHeld(t, w)
	closeWithin(t, w, 3*time.Second)
	select {
	case err := <-asked:
		if err == nil {
			t.Fatal("Ask unexpectedly succeeded after Close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Ask did not return after Close closed the pipe")
	}

	w, err = startWorker(exec.Command("/bin/sh", "-c", script), "test-escaped-cancel")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	var reply map[string]any
	start := time.Now()
	if err := w.Ask(ctx, map[string]any{"ping": true}, &reply); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled Ask err = %v, want context.DeadlineExceeded", err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("canceled Ask took %v to return", took)
	}
}
