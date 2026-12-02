package transport

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/klauspost/compress/zstd"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// Headers of a model request no registrant standing on the wire is shown or may set: credentials, and what the HTTP client sets itself
var withheld = map[string]bool{"authorization": true, "proxy-authorization": true, "cookie": true, "x-api-key": true, "api-key": true,
	"x-goog-api-key": true, "x-amz-security-token": true, "x-amz-date": true, "x-amz-content-sha256": true, "content-length": true,
	"host": true, "transfer-encoding": true, "connection": true, "content-encoding": true, "accept-encoding": true}

// Whether a header of a model request is withheld from a registrant standing on the wire: a credential, one whose name says it holds a
// secret, or one the HTTP client sets itself
func Withheld(name string) bool {
	lower := strings.ToLower(name)
	return withheld[lower] || redact.SecretName(strings.ReplaceAll(lower, "-", "_"))
}

// Headers of a request a registrant standing on the wire is shown, those withheld left out
func Visible(header http.Header) map[string]string {
	out := map[string]string{}
	for name, values := range header {
		if !Withheld(name) && len(values) > 0 {
			out[name] = strings.Join(values, ", ")
		}
	}
	return out
}

// Body of a request as JSON with its encoding undone, and the encoding: false for a body that is no JSON object or of an encoding not known
func Decoded(call *http.Request, body []byte) (json.RawMessage, string, bool) {
	encoding := strings.ToLower(strings.TrimSpace(call.Header.Get("Content-Encoding")))
	plain := body
	switch encoding {
	case "":
	case "zstd":
		reader, err := zstd.NewReader(nil)
		if err != nil {
			return nil, "", false
		}
		defer reader.Close()
		if plain, err = reader.DecodeAll(body, nil); err != nil {
			return nil, "", false
		}
	case "gzip":
		reader, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, "", false
		}
		if plain, err = io.ReadAll(reader); err != nil {
			return nil, "", false
		}
	default:
		return nil, "", false
	}
	trimmed := bytes.TrimSpace(plain)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil, "", false
	}
	return json.RawMessage(trimmed), encoding, true
}

// The body as the encoding writes it, the one Decoded found
func Encoded(plain []byte, encoding string) ([]byte, error) {
	switch encoding {
	case "zstd":
		writer, err := zstd.NewWriter(nil)
		if err != nil {
			return nil, err
		}
		defer writer.Close()
		return writer.EncodeAll(plain, make([]byte, 0, len(plain))), nil
	case "gzip":
		var out bytes.Buffer
		writer := gzip.NewWriter(&out)
		if _, err := writer.Write(plain); err != nil {
			return nil, err
		}
		if err := writer.Close(); err != nil {
			return nil, err
		}
		return out.Bytes(), nil
	}
	return plain, nil
}

// The body of an answer read whole, one the server compressed on its own inflated
func ReadBody(response *http.Response) ([]byte, error) {
	reader := io.Reader(response.Body)
	if strings.EqualFold(response.Header.Get("Content-Encoding"), "gzip") {
		inflated, err := gzip.NewReader(response.Body)
		if err != nil {
			return nil, err
		}
		defer inflated.Close()
		reader = inflated
	}
	return io.ReadAll(reader)
}

// The answer with the body given in place of its own, its length said and its encoding undone
func Replaced(response *http.Response, body []byte) *http.Response {
	out := *response
	out.Header = response.Header.Clone()
	out.Header.Del("Content-Encoding")
	out.Header.Set("Content-Length", strconv.Itoa(len(body)))
	out.ContentLength = int64(len(body))
	out.Uncompressed = true
	out.Body = io.NopCloser(bytes.NewReader(body))
	return &out
}

// A streamed answer of a provider read piece by piece: server sent events, or AWS event stream frames, which carry Anthropic's events as
// bytes where Bedrock streams Anthropic's models. Each piece is handed with the bytes it was written as, and a piece made or changed is
// written as the stream writes its pieces
type Pieces struct {
	events, wrapped bool
	sse             *blocks
	frames          *EventStream
	// The stream names its events, and the mark it ends on, written last
	named bool
	tail  []byte
}

// Pieces of the streamed answer of the type its content type says, its compression undone; wrapped for a stream of AWS event stream
// frames whose events carry Anthropic's events as bytes
func NewPieces(response *http.Response, wrapped bool) (*Pieces, error) {
	var source io.Reader = response.Body
	if strings.EqualFold(response.Header.Get("Content-Encoding"), "gzip") {
		inflated, err := gzip.NewReader(response.Body)
		if err != nil {
			return nil, err
		}
		source = inflated
	}
	if strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "vnd.amazon.eventstream") {
		return &Pieces{events: true, wrapped: wrapped, frames: NewEventStream(source)}, nil
	}
	return &Pieces{sse: &blocks{reader: bufio.NewReaderSize(source, 64<<10)}}, nil
}

// The mark the stream ends on, such as data: [DONE], held back to be written last
func (p *Pieces) Tail() []byte {
	return p.tail
}

// The next piece of the stream: its bytes as the client reads them, and its JSON, nil for a piece that carries none, such as a keepalive or
// an error frame; the mark the stream ends on held for Tail. io.EOF once the stream ended
func (p *Pieces) Next() ([]byte, json.RawMessage, error) {
	if p.events {
		frame, err := p.frames.Next()
		if err != nil {
			return nil, nil, err
		}
		raw := EventFrame(frame.Headers, frame.Payload)
		if frame.Header(":message-type") != "event" || !json.Valid(frame.Payload) {
			return raw, nil, nil
		}
		if p.wrapped {
			var carried struct {
				Bytes string `json:"bytes"`
			}
			if json.Unmarshal(frame.Payload, &carried) != nil || carried.Bytes == "" {
				return raw, nil, nil
			}
			inner, err := base64.StdEncoding.DecodeString(carried.Bytes)
			if err != nil || !json.Valid(inner) {
				return raw, nil, nil
			}
			return raw, json.RawMessage(inner), nil
		}
		kind := frame.Header(":event-type")
		if kind == "" {
			return raw, nil, nil
		}
		piece, err := json.Marshal(map[string]json.RawMessage{kind: json.RawMessage(frame.Payload)})
		if err != nil {
			return raw, nil, nil
		}
		return raw, piece, nil
	}
	for {
		block, err := p.sse.next()
		if err != nil {
			return nil, nil, err
		}
		if block.event != "" {
			p.named = true
		}
		data := strings.TrimSpace(block.data)
		switch {
		case data == "[DONE]":
			p.tail = append(p.tail, block.raw...)
			continue
		case data == "" || !json.Valid([]byte(data)) || data[0] != '{':
			return block.raw, nil, nil
		}
		return block.raw, json.RawMessage(data), nil
	}
}

// A piece made or changed, written as the stream writes its pieces
func (p *Pieces) Encode(piece json.RawMessage) []byte {
	if p.events {
		headers := []EventHeader{{Name: ":content-type", Value: "application/json"}, {Name: ":message-type", Value: "event"}}
		if p.wrapped {
			payload, _ := json.Marshal(map[string]string{"bytes": base64.StdEncoding.EncodeToString(piece)})
			return EventFrame(append([]EventHeader{{Name: ":event-type", Value: "chunk"}}, headers...), payload)
		}
		var event map[string]json.RawMessage
		if json.Unmarshal(piece, &event) == nil && len(event) == 1 {
			for kind, payload := range event {
				return EventFrame(append([]EventHeader{{Name: ":event-type", Value: kind}}, headers...), payload)
			}
		}
		return EventFrame(append([]EventHeader{{Name: ":event-type", Value: "chunk"}}, headers...), piece)
	}
	var out bytes.Buffer
	compact := new(bytes.Buffer)
	if json.Compact(compact, piece) != nil {
		compact = bytes.NewBuffer(piece)
	}
	if p.named {
		var typed struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(piece, &typed) == nil && typed.Type != "" {
			out.WriteString("event: " + typed.Type + "\n")
		}
	}
	out.WriteString("data: ")
	out.Write(compact.Bytes())
	out.WriteString("\n\n")
	return out.Bytes()
}

// JSON of a value with its keys sorted and its numbers as numbers, so a piece handed back as it was is known as such
func Canonical(data json.RawMessage) string {
	var value any
	if json.Unmarshal(data, &value) != nil {
		return string(data)
	}
	out, err := json.Marshal(value)
	if err != nil {
		return string(data)
	}
	return string(out)
}

// Reads a server sent event stream one block at a time, each with the bytes it was written as
type blocks struct {
	reader *bufio.Reader
}

// One block of a server sent event stream: its bytes, the event it names, and its data lines joined
type block struct {
	raw         []byte
	event, data string
}

// The next block, io.EOF once the stream ends between blocks
func (b *blocks) next() (block, error) {
	var raw bytes.Buffer
	var data []string
	event, seen := "", false
	for {
		line, err := b.reader.ReadBytes('\n')
		text := strings.TrimRight(string(line), "\r\n")
		if text == "" {
			if seen {
				raw.Write(line)
				return block{raw: raw.Bytes(), event: event, data: strings.Join(data, "\n")}, nil
			}
			if err != nil {
				return block{}, cmp.Or(err, io.EOF)
			}
			continue
		}
		raw.Write(line)
		seen = true
		if !strings.HasPrefix(text, ":") {
			field, value, _ := strings.Cut(text, ":")
			value = strings.TrimPrefix(value, " ")
			switch strings.ToLower(strings.TrimSpace(field)) {
			case "event":
				event = strings.TrimSpace(value)
			case "data":
				data = append(data, value)
			}
		}
		if err != nil {
			raw.WriteString("\n\n")
			return block{raw: raw.Bytes(), event: event, data: strings.Join(data, "\n")}, nil
		}
	}
}
