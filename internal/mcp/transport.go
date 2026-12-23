package mcp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Transport exchanges JSON-RPC messages with an MCP server.
type Transport interface {
	// Send writes one message to the peer.
	Send(ctx context.Context, msg *Message) error
	// Receive returns incoming messages; the channel is closed when the transport stops.
	Receive() <-chan *Message
	// Err returns the stop reason, or nil while running or after a clean close.
	Err() error
	// Close tears down the connection and any owned child processes.
	Close() error
	// Label returns the transport name for diagnostics (such as "stdio" or "HTTP").
	Label() string
}

// MaxBodyBytes is the maximum HTTP body or single SSE event size accepted before parsing.
const MaxBodyBytes = 10 << 20

var ErrBodyTooLarge = errors.New("response exceeds size limit")

// SSEEvent represents a single Server-Sent Event.
type SSEEvent struct {
	// Last event ID in effect for the event: the id field it carried, or the one before it, as the SSE format defines
	ID    string
	Event string
	Data  string
	Retry string
	// The stream ended before the blank line that completes the event, so it may be cut short and its ID is not committed
	cut bool
	// The event carried its own whole id line
	named bool
}

// SSEReader reads a text/event-stream body one event at a time up to a byte limit.
type SSEReader struct {
	r      *bufio.Reader
	limit  int
	source string
	skipLF bool
	// SSE reconnect position: last complete event ID (so interrupted events replay) and latest retry interval
	at *cursor
}

func NewSSEReader(body io.Reader, limit int, source string) *SSEReader {
	return &SSEReader{r: bufio.NewReaderSize(body, 64<<10), limit: limit, source: source, at: &cursor{}}
}

// Next returns the next complete event, io.EOF on clean end, or ErrBodyTooLarge if the limit is exceeded.
// An event completes at a blank line, committing its ID. On clean EOF without a trailing blank line, the event is marked cut.
// id and retry apply only from complete lines. Oversized events are skipped, resuming past them if an ID arrived before the limit
// or restarting cleanly otherwise.
func (s *SSEReader) Next() (*SSEEvent, error) {
	event := &SSEEvent{ID: s.at.last}
	var data []string
	counted, seen := 0, false
	for {
		line, whole, err := s.line()
		if err == nil {
			if counted += len(line) + 1; counted > s.limit {
				err = fmt.Errorf("server at %s sent an event larger than %s: %w", Redact(s.source), strs.Size(float64(s.limit)), ErrBodyTooLarge)
			}
		}
		if err != nil {
			if errors.Is(err, ErrBodyTooLarge) {
				s.at.last = ""
				if event.named {
					s.at.last = event.ID
				}
			}
			if err == io.EOF && seen && len(data) > 0 {
				event.Data, event.cut = strings.Join(data, "\n"), true
				return event, nil
			}
			return nil, err
		}
		if len(line) == 0 {
			if !seen {
				continue
			}
			event.Data = strings.Join(data, "\n")
			s.at.last = event.ID
			return event, nil
		}
		seen = true
		if line[0] == ':' {
			continue
		}
		field, value := string(line), ""
		if i := bytes.IndexByte(line, ':'); i >= 0 {
			field, value = string(line[:i]), strings.TrimPrefix(string(line[i+1:]), " ")
		}
		switch field {
		case "data":
			data = append(data, value)
		case "event":
			event.Event = value
		case "id":
			if whole && !strings.ContainsRune(value, 0) {
				event.ID, event.named = value, true
			}
		case "retry":
			event.Retry = value
			if wait, ok := retryOf(value); ok && whole {
				s.at.retry, s.at.hinted = wait, true
			}
		}
	}
}

// retryOf parses an ASCII millisecond SSE retry field and returns false if invalid.
func retryOf(field string) (time.Duration, bool) {
	if field == "" || strings.Trim(field, "0123456789") != "" {
		return 0, false
	}
	ms, err := strconv.ParseInt(field, 10, 64)
	if err != nil {
		return 0, false
	}
	return time.Duration(min(ms, math.MaxInt64/int64(time.Millisecond))) * time.Millisecond, true
}

// line reads one CR, LF, or CRLF-delimited line without its line ending, and reports whether the line ending arrived. A final line the
// stream ended without a line ending is returned once, not whole.
func (s *SSEReader) line() ([]byte, bool, error) {
	var buf []byte
	for {
		window, err := s.r.Peek(1)
		if err != nil {
			if len(buf) == 0 {
				return nil, false, err
			}
			return buf, false, nil
		}
		if s.skipLF {
			s.skipLF = false
			if window[0] == '\n' {
				s.r.Discard(1)
				continue
			}
		}
		window, _ = s.r.Peek(s.r.Buffered())
		i := bytes.IndexAny(window, "\r\n")
		if i < 0 {
			buf = append(buf, window...)
			s.r.Discard(len(window))
			if len(buf) > s.limit {
				return nil, false, fmt.Errorf("server at %s sent a line larger than %s: %w", Redact(s.source), strs.Size(float64(s.limit)), ErrBodyTooLarge)
			}
			continue
		}
		buf = append(buf, window[:i]...)
		s.skipLF = window[i] == '\r'
		s.r.Discard(i + 1)
		return buf, true, nil
	}
}

// readCapped reads a response body up to limit bytes, returning ErrBodyTooLarge if exceeded.
func readCapped(body io.Reader, limit int, source string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("server at %s sent a response larger than %s: %w", Redact(source), strs.Size(float64(limit)), ErrBodyTooLarge)
	}
	return data, nil
}

// capped rejects responses with Content-Length exceeding MaxBodyBytes and registers outbound request secrets with redact.
type capped struct {
	inner http.RoundTripper
}

func (c capped) RoundTrip(req *http.Request) (*http.Response, error) {
	redact.Got("", redact.Carried(req.Header)...)
	resp, err := c.inner.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if declared := resp.Header.Get("Content-Length"); declared != "" {
		if n, err := strconv.ParseInt(strings.TrimSpace(declared), 10, 64); err == nil && n > MaxBodyBytes {
			resp.Body.Close()
			return nil, &oversized{status: resp.StatusCode, err: fmt.Errorf("server at %s declared Content-Length of %s bytes (limit %s): %w",
				Redact(req.URL.String()), declared, strs.Size(float64(MaxBodyBytes)), ErrBodyTooLarge)}
		}
	}
	return resp, nil
}

// oversized is the error capped returns for a response it refused unread. It keeps the status the server answered with, which shows
// whether the server acted on the request.
type oversized struct {
	status int
	err    error
}

func (e *oversized) Error() string { return e.err.Error() }

func (e *oversized) Unwrap() error { return e.err }
