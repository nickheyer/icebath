package httpx

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestEventsSanitizesNameAndNormalizesCarriageReturns(t *testing.T) {
	rec := httptest.NewRecorder()
	events := NewEvents(rec)
	if !events.Send("update\r\nevent: injected", "first\rsecond") {
		t.Fatal("Send returned false")
	}
	got := rec.Body.String()
	want := "event: updateevent: injected\ndata: first\ndata: second\n\n"
	if got != want {
		t.Fatalf("SSE frame = %q, want %q", got, want)
	}
	if strings.Count(got, "\n\n") != 1 {
		t.Fatalf("SSE output produced %d events, want 1: %q", strings.Count(got, "\n\n"), got)
	}
}

// listened records what an event stream writes, tells each write, and fails every write once the client went away.
type listened struct {
	header http.Header
	mu     sync.Mutex
	text   strings.Builder
	gone   bool
	wrote  chan struct{}
}

func newListened() *listened {
	return &listened{header: http.Header{}, wrote: make(chan struct{}, 64)}
}

func (l *listened) Header() http.Header { return l.header }

func (l *listened) WriteHeader(int) {}

func (l *listened) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.gone {
		return 0, errors.New("the client went away")
	}
	l.text.Write(p)
	select {
	case l.wrote <- struct{}{}:
	default:
	}
	return len(p), nil
}

// said returns everything written so far.
func (l *listened) said() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// await waits for a write after which ready reports true, failing the test after 5 seconds.
func (l *listened) await(t *testing.T, ready func(said string) bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for !ready(l.said()) {
		select {
		case <-l.wrote:
		case <-deadline:
			t.Fatalf("the stream wrote %q in 5 seconds", l.said())
		}
	}
}

// TestKeepaliveBeatsOnlyAfterTheStreamWasQuiet verifies the first keepalive comment after an event comes once the stream wrote
// nothing for the whole interval, and that none is written after stop returned.
func TestKeepaliveBeatsOnlyAfterTheStreamWasQuiet(t *testing.T) {
	w := newListened()
	events := NewEvents(w)
	const every = 100 * time.Millisecond
	stop := events.Keepalive(every)
	sent := time.Now()
	if !events.Send("tick", "1") {
		t.Fatal("Send returned false")
	}
	w.await(t, func(said string) bool {
		_, after, found := strings.Cut(said, "data: 1\n\n")
		return found && strings.Contains(after, ": keepalive\n\n")
	})
	if quiet := time.Since(sent); quiet < every {
		t.Fatalf("a keepalive comment came %s after an event, before the stream was quiet for %s", quiet, every)
	}
	stop()
	stop()
	before := w.said()
	time.Sleep(3 * every)
	if after := w.said(); after != before {
		t.Fatalf("the stream wrote %q after stop returned", strings.TrimPrefix(after, before))
	}
}

// TestKeepaliveEndsWhenTheClientWentAway verifies a stream whose client went away writes nothing more, and stop still returns.
func TestKeepaliveEndsWhenTheClientWentAway(t *testing.T) {
	w := newListened()
	events := NewEvents(w)
	w.mu.Lock()
	w.gone = true
	w.mu.Unlock()
	stop := events.Keepalive(10 * time.Millisecond)
	if events.Send("tick", "1") || events.Beat() {
		t.Fatal("a write to a client that went away reported success")
	}
	returned := make(chan struct{})
	go func() {
		stop()
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not return in 5 seconds")
	}
}
