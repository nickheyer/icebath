package transport

import (
	"cmp"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// AWS event stream frame bounds.
const (
	preludeLength  = 12
	maxHeaderBytes = 128 * 1024
	maxPayload     = 24 * 1024 * 1024
	minFrame       = preludeLength + 4
)

// Event stream header value type tags.
const (
	headerTrue byte = iota
	headerFalse
	headerByte
	headerShort
	headerInteger
	headerLong
	headerBytes
	headerString
	headerTimestamp
	headerUUID
)

// Fixed byte sizes for scalar event stream header types.
var headerSizes = sync.OnceValue(func() map[byte]int {
	return map[byte]int{headerTrue: 0, headerFalse: 0, headerByte: 1, headerShort: 2, headerInteger: 4, headerLong: 8, headerTimestamp: 8,
		headerUUID: 16}
})

// EventMessage represents one decoded frame in an AWS event stream.
type EventMessage struct {
	Headers []EventHeader
	Payload []byte
}

type EventHeader struct {
	Name  string
	Value any
}

// Header returns the string value for name, or empty if absent or non-string.
func (m *EventMessage) Header(name string) string {
	for _, h := range m.Headers {
		if h.Name == name {
			if s, ok := h.Value.(string); ok {
				return s
			}
		}
	}
	return ""
}

// FrameReadError reports a malformed or truncated AWS event stream frame.
type FrameReadError struct {
	Kind   string
	Detail string
}

func (e *FrameReadError) Error() string {
	return "AWS event stream frame error (" + e.Kind + "): " + strings.TrimSuffix(e.Detail, ".") + "."
}

// exceptionStatus maps the exception types of AWS event streams to HTTP status codes.
var exceptionStatus = sync.OnceValue(func() map[string]int {
	return map[string]int{
		"accessdeniedexception": 403, "conflictexception": 400, "internalserverexception": 500, "modelerrorexception": 424,
		"modelnotreadyexception": 429, "modelstreamerrorexception": 424, "modeltimeoutexception": 408, "resourcenotfoundexception": 404,
		"servicequotaexceededexception": 400, "serviceunavailableexception": 503, "throttlingexception": 429, "validationexception": 400,
	}
})

// Exception converts an exception or error frame into a StreamError, or returns nil for event frames.
func (m *EventMessage) Exception(header http.Header) *StreamError {
	kind, message := "", ""
	switch m.Header(":message-type") {
	case "exception":
		kind = m.Header(":exception-type")
		var body map[string]any
		if json.Unmarshal(m.Payload, &body) == nil {
			message = first(body["message"], body["Message"])
		}
		message = cmp.Or(message, string(m.Payload))
	case "error":
		kind, message = m.Header(":error-code"), m.Header(":error-message")
	default:
		return nil
	}
	status, ok := exceptionStatus()[strings.ToLower(kind)]
	if !ok {
		status = 400
	}
	return &StreamError{Status: status, Body: ErrorBody(map[string]any{"code": kind, "type": kind, "message": message}, status), Text: string(m.Payload),
		Header: header}
}

// EventStream decodes AWS event stream frames sequentially from r.
type EventStream struct {
	r io.Reader
}

func NewEventStream(r io.Reader) *EventStream {
	return &EventStream{r: r}
}

// Next reads and validates the next frame, returning io.EOF cleanly between frames.
func (s *EventStream) Next() (*EventMessage, error) {
	prelude := make([]byte, preludeLength)
	if n, err := io.ReadFull(s.r, prelude); err != nil {
		if err == io.EOF && n == 0 {
			return nil, io.EOF
		}
		if err == io.ErrUnexpectedEOF {
			return nil, &FrameReadError{Kind: "TruncatedFrame", Detail: fmt.Sprintf("stream ended after %d prelude bytes", n)}
		}
		return nil, err
	}
	total, headers := binary.BigEndian.Uint32(prelude[0:4]), binary.BigEndian.Uint32(prelude[4:8])
	if want, got := binary.BigEndian.Uint32(prelude[8:12]), crc32.ChecksumIEEE(prelude[:8]); got != want {
		return nil, &FrameReadError{Kind: "ChecksumMismatch", Detail: fmt.Sprintf("Checksum mismatch: expected 0x%08x, calculated 0x%08x", want, got)}
	}
	switch {
	case headers > maxHeaderBytes:
		return nil, &FrameReadError{Kind: "InvalidHeadersLength", Detail: fmt.Sprintf("Header length of %d exceeded the maximum of %d", headers, maxHeaderBytes)}
	case total < minFrame || uint64(headers)+minFrame > uint64(total):
		return nil, &FrameReadError{Kind: "InvalidFrameLength", Detail: fmt.Sprintf("total length %d is too small for %d header bytes", total, headers)}
	case uint64(total)-uint64(headers)-minFrame > maxPayload:
		return nil, &FrameReadError{Kind: "InvalidPayloadLength", Detail: fmt.Sprintf("Payload length of %d exceeded the maximum of %d",
			uint64(total)-uint64(headers)-minFrame, maxPayload)}
	}
	rest := make([]byte, int(total)-preludeLength)
	if n, err := io.ReadFull(s.r, rest); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return nil, &FrameReadError{Kind: "TruncatedFrame", Detail: fmt.Sprintf("stream ended %d bytes into a %d byte frame", n+preludeLength, total)}
		}
		return nil, err
	}
	body, sum := rest[:len(rest)-4], binary.BigEndian.Uint32(rest[len(rest)-4:])
	if got := crc32.Update(crc32.ChecksumIEEE(prelude), crc32.IEEETable, body); got != sum {
		return nil, &FrameReadError{Kind: "ChecksumMismatch", Detail: fmt.Sprintf("Checksum mismatch: expected 0x%08x, calculated 0x%08x", sum, got)}
	}
	parsed, err := eventHeaders(body[:headers])
	if err != nil {
		return nil, err
	}
	return &EventMessage{Headers: parsed, Payload: append([]byte(nil), body[headers:]...)}, nil
}

// eventHeaders decodes a frame's typed header block.
func eventHeaders(data []byte) ([]EventHeader, error) {
	sizes := headerSizes()
	var out []EventHeader
	short := func(what string) error {
		return &FrameReadError{Kind: "InvalidHeaders", Detail: "headers block ends inside " + what}
	}
	for i := 0; i < len(data); {
		size := int(data[i])
		i++
		if i+size+1 > len(data) {
			return nil, short("a header name")
		}
		name := string(data[i : i+size])
		i += size
		kind := data[i]
		i++
		n, fixed := sizes[kind]
		if !fixed {
			if kind != headerBytes && kind != headerString {
				return nil, &FrameReadError{Kind: "InvalidHeaders", Detail: fmt.Sprintf("header %q has unknown value type %d", name, kind)}
			}
			if i+2 > len(data) {
				return nil, short("a value length")
			}
			n = int(binary.BigEndian.Uint16(data[i : i+2]))
			i += 2
		}
		if i+n > len(data) {
			return nil, short("a header value")
		}
		raw := data[i : i+n]
		i += n
		var value any
		switch kind {
		case headerTrue:
			value = true
		case headerFalse:
			value = false
		case headerByte:
			value = int8(raw[0])
		case headerShort:
			value = int16(binary.BigEndian.Uint16(raw))
		case headerInteger:
			value = int32(binary.BigEndian.Uint32(raw))
		case headerLong:
			value = int64(binary.BigEndian.Uint64(raw))
		case headerTimestamp:
			value = time.UnixMilli(int64(binary.BigEndian.Uint64(raw))).UTC()
		case headerUUID, headerBytes:
			value = append([]byte(nil), raw...)
		case headerString:
			if !utf8.Valid(raw) {
				return nil, &FrameReadError{Kind: "InvalidHeaders", Detail: fmt.Sprintf("header %q is not valid utf-8", name)}
			}
			value = string(raw)
		}
		out = append(out, EventHeader{Name: name, Value: value})
	}
	return out, nil
}
