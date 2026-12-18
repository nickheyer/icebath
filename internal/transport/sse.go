package transport

import (
	"bufio"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// Size bounds for provider SSE streams and non-streaming reply bodies.
const (
	// LineLimit caps a single SSE line before aborting the stream.
	LineLimit = 16 << 20
	// FrameLimit caps accumulated SSE data bytes per frame and accumulated tool-call arguments per call.
	FrameLimit = 64 << 20
	// ReplyLimit caps a single non-streaming HTTP reply body read into memory.
	ReplyLimit = 64 << 20
)

// Frame represents a single parsed Server-Sent Events block.
type Frame struct {
	Event   string
	Data    string
	HasData bool
	ID      string
	Retry   string
	// Comment lines and non-standard SSE fields.
	Comments []string
	Fields   map[string]string
	// HTTP status extracted from comment or status fields, or 0 if absent.
	Status int
}

// Empty reports whether the frame has no event, ID, retry, data, or custom fields (such as a keepalive comment).
func (f *Frame) Empty() bool {
	return f.Event == "" && f.ID == "" && f.Retry == "" && len(f.Fields) == 0 && !f.HasData && f.Data == ""
}

// Events decodes SSE frames sequentially from an io.Reader.
type Events struct {
	reader *bufio.Reader
	done   bool
}

func NewEvents(body io.Reader) *Events {
	return &Events{reader: bufio.NewReaderSize(body, 64*1024)}
}

// readLine reads one SSE line up to '\n' using ReadSlice, failing if it exceeds LineLimit bytes.
func (e *Events) readLine() (string, error) {
	var buf []byte
	for {
		frag, err := e.reader.ReadSlice('\n')
		if len(buf)+len(frag) > LineLimit {
			e.done = true
			const msg = "The provider sent a stream line larger than 16 MB, so the reply was stopped."
			return "", &StreamError{Body: ErrorBody(map[string]any{"message": msg}, 0), Text: msg}
		}
		if err != bufio.ErrBufferFull {
			if len(buf) == 0 {
				return string(frag), err
			}
			buf = append(buf, frag...)
			return string(buf), err
		}
		buf = append(buf, frag...)
	}
}

// Next reads the next SSE frame, returning io.EOF when the stream ends.
func (e *Events) Next() (*Frame, error) {
	if e.done {
		return nil, io.EOF
	}
	frame := &Frame{Fields: map[string]string{}}
	var data []string
	dataBytes := 0
	seen := false
	finish := func() *Frame {
		frame.Data = strings.Join(data, "\n")
		frame.Status = frame.status()
		return frame
	}
	for {
		line, err := e.readLine()
		if err != nil && line == "" {
			e.done = true
			if _, limited := err.(*StreamError); limited {
				return nil, err
			}
			if seen {
				return finish(), nil
			}
			if err == io.EOF {
				return nil, io.EOF
			}
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if seen {
				return finish(), nil
			}
			if err != nil {
				e.done = true
				return nil, io.EOF
			}
			continue
		}
		seen = true
		if comment, ok := strings.CutPrefix(line, ":"); ok {
			frame.Comments = append(frame.Comments, strings.TrimSpace(comment))
			continue
		}
		field, value, separated := strings.Cut(line, ":")
		field = strings.ToLower(strings.TrimSpace(field))
		value = strings.TrimPrefix(value, " ")
		switch {
		case !separated:
			frame.Fields[field] = ""
		case field == "event":
			frame.Event = strings.TrimSpace(value)
		case field == "data":
			frame.HasData = true
			added := len(value)
			if len(data) > 0 {
				added++
			}
			dataBytes += added
			if dataBytes > FrameLimit {
				e.done = true
				const msg = "The provider sent a stream frame larger than 64 MB, so the reply was stopped."
				return nil, &StreamError{Body: ErrorBody(map[string]any{"message": msg}, 0), Text: msg}
			}
			data = append(data, value)
		case field == "id":
			frame.ID = value
		case field == "retry":
			frame.Retry = value
		default:
			frame.Fields[field] = value
		}
		if err != nil {
			e.done = true
			return finish(), nil
		}
	}
}

// ReadReply reads a non-streaming provider reply body up to ReplyLimit bytes, failing with a StreamError if exceeded.
func ReadReply(reader io.Reader, header http.Header) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, ReplyLimit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > ReplyLimit {
		const msg = "The provider sent a reply larger than 64 MB, so icebath stopped reading it."
		return nil, &StreamError{Body: ErrorBody(map[string]any{"message": msg}, 0), Text: msg, Header: header}
	}
	return data, nil
}

// ParseEvents parses all SSE frames from text.
func ParseEvents(text string) []*Frame {
	var frames []*Frame
	events := NewEvents(strings.NewReader(text))
	for {
		frame, err := events.Next()
		if err != nil {
			return frames
		}
		frames = append(frames, frame)
	}
}

// statusCode finds an HTTP status code, optionally after an HTTP_STATUS/ prefix, in an event comment or field.
var statusCode = compiled(`(?i)(?:HTTP_STATUS/)?\b([1-5]\d\d)\b`)

// status extracts an HTTP status code from frame comments or status fields.
func (f *Frame) status() int {
	candidates := append([]string{}, f.Comments...)
	for _, key := range []string{"status", "status_code", "http_status"} {
		if value, ok := f.Fields[key]; ok {
			candidates = append(candidates, value)
		}
	}
	for _, candidate := range candidates {
		if code := StatusOf(candidate); code != 0 {
			return code
		}
	}
	return 0
}

// StatusOf extracts a valid HTTP status code (100-599) from a number or string, or returns 0.
func StatusOf(value any) int {
	switch v := value.(type) {
	case int:
		if v >= 100 && v < 600 {
			return v
		}
	case float64:
		if v == float64(int(v)) && v >= 100 && v < 600 {
			return int(v)
		}
	case string:
		if m := statusCode().FindStringSubmatch(v); m != nil {
			n, _ := strconv.Atoi(m[1])
			return n
		}
	}
	return 0
}

// Standard SSE field names.
var eventFields = []string{"event", "data", "id", "retry"}

// MaybeEvents reports whether text starts with SSE control syntax rather than model output
// (used to detect error payloads relayed as SSE text).
func MaybeEvents(text string) bool {
	stripped := strings.TrimLeft(text, " \t\r\n")
	if stripped == "" {
		return false
	}
	lines := strings.Split(stripped, "\n")
	ended := strings.HasSuffix(stripped, "\n") || strings.HasSuffix(stripped, "\r")
	field := false
	for i, raw := range lines {
		line := strings.TrimRight(raw, "\r")
		switch {
		case line == "":
			continue
		case strings.HasPrefix(line, ":"):
			field = true
			continue
		}
		name, _, separated := strings.Cut(line, ":")
		name = strings.ToLower(strings.TrimSpace(name))
		if separated && slices.Contains(eventFields, name) {
			field = true
			continue
		}
		if i == len(lines)-1 && !ended {
			for _, known := range eventFields {
				if strings.HasPrefix(known, name) {
					return true
				}
			}
		}
		return false
	}
	return field
}
