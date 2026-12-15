package terminal

import (
	"cmp"
	"errors"
	"io"
	"os"
	"sync"
	"time"
)

// finalGrace bounds reads draining remaining buffered data from an output pipe. Because an already-expired deadline returns immediately
// without reading, deadlines are pushed forward by this margin.
const finalGrace = 10 * time.Millisecond

// tap manages one reader's turn on a process output pipe. While the process runs, reads block without a timer until rouse interrupts the
// wait from another goroutine, switching to bounded reads. The underlying pipe outlives tap so foreground waits can transfer it to a
// background job reader.
type tap struct {
	f *os.File
	// Whether the pipe takes read deadlines, which is how a wait on it is ended and bounded.
	timed bool
	// Orders rouse with the deadlines the reader sets, so the passed deadline that ends a wait is never lifted by the reader.
	mu           sync.Mutex
	roused, over bool
}

func newTap(f *os.File) *tap {
	return &tap{f: f, timed: f.SetReadDeadline(time.Time{}) == nil}
}

// rouse ends the wait the reader is in and makes every later wait return at once.
func (t *tap) rouse() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.over {
		return
	}
	t.roused = true
	if t.timed {
		// Setting an expired deadline interrupts the active blocking read and fails immediate subsequent reads.
		_ = t.f.SetReadDeadline(time.Unix(1, 0))
	}
}

func (t *tap) isRoused() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.roused
}

// end closes the tap, so a rouse that comes late leaves the pipe's deadline to the next reader.
func (t *tap) end() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.over = true
}

// wait reads with no time limit. It reports ready=false with no error once the tap is roused, and an error when the pipe ends.
func (t *tap) wait(buf []byte) (int, bool, error) {
	if !t.timed {
		for {
			n, ready, err := readUnpolled(t.f, buf, 200*time.Millisecond)
			if ready || err != nil || t.isRoused() {
				return n, ready, err
			}
		}
	}
	t.mu.Lock()
	if t.roused {
		t.mu.Unlock()
		return 0, false, nil
	}
	// A deadline an earlier reader left on the pipe must not end this wait.
	_ = t.f.SetReadDeadline(time.Time{})
	t.mu.Unlock()
	return chunkOf(t.f.Read(buf))
}

// within reads, waiting at most limit for output before it reports ready=false.
func (t *tap) within(buf []byte, limit time.Duration) (int, bool, error) {
	if !t.timed {
		return readUnpolled(t.f, buf, limit)
	}
	t.mu.Lock()
	err := t.f.SetReadDeadline(time.Now().Add(limit))
	t.mu.Unlock()
	if err != nil {
		return 0, false, err
	}
	n, err := t.f.Read(buf)
	t.mu.Lock()
	if !t.roused {
		_ = t.f.SetReadDeadline(time.Time{})
	}
	t.mu.Unlock()
	return chunkOf(n, err)
}

// chunkOf turns the result of a read with a deadline into the bytes read, whether any arrived, and the error that ended the pipe.
func chunkOf(n int, err error) (int, bool, error) {
	switch {
	case n > 0:
		return n, true, nil
	case errors.Is(err, os.ErrDeadlineExceeded):
		return 0, false, nil
	}
	return 0, false, cmp.Or(err, io.EOF)
}

// exitOf returns a channel that closes once p has exited.
func exitOf(p Proc) <-chan struct{} {
	if doner, ok := p.(interface{ Done() <-chan struct{} }); ok {
		return doner.Done()
	}
	gone := make(chan struct{})
	go func() {
		p.Wait(0)
		close(gone)
	}()
	return gone
}
