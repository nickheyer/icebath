package terminal

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// TestTapWaitEndsOnRouseAndKeepsThePipeForTheNextReader verifies rouse wakes a blocked tap.wait, ending the tap lets
// the next tap read without inheriting a stale deadline, and a late rouse on the ended tap does not disturb the new one.
func TestTapWaitEndsOnRouseAndKeepsThePipeForTheNextReader(t *testing.T) {
	t.Parallel()
	r, w, err := OutputPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	type waitResult struct {
		data  string
		ready bool
		err   error
	}

	t1 := newTap(r)
	got1 := make(chan waitResult, 1)
	go func() {
		buf := make([]byte, 64)
		n, ready, err := t1.wait(buf)
		got1 <- waitResult{data: string(buf[:n]), ready: ready, err: err}
	}()
	select {
	case res := <-got1:
		t.Fatalf("t1.wait returned before rouse: %+v", res)
	case <-time.After(30 * time.Millisecond):
	}
	t1.rouse()
	select {
	case res := <-got1:
		if res.err != nil || res.ready || res.data != "" {
			t.Fatalf("t1.wait after rouse = %+v, want {data:\"\" ready:false err:nil}", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("t1.wait did not return after rouse")
	}

	if _, err := w.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	t1.end()

	t2 := newTap(r)
	defer t2.end()
	buf := make([]byte, 64)
	n, ready, err := t2.wait(buf)
	if err != nil || !ready || string(buf[:n]) != "x" {
		t.Fatalf("t2.wait after t1.end = (%q, %v, %v), want (\"x\", true, nil)", string(buf[:n]), ready, err)
	}

	got2 := make(chan waitResult, 1)
	go func() {
		buf2 := make([]byte, 64)
		n, ready, err := t2.wait(buf2)
		got2 <- waitResult{data: string(buf2[:n]), ready: ready, err: err}
	}()
	select {
	case res := <-got2:
		t.Fatalf("t2.wait returned before data arrived: %+v", res)
	case <-time.After(30 * time.Millisecond):
	}
	t1.rouse()
	select {
	case res := <-got2:
		t.Fatalf("t1.rouse after t1.end interrupted t2.wait: %+v", res)
	case <-time.After(30 * time.Millisecond):
	}
	if _, err := w.Write([]byte("y")); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-got2:
		if res.err != nil || !res.ready || res.data != "y" {
			t.Fatalf("t2.wait after write = %+v, want {data:\"y\" ready:true err:nil}", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("t2.wait did not return after write")
	}
}

// TestTapWithinReadsWhatThePipeHolds verifies tap.within returns buffered pipe bytes, reports ready=false when idle,
// and returns io.EOF once the write end closes.
func TestTapWithinReadsWhatThePipeHolds(t *testing.T) {
	t.Parallel()
	r, w, err := OutputPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	tp := newTap(r)
	defer tp.end()
	if _, err := w.Write([]byte("abc")); err != nil {
		w.Close()
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, ready, err := tp.within(buf, finalGrace)
	if err != nil || !ready || n != 3 || string(buf[:n]) != "abc" {
		w.Close()
		t.Fatalf("first within = (%q, %v, %v), want (\"abc\", true, nil)", string(buf[:n]), ready, err)
	}
	n, ready, err = tp.within(buf, finalGrace)
	if err != nil || ready || n != 0 {
		w.Close()
		t.Fatalf("empty within = (%d, %v, %v), want (0, false, nil)", n, ready, err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	n, ready, err = tp.within(buf, finalGrace)
	if !errors.Is(err, io.EOF) || ready || n != 0 {
		t.Fatalf("within after close = (%d, %v, %v), want (0, false, io.EOF)", n, ready, err)
	}
}

// TestPipeReaderTakesWhatThePipeHoldsWhenAskedToFinish verifies readPipe drains buffered bytes and closes readerDone
// when finishRequested is set even while the write end of the pipe stays open.
func TestPipeReaderTakesWhatThePipeHoldsWhenAskedToFinish(t *testing.T) {
	t.Parallel()

	t.Run("drains output written before finishRequested while write end stays open", func(t *testing.T) {
		rPipe, wPipe, err := OutputPipe()
		if err != nil {
			t.Fatal(err)
		}
		defer rPipe.Close()
		defer wPipe.Close()

		proc := &HostProc{out: rPipe, done: make(chan struct{}), code: 0}
		jobs := newJobs(&Terminal{})
		j := newJob("proc_finish_live", "command", "")
		j.Persist = true
		j.proc = proc
		jobs.track(j, func() { jobs.readPipe(j) })

		if _, err := wPipe.Write([]byte("first ")); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			j.mu.Lock()
			seen := j.output
			j.mu.Unlock()
			if strings.Contains(seen, "first ") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("reader did not ingest initial output; output=%q", seen)
			}
			time.Sleep(5 * time.Millisecond)
		}

		if _, err := wPipe.Write([]byte("second")); err != nil {
			t.Fatal(err)
		}
		close(proc.done)
		j.finishRequested.set()

		select {
		case <-j.readerDone:
		case <-time.After(5 * time.Second):
			t.Fatal("pipe reader did not finish after finishRequested")
		}
		j.mu.Lock()
		got := j.output
		exited := j.exited
		j.mu.Unlock()
		if !exited {
			t.Fatal("job was not marked exited")
		}
		if got != "first second" {
			t.Fatalf("job output = %q, want %q", got, "first second")
		}
	})

	t.Run("drains already buffered bytes when finishRequested is already set", func(t *testing.T) {
		rPipe, wPipe, err := OutputPipe()
		if err != nil {
			t.Fatal(err)
		}
		defer rPipe.Close()
		defer wPipe.Close()

		if _, err := wPipe.Write([]byte("queued output")); err != nil {
			t.Fatal(err)
		}
		proc := &HostProc{out: rPipe, done: make(chan struct{}), code: 0}
		close(proc.done)
		jobs := newJobs(&Terminal{})
		j := newJob("proc_finish_queued", "command", "")
		j.Persist = true
		j.proc = proc
		j.finishRequested.set()
		jobs.track(j, func() { jobs.readPipe(j) })

		select {
		case <-j.readerDone:
		case <-time.After(5 * time.Second):
			t.Fatal("pipe reader did not finish when finishRequested was set")
		}
		j.mu.Lock()
		got := j.output
		j.mu.Unlock()
		if got != "queued output" {
			t.Fatalf("job output = %q, want %q", got, "queued output")
		}
	})
}
