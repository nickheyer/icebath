package transport

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// One request a client sends its provider over HTTP, as it is about to go out
type Exchange struct {
	Route provider.Route
	// Request of the session as the client was handed it
	Request *provider.Request
	// HTTP request as the client made it, and its body
	Call *http.Request
	Body []byte
	// The client reads the answer as a stream of events
	Stream bool
}

// Registrant that stands between the clients and their providers on the wire, such as a runtime whose plugins may rewrite what goes out and
// what comes back: handed each exchange and what sends a request of it, it answers with the provider's answer or one in its place
type Exchanger interface {
	Exchange(ctx context.Context, exchange *Exchange, send func(ctx context.Context, call *http.Request, body []byte) (*http.Response, error)) (*http.Response,
		error)
}

// A registrant that stands on the wire refused the request before it went out, in words a user reads: the client's call fails with them
// as they are, and the request is not sent again
type Refusal struct {
	Message string
}

func (e *Refusal) Error() string {
	return e.Message
}

// Registrants that stand on the wire, those of the registries nested in this one in their place, in the order they were registered
func (r *Registry) exchangers(into []Exchanger) []Exchanger {
	for _, registrant := range r.registrants.All() {
		if nested, ok := registrant.(*Registry); ok {
			into = nested.exchangers(into)
			continue
		}
		if exchanger, ok := registrant.(Exchanger); ok {
			into = append(into, exchanger)
		}
	}
	return into
}

// What a client of the host puts on the context of each request it streams: its route and request, and the registrants that stand on the
// wire then, which Send puts between the client and its provider
type exchanging struct {
	route      provider.Route
	request    *provider.Request
	exchangers []Exchanger
}

type exchangingKey struct{}

// Client handing the context of each request it streams what Send needs of it, while a registrant of its host stands on the wire
type exchanged struct {
	client provider.Client
	root   *Registry
}

func (e *exchanged) Route() provider.Route {
	return e.client.Route()
}

func (e *exchanged) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	if found := e.root.exchangers(nil); len(found) > 0 {
		ctx = context.WithValue(ctx, exchangingKey{}, &exchanging{route: e.client.Route(), request: request, exchangers: found})
	}
	return e.client.Stream(ctx, request, fn)
}

// A count goes to the provider as the wire sends it: no registrant stands on the wire for it
func (e *exchanged) Count(ctx context.Context, request *provider.Request) (int, error) {
	return counted(ctx, e.client, request)
}

// Sends what a client hands its provider through the registrants of the host that made the client which stand on the wire, the first
// registered outermost, as Do would send it when none does or the client was made by no host. A body a registrant changed goes out in place
// of the client's, signed again for a route that signs its requests
func Send(client *http.Client, call *http.Request, body []byte, stream bool) (*http.Response, error) {
	found, _ := call.Context().Value(exchangingKey{}).(*exchanging)
	if found == nil || len(found.exchangers) == 0 {
		return client.Do(call)
	}
	send := func(ctx context.Context, next *http.Request, given []byte) (*http.Response, error) {
		if next == call && bytes.Equal(given, body) && ctx == call.Context() {
			return client.Do(call)
		}
		out := next.Clone(ctx)
		out.Body, out.ContentLength = io.NopCloser(bytes.NewReader(given)), int64(len(given))
		out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(given)), nil }
		if found.route.Sign != nil {
			if err := found.route.Sign(out, given); err != nil {
				return nil, err
			}
		}
		return client.Do(out)
	}
	exchange := &Exchange{Route: found.route, Request: found.request, Call: call, Body: body, Stream: stream}
	for _, exchanger := range slices.Backward(found.exchangers) {
		next := send
		send = func(ctx context.Context, call *http.Request, body []byte) (*http.Response, error) {
			return exchanger.Exchange(ctx, &Exchange{Route: exchange.Route, Request: exchange.Request, Call: call, Body: body, Stream: stream}, next)
		}
	}
	return send(call.Context(), call, body)
}

// One AWS event stream frame of the headers in order and the payload, as NewEventStream reads it back, bytes written as bytes. A header
// whose value is of no type the wire takes is left out
func EventFrame(headers []EventHeader, payload []byte) []byte {
	var block bytes.Buffer
	for _, h := range headers {
		var kind byte
		var value []byte
		switch v := h.Value.(type) {
		case bool:
			kind = headerFalse
			if v {
				kind = headerTrue
			}
		case int8:
			kind, value = headerByte, []byte{byte(v)}
		case int16:
			kind, value = headerShort, binary.BigEndian.AppendUint16(nil, uint16(v))
		case int32:
			kind, value = headerInteger, binary.BigEndian.AppendUint32(nil, uint32(v))
		case int64:
			kind, value = headerLong, binary.BigEndian.AppendUint64(nil, uint64(v))
		case time.Time:
			kind, value = headerTimestamp, binary.BigEndian.AppendUint64(nil, uint64(v.UnixMilli()))
		case string:
			kind, value = headerString, binary.BigEndian.AppendUint16(nil, uint16(len(v)))
			value = append(value, v...)
		case []byte:
			kind, value = headerBytes, binary.BigEndian.AppendUint16(nil, uint16(len(v)))
			value = append(value, v...)
		default:
			continue
		}
		block.WriteByte(byte(len(h.Name)))
		block.WriteString(h.Name)
		block.WriteByte(kind)
		block.Write(value)
	}
	total := preludeLength + block.Len() + len(payload) + 4
	frame := binary.BigEndian.AppendUint32(nil, uint32(total))
	frame = binary.BigEndian.AppendUint32(frame, uint32(block.Len()))
	frame = binary.BigEndian.AppendUint32(frame, crc32.ChecksumIEEE(frame))
	frame = append(frame, block.Bytes()...)
	frame = append(frame, payload...)
	return binary.BigEndian.AppendUint32(frame, crc32.ChecksumIEEE(frame))
}
