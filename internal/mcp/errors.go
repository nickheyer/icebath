package mcp

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"syscall"
)

// InvalidURLError reports a remote server URL missing a valid http or https scheme or host.
type InvalidURLError struct{ Msg string }

func (e *InvalidURLError) Error() string { return e.Msg }

// NonMCPError reports a remote server that returned non-MCP content such as an HTML page.
type NonMCPError struct{ Msg string }

func (e *NonMCPError) Error() string { return e.Msg }

// ValidURL trims raw and returns it if it is an http or https URL with a host.
func ValidURL(server string, raw any) (string, error) {
	bad := func(detail string) error {
		return &InvalidURLError{Msg: fmt.Sprintf("The URL for the MCP server %s cannot be used because %s.", server, detail)}
	}
	text, ok := raw.(string)
	if !ok {
		return "", bad("it is not text")
	}
	stripped := strings.TrimSpace(text)
	if stripped == "" {
		return "", bad("it is empty")
	}
	u, err := url.Parse(stripped)
	switch {
	case err != nil:
		return "", bad(fmt.Sprintf("“%s” is not a valid URL", stripped))
	case u.Scheme != "http" && u.Scheme != "https":
		return "", bad(fmt.Sprintf("“%s” does not start with http:// or https://", stripped))
	case u.Host == "":
		return "", bad(fmt.Sprintf("“%s” is missing a host name", stripped))
	case u.Hostname() == "":
		return "", bad(fmt.Sprintf("“%s” is missing a host name", stripped))
	}
	return stripped, nil
}

// UnansweredError reports that the server may have received a request and acted on it while its answer could not be received or read:
// the request reached the server whole, and the server neither answered nor refused it in a way that says it did not act. A
// write-capable call failing this way is never run again on its own, since it may already have taken effect.
type UnansweredError struct{ Err error }

func (e *UnansweredError) Error() string { return e.Err.Error() }

func (e *UnansweredError) Unwrap() error { return e.Err }

// UnsentError reports that the server certainly did not act on a request: it never reached the server whole, or the server refused it
// with an answer that says it did not act, such as a client error status or 404 for an ended session. Running it again is safe.
type UnsentError struct{ Err error }

func (e *UnsentError) Error() string { return e.Err.Error() }

func (e *UnsentError) Unwrap() error { return e.Err }

// Lowercase substrings indicating the server session ended while credentials remain valid.
var expiredMarkers = []string{"invalid or expired session", "expired session", "session expired", "session not found", "unknown session",
	"session terminated", "closedresourceerror", "closed resource", "transport is closed", "connection closed", "broken pipe", "end of file"}

// SessionExpired reports whether err indicates the server session or underlying transport closed.
func SessionExpired(err error) bool {
	if err == nil {
		return false
	}
	for current := err; current != nil; current = errors.Unwrap(current) {
		switch current {
		case io.EOF, io.ErrUnexpectedEOF, io.ErrClosedPipe, net.ErrClosed, os.ErrClosed, syscall.EPIPE, ErrSessionExpired:
			return true
		}
	}
	text := strings.ToLower(err.Error())
	for _, marker := range expiredMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return errors.Is(err, ErrSessionExpired)
}

// HTTP status codes indicating the server rejected the initial Streamable HTTP request.
var streamableRejections = map[int]bool{400: true, 405: true, 406: true, 411: true}

// StreamableRejected reports whether an initial connection error indicates Streamable HTTP is unsupported and legacy SSE should be tried.
func StreamableRejected(err error) bool {
	if status, ok := errors.AsType[*HTTPStatusError](err); ok && streamableRejections[status.Status] {
		return true
	}
	rpc, ok := errors.AsType[*RPCError](err)
	return ok && rpc.Code == CodeInternalError && strings.Contains(strings.ToLower(rpc.Message), "server returned an error response")
}
