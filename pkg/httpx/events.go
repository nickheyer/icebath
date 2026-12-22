package httpx

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// BeatEvery is the longest an event stream with Keepalive stays quiet, within the idle timeouts of common proxies.
const BeatEvery = 15 * time.Second

// Events writes Server-Sent Events (SSE) to an HTTP response until the client disconnects.
type Events struct {
	mu      sync.Mutex
	w       http.ResponseWriter
	flusher http.Flusher
	gone    bool
	// When the stream last wrote something
	wrote time.Time
}

// NewEvents writes SSE response headers with status 200 and returns an Events stream.
func NewEvents(w http.ResponseWriter) *Events {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	e := &Events{w: w, flusher: flusher, wrote: time.Now()}
	e.flush()
	return e
}

func (e *Events) flush() {
	if e.flusher != nil {
		e.flusher.Flush()
	}
}

// Send writes an SSE event (marshaling non-string data as JSON) and returns false once the client disconnects.
func (e *Events) Send(name string, data any) bool {
	var body string
	switch value := data.(type) {
	case string:
		body = value
	default:
		encoded, err := json.Marshal(data)
		if err != nil {
			return false
		}
		body = string(encoded)
	}
	var out strings.Builder
	if clean := cleanSSEField(name); clean != "" {
		out.WriteString("event: " + clean + "\n")
	}
	normalized := strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\r", "\n")
	for line := range strings.SplitSeq(normalized, "\n") {
		out.WriteString("data: " + line + "\n")
	}
	out.WriteString("\n")
	return e.write(out.String())
}

// cleanSSEField strips CR and LF characters so field values cannot inject extra SSE frames or headers.
func cleanSSEField(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, s)
}

// Beat writes an SSE keepalive comment and returns false once the client disconnects.
func (e *Events) Beat() bool {
	return e.write(": keepalive\n\n")
}

// Keepalive writes a keepalive comment each time the stream was quiet for every (BeatEvery when every is not positive), until the
// client disconnects or stop is called. stop returns once no comment can be written any more, so a handler calls it before it returns.
func (e *Events) Keepalive(every time.Duration) (stop func()) {
	if every <= 0 {
		every = BeatEvery
	}
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		timer := time.NewTimer(every)
		defer timer.Stop()
		for {
			select {
			case <-quit:
				return
			case <-timer.C:
			}
			if wait := every - e.quiet(); wait > 0 {
				timer.Reset(wait)
				continue
			}
			if !e.Beat() {
				return
			}
			timer.Reset(every)
		}
	}()
	return sync.OnceFunc(func() {
		close(quit)
		<-done
	})
}

// quiet returns how long the stream wrote nothing.
func (e *Events) quiet() time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	return time.Since(e.wrote)
}

func (e *Events) write(text string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.gone {
		return false
	}
	if _, err := io.WriteString(e.w, text); err != nil {
		e.gone = true
		return false
	}
	e.flush()
	e.wrote = time.Now()
	return true
}
