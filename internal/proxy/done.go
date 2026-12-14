package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
)

// doneFrame is the terminal frame a strict OpenAI-compatible client waits for at the end of a stream.
var doneFrame = []byte("data: [DONE]\n\n")

// Bounds on SSE line and event buffering while watching for a missing [DONE] frame.
const (
	maxTrackedSSEBytes = 4 << 20
	maxTrackedSSELines = 4096
)

// tracker watches the bytes of a forwarded event stream, never changing them, and says whether one [DONE] frame belongs after a clean
// end of the upstream stream. It allows one only after a choice with a finish reason or a lastOne mark, and never after an error event,
// a malformed event, an interrupted stream, or a stream that already sent [DONE].
type tracker struct {
	done, finished, last, failed, malformed, interrupted bool
	// Bytes of the current line not yet ended by a newline, and the data lines of the event not yet ended by a blank line.
	pending   []byte
	data      [][]byte
	dataBytes int
}

// feed reads a forwarded chunk.
func (t *tracker) feed(chunk []byte) {
	if t.malformed {
		return
	}
	if len(t.pending)+len(chunk) > maxTrackedSSEBytes {
		t.pending, t.data, t.dataBytes, t.malformed = nil, nil, 0, true
		return
	}
	t.pending = append(t.pending, chunk...)
	for {
		end := bytes.IndexByte(t.pending, '\n')
		if end < 0 {
			return
		}
		line := bytes.Clone(t.pending[:end])
		t.pending = t.pending[end+1:]
		t.line(line)
		if t.malformed || len(t.data) > maxTrackedSSELines || t.dataBytes > maxTrackedSSEBytes {
			t.pending, t.data, t.dataBytes, t.malformed = nil, nil, 0, true
			return
		}
	}
}

// interrupt records that the upstream stream ended with an error or a cancel, so no [DONE] is added.
func (t *tracker) interrupt() {
	t.interrupted = true
}

// blocked reports whether something the stream carried rules out adding [DONE].
func (t *tracker) blocked() bool {
	return t.done || t.failed || t.malformed
}

// owed reports whether one [DONE] frame should be appended after the upstream stream ended cleanly. A last line without a newline and
// a last event without its closing blank line are read first.
func (t *tracker) owed() bool {
	if t.interrupted || t.blocked() {
		return false
	}
	if len(t.pending) > 0 {
		line := t.pending
		t.pending = nil
		t.line(line)
	}
	t.dispatch()
	if t.blocked() {
		return false
	}
	return t.finished || t.last
}

// line reads one stream line: a blank line ends an event, and a data line adds to it.
func (t *tracker) line(line []byte) {
	line = bytes.TrimSuffix(line, []byte("\r"))
	if len(line) == 0 {
		t.dispatch()
		return
	}
	value, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return
	}
	// One event may span several data lines joined with newlines, so a JSON event split across lines is read whole.
	trimmed := bytes.TrimSpace(value)
	t.data = append(t.data, trimmed)
	t.dataBytes += len(trimmed)
}

// dispatch reads the event its data lines make up.
func (t *tracker) dispatch() {
	if len(t.data) == 0 {
		return
	}
	payload := bytes.TrimSpace(bytes.Join(t.data, []byte("\n")))
	t.data, t.dataBytes = nil, 0
	if string(payload) == "[DONE]" {
		t.done = true
		return
	}
	if len(payload) == 0 {
		return
	}
	var parsed any
	if err := json.Unmarshal(payload, &parsed); err != nil {
		t.malformed = true
		return
	}
	event, ok := parsed.(map[string]any)
	if !ok {
		return
	}
	if event["error"] != nil {
		t.failed = true
		return
	}
	// Relabelled upstreams send lastOne as true, 1, or "true".
	switch last := event["lastOne"].(type) {
	case bool:
		t.last = t.last || last
	case float64:
		t.last = t.last || last == 1
	case string:
		t.last = t.last || last == "true"
	}
	choices, _ := event["choices"].([]any)
	for _, choice := range choices {
		fields, ok := choice.(map[string]any)
		if !ok {
			continue
		}
		reason := fields["finish_reason"]
		if reason == nil {
			continue
		}
		t.finished = true
		// A finish reason shaped like an error never earns a [DONE].
		if text, ok := reason.(string); ok && (strings.EqualFold(text, "error") || strings.EqualFold(text, "provider_error")) {
			t.failed = true
		}
	}
}

// streamed reports whether header announces an event stream body.
func streamed(header http.Header) bool {
	return strings.Contains(strings.ToLower(header.Get("Content-Type")), "text/event-stream")
}
