package mcp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
	ID    string
	Event string
	Data  string
	Retry string
}

// SSEReader reads a text/event-stream body one event at a time up to a byte limit.
type SSEReader struct {
	r      *bufio.Reader
	limit  int
	source string
	skipLF bool
}

func NewSSEReader(body io.Reader, limit int, source string) *SSEReader {
	return &SSEReader{r: bufio.NewReaderSize(body, 64<<10), limit: limit, source: source}
}

// Next returns the next complete event, io.EOF on clean end, or ErrBodyTooLarge if the limit is exceeded.
func (s *SSEReader) Next() (*SSEEvent, error) {
	event := &SSEEvent{}
	var data []string
	counted, seen := 0, false
	for {
		line, err := s.line()
		if err != nil {
			if err == io.EOF && seen && len(data) > 0 {
				event.Data = strings.Join(data, "\n")
				return event, nil
			}
			return nil, err
		}
		if counted += len(line) + 1; counted > s.limit {
			return nil, fmt.Errorf("server at %s sent an event larger than %s: %w", Redact(s.source), strs.Size(float64(s.limit)), ErrBodyTooLarge)
		}
		if len(line) == 0 {
			if !seen {
				continue
			}
			event.Data = strings.Join(data, "\n")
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
			if !strings.ContainsRune(value, 0) {
				event.ID = value
			}
		case "retry":
			event.Retry = value
		}
	}
}

// line reads one CR, LF, or CRLF-delimited line without its line ending.
func (s *SSEReader) line() ([]byte, error) {
	var buf []byte
	for {
		window, err := s.r.Peek(1)
		if err != nil {
			if len(buf) == 0 {
				return nil, err
			}
			return buf, nil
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
				return nil, fmt.Errorf("server at %s sent a line larger than %s: %w", Redact(s.source), strs.Size(float64(s.limit)), ErrBodyTooLarge)
			}
			continue
		}
		buf = append(buf, window[:i]...)
		s.skipLF = window[i] == '\r'
		s.r.Discard(i + 1)
		return buf, nil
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
			return nil, fmt.Errorf("server at %s declared Content-Length of %s bytes (limit %s): %w", Redact(req.URL.String()), declared,
				strs.Size(float64(MaxBodyBytes)), ErrBodyTooLarge)
		}
	}
	return resp, nil
}
