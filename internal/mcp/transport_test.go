package mcp

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// announced contains a query credential and Unicode TAG characters to verify Redact masks both.
var (
	announced      = home + "/mcp?token=secretvalue" + smuggled
	shownAnnounced = home + "/mcp?[REDACTED]"
)

// TestSSEReaderShowsTheSourceSafely verifies that oversized events and lines fail with ErrBodyTooLarge and a redacted source URL.
func TestSSEReaderShowsTheSourceSafely(t *testing.T) {
	for _, c := range []struct{ kind, body string }{
		{"an event", "data: " + strings.Repeat("x", 100) + "\n\n"},
		{"a line", strings.Repeat("y", 200)},
	} {
		_, err := NewSSEReader(strings.NewReader(c.body), 50, announced).Next()
		want := "server at " + shownAnnounced + " sent " + c.kind + " larger than " + strs.Size(50) + ": response exceeds size limit"
		if !errors.Is(err, ErrBodyTooLarge) || err.Error() != want {
			t.Errorf("%s error = %v, want %q", c.kind, err, want)
		}
	}
}

// events reads every event of body with a reader limited to limit bytes, and returns them with the error that ended the body.
func events(body string, limit int) (*SSEReader, []*SSEEvent, error) {
	reader := NewSSEReader(strings.NewReader(body), limit, "test")
	var read []*SSEEvent
	for {
		event, err := reader.Next()
		if err != nil {
			return reader, read, err
		}
		read = append(read, event)
	}
}

// TestSSEReaderKeepsTheLastWholeEventID verifies that the last event ID is committed only when an event arrives whole, so an event the
// stream cut short is returned marked cut with its ID left uncommitted, and that id and retry fields count only from whole lines.
func TestSSEReaderKeepsTheLastWholeEventID(t *testing.T) {
	reader, read, err := events("id: event-1\ndata: a\n\n: keepalive\n\nid: event-2\nretry: 7\ndata: {\"jsonrpc\"", MaxBodyBytes)
	if err != io.EOF || len(read) != 3 {
		t.Fatalf("read %d events ending with %v, want 3 ending with EOF", len(read), err)
	}
	if read[0].ID != "event-1" || read[0].Data != "a" || read[0].cut || read[1].ID != "event-1" || read[1].cut {
		t.Errorf("whole events = %+v and %+v, want event-1 with data a, then a keepalive carrying event-1", read[0], read[1])
	}
	if cut := read[2]; cut.ID != "event-2" || cut.Data != `{"jsonrpc"` || !cut.cut {
		t.Errorf("cut event = %+v, want event-2 marked cut", cut)
	}
	if reader.at.last != "event-1" || !reader.at.hinted || reader.at.retry != 7*time.Millisecond {
		t.Errorf("cursor = %+v, want last event-1 and a 7ms reconnection time", reader.at)
	}
	reader, read, err = events("id: event-1\nretry: 5\n\ndata: b\nretry: 9\nid: event-3", MaxBodyBytes)
	if err != io.EOF || len(read) != 2 || read[1].ID != "event-1" || read[1].Data != "b" || !read[1].cut {
		t.Fatalf("read %+v ending with %v, want a cut event carrying event-1 after the first", read, err)
	}
	if reader.at.last != "event-1" || reader.at.retry != 9*time.Millisecond {
		t.Errorf("cursor = %+v, want last event-1 and the 9ms retry of the whole line, ignoring the id with no line end", reader.at)
	}
}

// TestSSEReaderPassesOverAnOversizedEvent verifies that an event over the limit makes a reconnect resume after its ID when that arrived
// before the limit, and start afresh otherwise.
func TestSSEReaderPassesOverAnOversizedEvent(t *testing.T) {
	big := strings.Repeat("x", 100)
	for _, c := range []struct{ body, want string }{
		{"id: event-1\n\nid: event-2\ndata: " + big + "\n\n", "event-2"},
		{"id: event-1\n\ndata: " + big + "\nid: event-2\n\n", ""},
		{"id: event-1\n\n" + big, ""},
	} {
		reader, read, err := events(c.body, 50)
		if !errors.Is(err, ErrBodyTooLarge) || len(read) != 1 {
			t.Errorf("%q: read %d events ending with %v, want 1 ending with ErrBodyTooLarge", c.body, len(read), err)
		}
		if reader.at.last != c.want {
			t.Errorf("%q: last event ID after the oversized event = %q, want %q", c.body, reader.at.last, c.want)
		}
	}
}

// TestReconnectWaitHasAFloor verifies that a server's retry hint is followed but never below resumeLeast, and that without a hint the
// wait grows with each try up to resumeMost.
func TestReconnectWaitHasAFloor(t *testing.T) {
	if got := (&cursor{hinted: true}).delay(0); got != resumeLeast {
		t.Errorf("wait for a zero hint = %v, want %v", got, resumeLeast)
	}
	if got := (&cursor{retry: 2 * time.Second, hinted: true}).delay(3); got != 2*time.Second {
		t.Errorf("wait for a 2s hint = %v, want 2s", got)
	}
	if first, later, last := (&cursor{}).delay(0), (&cursor{}).delay(1), (&cursor{}).delay(50); first != resumeWait ||
		later != time.Duration(float64(resumeWait)*resumeGrowth) || last != resumeMost {
		t.Errorf("unhinted waits = %v, %v, %v, want %v growing by %v up to %v", first, later, last, resumeWait, resumeGrowth, resumeMost)
	}
	// A standalone stream keeps reopening for as long as the session lives, so the wait stays at its ceiling however many tries pass.
	for _, n := range []int{57, 100, 10000} {
		if got := (&cursor{}).delay(n); got != resumeMost {
			t.Errorf("unhinted wait for try %d = %v, want %v", n, got, resumeMost)
		}
	}
}

// TestReadCappedShowsTheSourceSafely verifies that readCapped enforces the byte cap with a redacted source URL and returns smaller payloads intact.
func TestReadCappedShowsTheSourceSafely(t *testing.T) {
	_, err := readCapped(strings.NewReader(strings.Repeat("z", 100)), 50, announced)
	want := "server at " + shownAnnounced + " sent a response larger than " + strs.Size(50) + ": response exceeds size limit"
	if !errors.Is(err, ErrBodyTooLarge) || err.Error() != want {
		t.Errorf("oversized response error = %v, want %q", err, want)
	}
	if data, err := readCapped(strings.NewReader("small"), 50, announced); err != nil || string(data) != "small" {
		t.Errorf("readCapped(small) = %q, %v", data, err)
	}
}

// declaring is a mock RoundTripper returning an empty body with the given Content-Length header.
type declaring string

func (d declaring) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Length": {string(d)}}, Body: io.NopCloser(strings.NewReader("")),
		Request: req}, nil
}

// TestCappedShowsTheAddressSafely verifies that capped rejects oversized Content-Length responses with a redacted URL and allows responses at the limit.
func TestCappedShowsTheAddressSafely(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, announced, nil)
	if err != nil {
		t.Fatal(err)
	}
	declared := strconv.Itoa(MaxBodyBytes + 1)
	_, err = capped{inner: declaring(declared)}.RoundTrip(req)
	want := "server at " + shownAnnounced + " declared Content-Length of " + declared + " bytes (limit " + strs.Size(float64(MaxBodyBytes)) +
		"): response exceeds size limit"
	if !errors.Is(err, ErrBodyTooLarge) || err.Error() != want {
		t.Errorf("oversized Content-Length error = %v, want %q", err, want)
	}
	resp, err := capped{inner: declaring(strconv.Itoa(MaxBodyBytes))}.RoundTrip(req)
	if err != nil {
		t.Fatalf("response at limit failed: %v", err)
	}
	resp.Body.Close()
}
