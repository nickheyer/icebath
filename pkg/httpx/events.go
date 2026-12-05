package httpx

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
)

// An answer of server-sent events written as it is made, which stops writing once the reader went
type Events struct {
	mu      sync.Mutex
	w       http.ResponseWriter
	flusher http.Flusher
	gone    bool
}

// Begins an answer of events: the headers of a stream no proxy holds back, status 200, sent at once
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

// Send sends one event: its name when the name is not empty, and its data, with text sent unchanged and any other value as JSON. It
// returns false after the reader disconnects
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
	if name != "" {
		out.WriteString("event: " + name + "\n")
	}
	for line := range strings.SplitSeq(body, "\n") {
		out.WriteString("data: " + line + "\n")
	}
	out.WriteString("\n")
	return e.write(out.String())
}

// Says the stream still lives, as a line no reader takes as an event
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
