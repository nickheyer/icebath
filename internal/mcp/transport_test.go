package mcp

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/pkg/strs"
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
