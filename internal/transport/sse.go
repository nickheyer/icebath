package transport

import (
	"bufio"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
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

// Next reads the next SSE frame, returning io.EOF when the stream ends.
func (e *Events) Next() (*Frame, error) {
	if e.done {
		return nil, io.EOF
	}
	frame := &Frame{Fields: map[string]string{}}
	var data []string
	seen := false
	finish := func() *Frame {
		frame.Data = strings.Join(data, "\n")
		frame.Status = frame.status()
		return frame
	}
	for {
		line, err := e.reader.ReadString('\n')
		if err != nil && line == "" {
			e.done = true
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

var statusCode = regexp.MustCompile(`(?i)(?:HTTP_STATUS/)?\b([1-5]\d\d)\b`)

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
		if m := statusCode.FindStringSubmatch(v); m != nil {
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
