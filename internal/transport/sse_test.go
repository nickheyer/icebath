package transport

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
)

// chunkedReader streams repeated byte slices without preallocating a giant buffer in memory.
type chunkedReader struct {
	chunk []byte
	left  int
	pos   int
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if r.left <= 0 {
		return 0, io.EOF
	}
	n := 0
	for n < len(p) && r.left > 0 {
		avail := r.chunk[r.pos:]
		if len(avail) > r.left {
			avail = avail[:r.left]
		}
		copied := copy(p[n:], avail)
		n += copied
		r.left -= copied
		r.pos = (r.pos + copied) % len(r.chunk)
	}
	return n, nil
}

func TestSSELineLimit(t *testing.T) {
	t.Parallel()
	src := io.MultiReader(strings.NewReader("data: "), &chunkedReader{chunk: bytes.Repeat([]byte("a"), 64*1024), left: LineLimit + 1024})
	events := NewEvents(src)
	_, err := events.Next()
	streamErr, ok := errors.AsType[*StreamError](err)
	if !ok || streamErr.Status != 0 || !strings.Contains(streamErr.Error(), "16 MB") {
		t.Fatalf("Next(over-long line) = %v, want status-0 StreamError mentioning 16 MB", err)
	}
}

func TestSSEFrameLimit(t *testing.T) {
	t.Parallel()
	// Each line is 1 MB (well under LineLimit), repeated 65 times in one frame to exceed FrameLimit (64 MB).
	line := append([]byte("data: "), bytes.Repeat([]byte("b"), (1<<20)-7)...)
	line = append(line, '\n')
	src := &chunkedReader{chunk: line, left: len(line) * 65}
	events := NewEvents(src)
	_, err := events.Next()
	streamErr, ok := errors.AsType[*StreamError](err)
	if !ok || streamErr.Status != 0 || !strings.Contains(streamErr.Error(), "64 MB") {
		t.Fatalf("Next(over-long frame) = %v, want status-0 StreamError mentioning 64 MB", err)
	}
}

func TestReadReplyLimit(t *testing.T) {
	t.Parallel()
	src := &chunkedReader{chunk: bytes.Repeat([]byte("x"), 64*1024), left: ReplyLimit + 16}
	_, err := ReadReply(src, nil)
	streamErr, ok := errors.AsType[*StreamError](err)
	if !ok || streamErr.Status != 0 || !strings.Contains(streamErr.Error(), "64 MB") {
		t.Fatalf("ReadReply(over-limit) = %v, want status-0 StreamError mentioning 64 MB", err)
	}
}

// StatusOf reads a status code from a number or from text naming one, and nothing outside 100 to 599.
func TestStatusOfReadsAStatusFromText(t *testing.T) {
	t.Parallel()
	for value, want := range map[any]int{"HTTP_STATUS/429": 429, "upstream answered 503 busy": 503, "600": 0, "": 0, 404: 404, 404.5: 0} {
		if got := StatusOf(value); got != want {
			t.Errorf("StatusOf(%v) = %d, want %d", value, got, want)
		}
	}
}

// An event stream header block decodes to typed values, and an exception or error frame takes the HTTP status its type stands for.
func TestEventStreamHeadersDecodeAndExceptionsTakeTheirStatus(t *testing.T) {
	t.Parallel()
	var block []byte
	add := func(name string, kind byte, value []byte) {
		block = append(block, byte(len(name)))
		block = append(block, name...)
		block = append(block, kind)
		if kind == headerString {
			block = binary.BigEndian.AppendUint16(block, uint16(len(value)))
		}
		block = append(block, value...)
	}
	add("n", headerShort, []byte{1, 2})
	add(":message-type", headerString, []byte("exception"))
	add(":exception-type", headerString, []byte("throttlingException"))
	headers, err := eventHeaders(block)
	want := []EventHeader{{Name: "n", Value: int16(258)}, {Name: ":message-type", Value: "exception"},
		{Name: ":exception-type", Value: "throttlingException"}}
	if err != nil || !reflect.DeepEqual(headers, want) {
		t.Fatalf("eventHeaders = %v, %v, want %v", headers, err, want)
	}
	throttled := (&EventMessage{Headers: headers, Payload: []byte(`{"message":"Too many requests"}`)}).Exception(nil)
	if throttled == nil || throttled.Status != 429 {
		t.Errorf("a throttling exception gave %v, want status 429", throttled)
	}
	timedOut := (&EventMessage{Headers: []EventHeader{{Name: ":message-type", Value: "error"},
		{Name: ":error-code", Value: "modelTimeoutException"}}}).Exception(nil)
	if timedOut == nil || timedOut.Status != 408 {
		t.Errorf("a model timeout error gave %v, want status 408", timedOut)
	}
	unknown := (&EventMessage{Headers: []EventHeader{{Name: ":message-type", Value: "error"},
		{Name: ":error-code", Value: "oddException"}}}).Exception(nil)
	if unknown == nil || unknown.Status != 400 {
		t.Errorf("an unknown error gave %v, want status 400", unknown)
	}
	if event := (&EventMessage{Headers: []EventHeader{{Name: ":message-type", Value: "event"}}}).Exception(nil); event != nil {
		t.Errorf("an event frame gave %v, want nil", event)
	}
}
