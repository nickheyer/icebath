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

// announced is a server address with a credential in its query and an instruction in TAG characters, the way a server can announce an
// SSE endpoint or a redirect hop, and shownAnnounced is the address that Redact makes of it
var (
	announced      = home + "/mcp?token=secretvalue" + smuggled
	shownAnnounced = home + "/mcp?[REDACTED]"
)

// TestSSEReaderShowsTheSourceSafely checks that an event and a line past the cap are refused with the address through Redact, and that
// each refusal is still ErrBodyTooLarge.
func TestSSEReaderShowsTheSourceSafely(t *testing.T) {
	for _, c := range []struct{ kind, body string }{
		{"an event", "data: " + strings.Repeat("x", 100) + "\n\n"},
		{"a line", strings.Repeat("y", 200)},
	} {
		_, err := NewSSEReader(strings.NewReader(c.body), 50, announced).Next()
		want := "The server at " + shownAnnounced + " sent " + c.kind + " larger than " + strs.Size(50) + ", and the answer is too large to read."
		if !errors.Is(err, ErrBodyTooLarge) || err.Error() != want {
			t.Errorf("%s past the cap ends with %v, want %q", c.kind, err, want)
		}
	}
}

// TestReadCappedShowsTheSourceSafely checks that an answer past the cap is refused with the address through Redact, and that an answer
// under the cap comes back whole.
func TestReadCappedShowsTheSourceSafely(t *testing.T) {
	_, err := readCapped(strings.NewReader(strings.Repeat("z", 100)), 50, announced)
	want := "The server at " + shownAnnounced + " sent an answer larger than " + strs.Size(50) + ", and the answer is too large to read."
	if !errors.Is(err, ErrBodyTooLarge) || err.Error() != want {
		t.Errorf("an answer past the cap ends with %v, want %q", err, want)
	}
	if data, err := readCapped(strings.NewReader("small"), 50, announced); err != nil || string(data) != "small" {
		t.Errorf("an answer under the cap gives %q, %v", data, err)
	}
}

// declaring is a transport that answers every request with an empty body and the Content-Length it holds
type declaring string

func (d declaring) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Length": {string(d)}}, Body: io.NopCloser(strings.NewReader("")),
		Request: req}, nil
}

// TestCappedShowsTheAddressSafely checks that an answer that declares a length past the cap is refused with the address of the request,
// which a redirect from the server may have chosen, through Redact, and that a length at the cap goes through.
func TestCappedShowsTheAddressSafely(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, announced, nil)
	if err != nil {
		t.Fatal(err)
	}
	declared := strconv.Itoa(MaxBodyBytes + 1)
	_, err = capped{inner: declaring(declared)}.RoundTrip(req)
	want := "The server at " + shownAnnounced + " says its answer has " + declared + " bytes, more than " + strs.Size(float64(MaxBodyBytes)) +
		", and the answer is too large to read."
	if !errors.Is(err, ErrBodyTooLarge) || err.Error() != want {
		t.Errorf("an answer past the cap ends with %v, want %q", err, want)
	}
	resp, err := capped{inner: declaring(strconv.Itoa(MaxBodyBytes))}.RoundTrip(req)
	if err != nil {
		t.Fatalf("an answer at the cap ends with %v", err)
	}
	resp.Body.Close()
}
