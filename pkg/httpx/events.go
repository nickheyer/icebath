package httpx

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
)

// Events writes Server-Sent Events (SSE) to an HTTP response until the client disconnects.
type Events struct {
	mu      sync.Mutex
	w       http.ResponseWriter
	flusher http.Flusher
	gone    bool
}

// NewEvents writes SSE response headers with status 200 and returns an Events stream.
func NewEvents(w http.ResponseWriter) *Events {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	e := &Events{w: w, flusher: flusher}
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
	return true
}
