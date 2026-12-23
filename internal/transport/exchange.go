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

	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// Exchange describes an outgoing HTTP model request and its mutable body.
type Exchange struct {
	Route provider.Route
	// Original session request passed to the client.
	Request *provider.Request
	// Constructed HTTP request and serialized body.
	Call *http.Request
	Body []byte
	// True if the client reads the response as an event stream.
	Stream bool
	// Ordered log of middleware and pin mutations recorded on the outgoing attempt.
	Trace *[]map[string]any
}

// Exchanges reports whether route sends HTTP requests through Send and records outgoing attempts.
// Local subprocess transports (ACP, app servers) and custom extensions return false.
func Exchanges(route provider.Route) bool {
	switch route.Mode {
	case provider.ModeChatCompletions, provider.ModeAnthropicMessages, provider.ModeCodexResponses, provider.ModeGeminiNative,
		provider.ModeBedrockConverse:
		return true
	}
	return false
}

// Exchanger intercepts outgoing HTTP exchanges to inspect or rewrite requests and responses.
type Exchanger interface {
	Exchange(ctx context.Context, exchange *Exchange, send func(ctx context.Context, call *http.Request, body []byte) (*http.Response, error)) (*http.Response,
		error)
}

// Refusal reports a request blocked by an Exchanger before sending; it fails immediately without retrying.
type Refusal struct {
	Message string
}

func (e *Refusal) Error() string {
	return e.Message
}

// exchangers collects all Exchanger registrants from nested registries in registration order.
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

// exchanging stores the active route, request, and exchangers on the request context for Send.
type exchanging struct {
	route      provider.Route
	request    *provider.Request
	exchangers []Exchanger
}

type exchangingKey struct{}

// exchanged wraps a client to attach active exchangers to the context and refresh dynamic route tokens before requests.
type exchanged struct {
	// Root registry supplying Exchanger registrants, or nil if standalone.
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

// keyed refreshes the client if route.Token mints a new API key. Token mint errors are returned directly without benching credentials.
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

// Count bypasses exchangers and queries the provider directly using the latest minted token.
func (e *exchanged) Count(ctx context.Context, request *provider.Request) (int, error) {
	client, err := e.keyed(ctx)
	if err != nil {
		return 0, err
	}
	return counted(ctx, client, request)
}

// Send dispatches call through registered Exchanger middleware while enforcing pinned data-use fields and headers.
// It re-signs modified bodies when needed and records the final outgoing attempt before calling client.Do.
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
	// Trace entries added by the last exchanger that modified the body.
	var changer []map[string]any
	send := func(ctx context.Context, next *http.Request, given []byte) (*http.Response, error) {
		// Calls with pinned data-use rules must still pass through pinning in case middleware mutated headers or body bytes in place.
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

// carrying attaches body to out and re-signs the request if sign is non-nil.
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

// pinning stores mandatory data-use body fields, headers, and signing logic enforced across Send middleware.
type pinning struct {
	fields  map[string]any
	headers map[string]string
	sign    func(request *http.Request, body []byte) error
}

// Pin attaches mandatory data-use fields and headers from kinds onto request's context so Send enforces them over middleware mutations.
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

// headerValues extracts canonical header string values from extra_headers, skipping nil entries.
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

// heads reports whether header contains exact single values for all pinned headers.
func (p *pinning) heads(header http.Header) bool {
	for name, value := range p.headers {
		if held := header.Values(name); len(held) != 1 || held[0] != value {
			return false
		}
	}
	return true
}

// head applies all pinned headers to header, returning true if any value changed.
func (p *pinning) head(header http.Header) bool {
	if p == nil || p.heads(header) {
		return false
	}
	for name, value := range p.headers {
		header.Set(name, value)
	}
	return true
}

// laidOver recursively merges fields onto held without mutating either map.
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

// kept applies pinned fields and headers to the initial request, re-signing if modified.
// It refuses to send if a pinned body cannot be decoded as a JSON object.
func (p *pinning) kept(call *http.Request, body []byte, trace *[]map[string]any) (*http.Request, []byte, error) {
	if p == nil {
		return call, body, nil
	}
	laid, changed, err := p.laid(call, body)
	switch {
	case errors.Is(err, errUnread):
		return nil, nil, &Refusal{Message: "Request blocked because its body could not be decoded to enforce data-use routing. " +
			"Remove any Content-Encoding header added by your provider settings."}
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

// repinned applies pinned fields to a middleware-modified body, failing with a plugin-specific Refusal if unreadable.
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

// errUnread indicates a request body is not a decodable JSON object in a supported encoding.
var errUnread = errors.New("request body cannot be decoded")

// unread constructs a Refusal blaming the last middleware recorded on by that modified the body.
func unread(by []map[string]any) *Refusal {
	cause, fix := "A request middleware plugin", "Update the plugin or disable it"
	for _, entry := range slices.Backward(by) {
		title, _ := entry["title"].(string)
		extension, _ := entry["extension"].(string)
		if entry["body"] == true && title != "" && extension != "" {
			cause, fix = "The request middleware "+title+" from extension "+extension, "Update the middleware or disable its extension"
			break
		}
	}
	return &Refusal{Message: cause + " transformed this request body into an unreadable format, preventing data-use routing enforcement. " +
		fix + " to send requests like this."}
}

// traced appends a trace entry recording re-applied data-use pins and headers.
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

// laid decodes body, overlays pinned fields, and re-encodes using the request's Content-Encoding if changed.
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

// overlaid patches fields into raw JSON bytes while preserving unmodified member bytes and order.
// Duplicate or case-variant keys are all patched so downstream parsers see the pinned value regardless of precedence.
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

// pinnedAs matches key against fields exactly or case-insensitively in sorted key order.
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

// placed returns raw unchanged if it already equals field, otherwise the marshaled or recursively overlaid JSON value.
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

// span records the decoded key and value byte bounds of a top-level JSON object member.
type span struct {
	key        string
	value, end int
}

// spans parses top-level member spans from a single valid JSON object, preserving duplicate keys.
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

// spaced returns the index of the next non-whitespace JSON byte at or after i.
func spaced(raw []byte, i int) int {
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\n' || raw[i] == '\r') {
		i++
	}
	return i
}

// stringEnd returns the byte index immediately after the JSON string starting at i.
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

// valueEnd returns the byte index immediately after the valid JSON value starting at i.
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

// EventFrame encodes headers and payload into a binary AWS event stream frame, omitting unsupported header value types.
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
