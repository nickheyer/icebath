package transport

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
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
	// What each registrant that changed the request did to it, in order, which a request middleware appends to and the attempt recorded
	// when it goes out carries
	Trace *[]map[string]any
}

// Whether the route's wire sends each request over HTTP through Send, so every attempt is recorded as it goes out and told to the request's
// Sending. A program run on this computer, such as an agent over the Agent Client Protocol or a coding agent's app server, and a wire an
// extension adds send no recorded attempt
func Exchanges(route provider.Route) bool {
	switch route.Mode {
	case provider.ModeChatCompletions, provider.ModeAnthropicMessages, provider.ModeCodexResponses, provider.ModeGeminiNative,
		provider.ModeBedrockConverse:
		return true
	}
	return false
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

// Client handing the context of each request it streams what Send needs of it, while a registrant of its host stands on the wire, and
// asking the key of a route whose key is minted as requests go out before each request, made again by its factory when the key changed
type exchanged struct {
	// Registry of the host whose registrants stand on the wire, nil for a client of no host
	root    *Registry
	factory provider.Factory
	mu      sync.Mutex
	client  provider.Client
}

func (e *exchanged) Route() provider.Route {
	return e.current().Route()
}

func (e *exchanged) current() provider.Client {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.client
}

// Client the next request goes out with. A route whose key is minted as requests go out is asked its key first, and the client is made
// again with it when it is not the key the client holds, so the wire builds its credential header from the key of this request. A failed
// mint ends the request with its own error, which no provider refused, so no account is benched for it
func (e *exchanged) keyed(ctx context.Context) (provider.Client, error) {
	client := e.current()
	route := client.Route()
	if route.Token == nil {
		return client, nil
	}
	token, err := route.Token(ctx)
	if err != nil {
		return nil, err
	}
	if token == route.APIKey {
		return client, nil
	}
	route.APIKey = token
	made, err := e.factory(route)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.client = made
	e.mu.Unlock()
	return made, nil
}

func (e *exchanged) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	client, err := e.keyed(ctx)
	if err != nil {
		return nil, err
	}
	if e.root != nil {
		if found := e.root.exchangers(nil); len(found) > 0 {
			ctx = context.WithValue(ctx, exchangingKey{}, &exchanging{route: client.Route(), request: request, exchangers: found})
		}
	}
	return client.Stream(ctx, request, fn)
}

// A count goes to the provider as the wire sends it, with the key of this request: no registrant stands on the wire for it
func (e *exchanged) Count(ctx context.Context, request *provider.Request) (int, error) {
	client, err := e.keyed(ctx)
	if err != nil {
		return 0, err
	}
	return counted(ctx, client, request)
}

// Sends what a client hands its provider through the registrants of the host that made the client which stand on the wire, the first
// registered outermost, as Do would send it when none does or the client was made by no host. A body a registrant changed goes out in place
// of the client's, signed again for a route that signs its requests. The fields and headers Pin marked the request with are laid over the
// client's request before any registrant reads it and over each request a registrant sends in its place, and a request whose body can't be
// read to lay them over is not sent. The request, its headers and body as they finally go out and what the registrants did to it are
// recorded for the client that streams it, and told to its Sending, right before it is sent
func Send(client *http.Client, call *http.Request, body []byte, stream bool) (*http.Response, error) {
	attempt, _ := call.Context().Value(recordingKey{}).(*attempts)
	found, _ := call.Context().Value(exchangingKey{}).(*exchanging)
	held, _ := call.Context().Value(pinnedKey{}).(*pinning)
	trace := &[]map[string]any{}
	call, body, err := held.kept(call, body, trace)
	if err != nil {
		return nil, err
	}
	if found == nil || len(found.exchangers) == 0 {
		attempt.record(call, body, *trace)
		return client.Do(call)
	}
	// What the registrant that changed the body last put on the trace as it did
	var changer []map[string]any
	send := func(ctx context.Context, next *http.Request, given []byte) (*http.Response, error) {
		// A call with pins takes the way below also when the registrant hands on the request it was given, which it may have changed in
		// place: its headers, or the bytes of its body
		if held == nil && next == call && bytes.Equal(given, body) && ctx == call.Context() {
			attempt.record(call, body, *trace)
			return client.Do(call)
		}
		given, laid, err := held.repinned(next, given, changer)
		if err != nil {
			return nil, err
		}
		out := next.Clone(ctx)
		if held.head(out.Header) || laid {
			held.traced(trace)
		}
		out, err = carrying(out, given, found.route.Sign)
		if err != nil {
			return nil, err
		}
		attempt.record(out, given, *trace)
		return client.Do(out)
	}
	exchange := &Exchange{Route: found.route, Request: found.request, Call: call, Body: body, Stream: stream, Trace: trace}
	for _, exchanger := range slices.Backward(found.exchangers) {
		next := send
		send = func(ctx context.Context, call *http.Request, body []byte) (*http.Response, error) {
			from := len(*trace)
			return exchanger.Exchange(ctx, &Exchange{Route: exchange.Route, Request: exchange.Request, Call: call, Body: body, Stream: stream,
				Trace: trace}, func(ctx context.Context, out *http.Request, given []byte) (*http.Response, error) {
				if !bytes.Equal(given, body) {
					changer = (*trace)[min(from, len(*trace)):]
				}
				return next(ctx, out, given)
			})
		}
	}
	return send(call.Context(), call, body)
}

// The request with the body in place of its own, signed again with sign when the route signs its requests
func carrying(out *http.Request, body []byte, sign func(request *http.Request, body []byte) error) (*http.Request, error) {
	out.Body, out.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	if sign != nil {
		if err := sign(out, body); err != nil {
			return nil, err
		}
	}
	return out, nil
}

type pinnedKey struct{}

// Fields every body of a request keeps whatever changes it on the way to the provider, headers it keeps the same way, and how the
// request's route signs a request
type pinning struct {
	fields  map[string]any
	headers map[string]string
	sign    func(request *http.Request, body []byte) error
}

// Pin marks the request with the fields the kinds pin for the call through Spec.Pinned, the route's own kind first and then the kind
// claiming its address, and with the headers their extra_headers field holds: Send lays them over the wire's body and headers and over
// every body and headers a registrant standing on the wire puts in their place, so no request middleware, setting or field of the request
// takes off what the request's data use limits ask. The request as it is when no kind pins anything
func Pin(request *http.Request, call *provider.Call, kinds ...provider.Spec) *http.Request {
	if call == nil {
		return request
	}
	var fields map[string]any
	headers := map[string]string{}
	seen := map[string]bool{}
	for _, kind := range kinds {
		if kind.Pinned == nil || seen[kind.Name] {
			continue
		}
		seen[kind.Name] = true
		given := maps.Clone(kind.Pinned(call))
		for name, value := range headerValues(given[providerconfig.ExtraHeaders]) {
			headers[http.CanonicalHeaderKey(name)] = value
		}
		delete(given, providerconfig.ExtraHeaders)
		fields = laidOver(fields, given)
	}
	if len(fields) == 0 && len(headers) == 0 {
		return request
	}
	return request.WithContext(context.WithValue(request.Context(), pinnedKey{}, &pinning{fields: fields, headers: headers,
		sign: call.Route.Sign}))
}

// The headers an extra_headers field holds, by name, a header without a value left out
func headerValues(value any) map[string]string {
	out := map[string]string{}
	switch table := value.(type) {
	case map[string]string:
		maps.Copy(out, table)
	case map[string]any:
		for name, held := range table {
			if held != nil {
				out[name] = fmt.Sprint(held)
			}
		}
	}
	return out
}

// heads reports whether the headers hold each pinned header as it is pinned, and only that value of it
func (p *pinning) heads(header http.Header) bool {
	for name, value := range p.headers {
		if held := header.Values(name); len(held) != 1 || held[0] != value {
			return false
		}
	}
	return true
}

// head sets the pinned headers over those given, and reports whether that changed one. Nil sets none
func (p *pinning) head(header http.Header) bool {
	if p == nil || p.heads(header) {
		return false
	}
	for name, value := range p.headers {
		header.Set(name, value)
	}
	return true
}

// laidOver returns the fields laid over those held, a map key by key over a map held under its key, neither of them changed
func laidOver(held, fields map[string]any) map[string]any {
	if len(fields) == 0 {
		return held
	}
	out := maps.Clone(held)
	if out == nil {
		out = map[string]any{}
	}
	for key, value := range fields {
		over, isMap := value.(map[string]any)
		under, holds := out[key].(map[string]any)
		if isMap && holds {
			out[key] = laidOver(under, over)
			continue
		}
		out[key] = value
	}
	return out
}

// kept lays the pinned fields and headers over the wire's own body and headers, which a setting or a field of the request may have laid
// other values over: the request as it is when it holds them, otherwise one that carries them, signed again as the route signs. Nil keeps
// nothing. A body that can't be read to lay them over is refused, and nothing is sent
func (p *pinning) kept(call *http.Request, body []byte, trace *[]map[string]any) (*http.Request, []byte, error) {
	if p == nil {
		return call, body, nil
	}
	laid, changed, err := p.laid(call, body)
	switch {
	case errors.Is(err, errUnread):
		return nil, nil, &Refusal{Message: "This request wasn't sent because its body can't be read to keep the routing its data use limits " +
			"ask for. Remove any Content-Encoding header your provider settings add."}
	case err != nil:
		return nil, nil, err
	case !changed && p.heads(call.Header):
		return call, body, nil
	}
	out := call.Clone(call.Context())
	p.head(out.Header)
	p.traced(trace)
	if out, err = carrying(out, laid, p.sign); err != nil {
		return nil, nil, err
	}
	return out, laid, nil
}

// repinned lays the pinned fields over a body a registrant standing on the wire put in place of the request's own, and reports whether
// that changed it: the body as given when it holds them or nothing is pinned, no byte of it read then. A body that can't be read to lay
// them over is refused in words that name the request middleware whose entries on the trace, by, say it changed the body last, and
// nothing is sent
func (p *pinning) repinned(call *http.Request, given []byte, by []map[string]any) ([]byte, bool, error) {
	if p == nil || len(p.fields) == 0 {
		return given, false, nil
	}
	laid, changed, err := p.laid(call, given)
	switch {
	case errors.Is(err, errUnread):
		return nil, false, unread(by)
	case err != nil:
		return nil, false, err
	}
	return laid, changed, nil
}

// A body that is no JSON object of an encoding the request names, which no pinned field can be laid over
var errUnread = errors.New("the request's body can't be read")

// The refusal of a body a registrant standing on the wire changed into one that can't be read, so the routing the request's data use
// limits ask can't be laid over it: it names the request middleware whose entries on the trace, by, say it changed the body
func unread(by []map[string]any) *Refusal {
	cause, fix := "A plugin that changes requests on their way to the provider", "Change the plugin or turn it off"
	for _, entry := range slices.Backward(by) {
		title, _ := entry["title"].(string)
		extension, _ := entry["extension"].(string)
		if entry["body"] == true && title != "" && extension != "" {
			cause, fix = "The request middleware "+title+" of the extension "+extension, "Change the middleware or turn its extension off"
			break
		}
	}
	return &Refusal{Message: cause + " changed this request's body into one that can't be read, so the routing its data use limits ask " +
		"for couldn't be kept and the request wasn't sent. " + fix + " to send requests like this one."}
}

// Notes on the trace that the pinned fields and headers were laid over the request again
func (p *pinning) traced(trace *[]map[string]any) {
	if p == nil || trace == nil {
		return
	}
	entry := map[string]any{"source": "data_use"}
	if len(p.fields) > 0 {
		entry["pinned"] = slices.Sorted(maps.Keys(p.fields))
	}
	if len(p.headers) > 0 {
		entry["headers"] = slices.Sorted(maps.Keys(p.headers))
	}
	*trace = append(*trace, entry)
}

// laid returns the body with the pinned fields laid over it, in the encoding the request's headers name, and whether that changed it: the
// body as given when it held them or no field is pinned, no byte of it read then. errUnread for a body that is no JSON object of an
// encoding the request names
func (p *pinning) laid(call *http.Request, body []byte) ([]byte, bool, error) {
	if len(p.fields) == 0 {
		return body, false, nil
	}
	plain, encoding, ok := Decoded(call, body)
	if !ok {
		return nil, false, errUnread
	}
	out, ok := overlaid(plain, p.fields)
	if !ok {
		return nil, false, errUnread
	}
	if bytes.Equal(out, plain) {
		return body, false, nil
	}
	encoded, err := Encoded(out, encoding)
	if err != nil {
		return nil, false, err
	}
	return encoded, true, nil
}

// overlaid lays the fields over the raw JSON object: a map over an object the raw holds under its key, key by key, any other field in
// place of the value there, a field the raw does not hold after its last member. Every other member keeps its bytes and its place, and a
// value that already is the field keeps its bytes. A key the raw holds more than once, or spelled in other letter case, has the field laid
// over each member under it, so a reader that takes the first, the last or a key in any case reads the field. false when the raw is no
// JSON object
func overlaid(raw []byte, fields map[string]any) ([]byte, bool) {
	members, ok := spans(raw)
	if !ok {
		return nil, false
	}
	var out bytes.Buffer
	at, held := 0, map[string]bool{}
	for _, m := range members {
		key, ok := pinnedAs(fields, m.key)
		if !ok {
			continue
		}
		held[key] = held[key] || key == m.key
		value, ok := placed(raw[m.value:m.end], fields[key])
		if !ok {
			return nil, false
		}
		out.Write(raw[at:m.value])
		out.Write(value)
		at = m.end
	}
	end := len(raw) - 1
	out.Write(raw[at:end])
	added := len(members) > 0
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		if held[key] {
			continue
		}
		name, err := json.Marshal(key)
		if err != nil {
			return nil, false
		}
		value, err := json.Marshal(fields[key])
		if err != nil {
			return nil, false
		}
		if added {
			out.WriteByte(',')
		}
		out.Write(name)
		out.WriteByte(':')
		out.Write(value)
		added = true
	}
	out.Write(raw[end:])
	return out.Bytes(), true
}

// pinnedAs returns the key of the fields a member's key names: the same key, else one spelled in other letter case, the first of them in
// order. false when it names none
func pinnedAs(fields map[string]any, key string) (string, bool) {
	if _, ok := fields[key]; ok {
		return key, true
	}
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		if strings.EqualFold(name, key) {
			return name, true
		}
	}
	return "", false
}

// placed returns the raw JSON value with the field laid over it: a map key by key over an object, any other field in its place. The raw
// value as it is when it already is the field
func placed(raw []byte, field any) ([]byte, bool) {
	if nested, ok := field.(map[string]any); ok && len(raw) > 0 && raw[0] == '{' {
		return overlaid(raw, nested)
	}
	value, err := json.Marshal(field)
	if err != nil {
		return nil, false
	}
	var was, wanted any
	if Exact(raw, &was) && Exact(value, &wanted) && reflect.DeepEqual(was, wanted) {
		return raw, true
	}
	return value, true
}

// One member of a raw JSON object: its key as a reader of the object reads it, and where in the object its value starts and ends
type span struct {
	key        string
	value, end int
}

// spans returns the members of the raw JSON object in the order it has them, a key it has twice each time. false when the raw is no single
// JSON object, with nothing around it
func spans(raw []byte) ([]span, bool) {
	if len(raw) < 2 || raw[0] != '{' || raw[len(raw)-1] != '}' || !json.Valid(raw) {
		return nil, false
	}
	var out []span
	i := spaced(raw, 1)
	if raw[i] == '}' {
		return out, i == len(raw)-1
	}
	for i < len(raw) && raw[i] == '"' {
		after := stringEnd(raw, i)
		var key string
		if json.Unmarshal(raw[i:after], &key) != nil {
			return nil, false
		}
		i = spaced(raw, after)
		if i >= len(raw) || raw[i] != ':' {
			return nil, false
		}
		start := spaced(raw, i+1)
		if start >= len(raw) {
			return nil, false
		}
		end := valueEnd(raw, start)
		out = append(out, span{key: key, value: start, end: end})
		i = spaced(raw, end)
		switch {
		case i >= len(raw):
			return nil, false
		case raw[i] == '}':
			return out, i == len(raw)-1
		case raw[i] != ',':
			return nil, false
		}
		i = spaced(raw, i+1)
	}
	return nil, false
}

// spaced returns where the first byte at or after i that is no JSON whitespace is, the length of the raw when none is
func spaced(raw []byte, i int) int {
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\n' || raw[i] == '\r') {
		i++
	}
	return i
}

// stringEnd returns where the JSON string whose opening quote is at i ends, just after its closing quote
func stringEnd(raw []byte, i int) int {
	for j := i + 1; j < len(raw); j++ {
		switch raw[j] {
		case '\\':
			j++
		case '"':
			return j + 1
		}
	}
	return len(raw)
}

// valueEnd returns where the JSON value that starts at i of valid JSON ends
func valueEnd(raw []byte, i int) int {
	switch raw[i] {
	case '"':
		return stringEnd(raw, i)
	case '{', '[':
		depth := 0
		for j := i; j < len(raw); j++ {
			switch raw[j] {
			case '"':
				j = stringEnd(raw, j) - 1
			case '{', '[':
				depth++
			case '}', ']':
				if depth--; depth == 0 {
					return j + 1
				}
			}
		}
		return len(raw)
	}
	j := i
	for j < len(raw) && raw[j] != ',' && raw[j] != '}' && raw[j] != ']' && spaced(raw, j) == j {
		j++
	}
	return j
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
