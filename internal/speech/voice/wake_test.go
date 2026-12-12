package voice

import (
	"errors"
	"sync"
	"testing"
	"time"
)

// wakeFrames is a hotword engine that hears the wake word in every frame whose first sample is 1, and records what was done to it.
type wakeFrames struct {
	mu     sync.Mutex
	closed int
	// late is set when a frame reached the engine after it was closed.
	late bool
}

func (w *wakeFrames) FrameLength() int { return 4 }

func (w *wakeFrames) Process(frame []int16) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed > 0 {
		w.late = true
	}
	return frame[0] == 1, nil
}

func (w *wakeFrames) Reset() error { return nil }

func (w *wakeFrames) Close() {
	w.mu.Lock()
	w.closed++
	w.mu.Unlock()
}

func (w *wakeFrames) state() (closed int, late bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed, w.late
}

// TestClosedDetectorStaysStopped verifies that a detector fed by a client wakes on its frames, keeps its engine across a halt and a
// second start, closes the engine exactly once, and after that neither starts again nor hands the engine another frame.
func TestClosedDetectorStaysStopped(t *testing.T) {
	engine := &wakeFrames{}
	d := newDetector(engine, nil, nil, true)
	woke := make(chan struct{}, 4)
	d.onWake = func() { woke <- struct{}{} }
	// One engine frame of 16-bit little-endian samples whose first sample is 1.
	phrase := []byte{1, 0, 0, 0, 0, 0, 0, 0}
	if err := d.start(); err != nil {
		t.Fatalf("start() = %v", err)
	}
	d.feed(phrase)
	select {
	case <-woke:
	case <-time.After(5 * time.Second):
		t.Fatal("the fed wake phrase never woke the listener")
	}
	d.halt()
	if d.running() {
		t.Fatal("the detector still runs after halt()")
	}
	if closed, _ := engine.state(); closed != 0 {
		t.Fatalf("halt() closed the engine %d times, want it kept for the next start", closed)
	}
	if err := d.start(); err != nil || !d.running() {
		t.Fatalf("start() after halt() = %v (running %t), want a running detector", err, d.running())
	}
	d.close()
	d.close()
	if d.running() {
		t.Fatal("the detector still runs after close()")
	}
	if err := d.start(); !errors.Is(err, errStopped) {
		t.Fatalf("start() after close() = %v, want errStopped", err)
	}
	d.feed(phrase)
	if closed, late := engine.state(); closed != 1 || late {
		t.Fatalf("after close(): engine closed %d times, frame after close %t, want one close and no late frame", closed, late)
	}
}
