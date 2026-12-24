package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"

	apiconfig "github.com/lotekrelay/icebath/v2/internal/api/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// bodyLimit sets the maximum allowed HTTP request body size in bytes.
const bodyLimit = 10_000_000

// OpenAI-compatible error type strings.
const (
	invalidRequest = "invalid_request_error"
	serverError    = "server_error"
	notFound       = "not_found_error"
	rateLimited    = "rate_limit_error"
)

// CORS methods and headers exposed to allowed origins.
const (
	allowedMethods = "GET, POST, PUT, PATCH, DELETE, OPTIONS"
	allowedHeaders = "Authorization, Content-Type, Idempotency-Key, Last-Event-ID, X-Icebath-Session-Id, X-Icebath-Session-Key"
	exposedHeaders = "X-Icebath-Session-Id, X-Icebath-Session-Key, X-Icebath-Completed, X-Icebath-Partial, X-Icebath-Error, " +
		"Idempotency-Replayed, Retry-After"
)

// replayedHeader marks a cached response replayed for a repeated Idempotency-Key.
const replayedHeader = "Idempotency-Replayed"

// guarded sets browser-hardening headers included on every HTTP response.
var guarded = [][2]string{
	{"Content-Security-Policy", "default-src 'none';frame-ancestors 'none'"},
	{"Permissions-Policy", "camera=(), microphone=(), geolocation=()"},
	{"X-Content-Type-Options", "nosniff"},
	{"X-Frame-Options", "DENY"},
	{"X-XSS-Protection", "0"},
	{"Referrer-Policy", "no-referrer"},
}

// failure represents an OpenAI-formatted API error and HTTP status code.
type failure struct {
	Status              int
	Kind, Code, Message string
	// Param identifies the invalid request field, or empty if the error applies to the entire request.
	Param string
	// Field and Detail identify the failing check and reason when a session store refusal occurs.
	Field, Detail string
	// Headers specifies extra HTTP response headers to include, such as Retry-After.
	Headers map[string]string
}

func (f *failure) Error() string { return f.Message }

// invalid returns a 400 invalid_request_error failure with a formatted message.
func invalid(message string, args ...any) *failure {
	return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Message: fmt.Sprintf(message, args...)}
}

// unshaped returns a 400 failure for a JSON field with an unexpected type.
func unshaped() *failure {
	return invalid("A request field has the wrong JSON type for this route. Send each field with its documented type.")
}

// missing returns a 404 failure with the given code and formatted message.
func missing(code, message string, args ...any) *failure {
	return &failure{Status: http.StatusNotFound, Kind: notFound, Code: code, Message: fmt.Sprintf(message, args...)}
}

// Write serializes value as a JSON response body with the given HTTP status.
func Write(w http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		status, body = http.StatusInternalServerError, []byte(`{"error":{"message":"Failed to serialize response.","type":"server_error"}}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
}

// Refuse writes the HTTP API's error answer, {"error":{"message","type","param","code"}} with secrets masked in the message, for a
// registrant's route that answers a refusal itself. code is the machine-readable code, or "" for a refusal without a code. The type follows
// the status: not_found_error for 404, rate_limit_error for 429, server_error from 500 up, and invalid_request_error otherwise.
func Refuse(w http.ResponseWriter, status int, code, message string) {
	kind := invalidRequest
	switch {
	case status == http.StatusNotFound:
		kind = notFound
	case status == http.StatusTooManyRequests:
		kind = rateLimited
	case status >= http.StatusInternalServerError:
		kind = serverError
	}
	fail(w, &failure{Status: status, Kind: kind, Code: code, Message: message})
}

// fail writes an OpenAI-formatted JSON error response, scrubbing secrets from the message.
func fail(w http.ResponseWriter, err error) {
	told, ok := errors.AsType[*failure](err)
	if !ok {
		told = stored(err)
	}
	for name, value := range told.Headers {
		w.Header().Set(name, value)
	}
	body := map[string]any{"message": redact.Logged(told.Message), "type": told.Kind, "param": nil, "code": nil}
	if told.Param != "" {
		body["param"] = told.Param
	}
	if told.Code != "" {
		body["code"] = told.Code
	}
	if told.Field != "" {
		body["field"] = told.Field
	}
	if told.Detail != "" {
		body["detail"] = told.Detail
	}
	Write(w, told.Status, map[string]any{"error": body})
}

// stored maps storage and refusal errors to HTTP failures, setting Retry-After on transient store errors. A missing record, and a Connect
// error with a code that says the request cannot be served as sent, answer with the status that code means, so a refusal is never
// reported as a server failure.
func stored(err error) *failure {
	if refusal, refused := fault.Refused(err); refused {
		return refusedBy(refusal, err)
	}
	if fault.StoreFailure(err) {
		return &failure{Status: http.StatusServiceUnavailable, Kind: serverError, Code: fault.ReasonStorageUnavailable, Message: plain(err),
			Headers: map[string]string{"Retry-After": "1"}}
	}
	if errors.Is(err, fault.ErrNotFound) {
		return &failure{Status: http.StatusNotFound, Kind: notFound, Code: fault.ReasonNotFound, Message: plain(err)}
	}
	if sent, ok := errors.AsType[*connect.Error](err); ok {
		if told := coded(sent); told != nil {
			return told
		}
	}
	return &failure{Status: http.StatusInternalServerError, Kind: serverError, Code: "internal_error", Message: plain(err)}
}

// coded maps a Connect error that a store, the runner or the agent gave to the HTTP failure its code means, with the code's name as the
// error code. A code that means the server failed gives nil.
func coded(sent *connect.Error) *failure {
	told := &failure{Kind: invalidRequest, Code: sent.Code().String(), Message: plain(sent)}
	switch sent.Code() {
	case connect.CodeInvalidArgument, connect.CodeOutOfRange:
		told.Status = http.StatusBadRequest
	case connect.CodeNotFound:
		told.Status, told.Kind = http.StatusNotFound, notFound
	case connect.CodeAlreadyExists, connect.CodeFailedPrecondition, connect.CodeAborted:
		told.Status = http.StatusConflict
	case connect.CodePermissionDenied:
		told.Status = http.StatusForbidden
	case connect.CodeResourceExhausted:
		told.Status, told.Kind, told.Headers = http.StatusTooManyRequests, rateLimited, map[string]string{"Retry-After": "1"}
	case connect.CodeUnavailable:
		told.Status, told.Kind, told.Headers = http.StatusServiceUnavailable, serverError, map[string]string{"Retry-After": "1"}
	case connect.CodeDeadlineExceeded:
		told.Status, told.Kind = http.StatusGatewayTimeout, serverError
	case connect.CodeUnimplemented:
		told.Status, told.Kind = http.StatusNotImplemented, serverError
	default:
		return nil
	}
	return told
}

// refusedBy maps a session store refusal to its HTTP status and error code, adding Retry-After on retryable codes.
func refusedBy(refusal *fault.Refusal, err error) *failure {
	told := &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: refusal.Reason, Message: plain(err), Field: refusal.Field,
		Detail: refusal.Detail}
	switch refusal.Reason {
	case fault.ReasonInvalidParams:
		told.Status = http.StatusBadRequest
	case fault.ReasonPermissionDenied:
		told.Status = http.StatusForbidden
	case fault.ReasonNotFound:
		told.Status, told.Kind = http.StatusNotFound, notFound
	case fault.ReasonSessionDeleted:
		told.Status = http.StatusGone
	case fault.ReasonQueueFull:
		told.Status, told.Kind = http.StatusTooManyRequests, rateLimited
	case fault.ReasonStorageUnavailable, fault.ReasonChainMoved:
		told.Status, told.Kind, told.Headers = http.StatusServiceUnavailable, serverError, map[string]string{"Retry-After": "1"}
	}
	return told
}

// scrubbed masks secrets in failure text a response carries, whatever the profile's redaction setting says.
func scrubbed(profile, text string) string {
	if text == "" {
		return ""
	}
	return redact.Text(profile, text, redact.Mode{Force: true})
}

// plain extracts the underlying Connect error message without wrapping prefixes, or falls back to err.Error().
func plain(err error) string {
	if sent, ok := errors.AsType[*connect.Error](err); ok && sent.Message() != "" {
		return sent.Message()
	}
	return err.Error()
}

// Decode unmarshals a JSON request body up to bodyLimit bytes into into.
func Decode(w http.ResponseWriter, r *http.Request, into any) error {
	return decode(w, r, into, false)
}

// Optional decodes an optional request body like Decode, and leaves into unchanged when the body is empty or blank. It reads the body to
// learn that, so a request sent in chunks or over HTTP/2 without a Content-Length header counts as a request without a body when it
// sends nothing. Such a request has a ContentLength of -1.
func Optional(w http.ResponseWriter, r *http.Request, into any) error {
	return decode(w, r, into, true)
}

// decode reads the request body for Decode and Optional and unmarshals it into into, accepting an empty or blank body when optional is
// set.
func decode(w http.ResponseWriter, r *http.Request, into any, optional bool) error {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, bodyLimit))
	if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
		return &failure{Status: http.StatusRequestEntityTooLarge, Kind: invalidRequest, Code: "request_too_large",
			Message: "Request exceeds the " + strs.Size(bodyLimit) + " limit. Send less data in one request."}
	}
	if err != nil {
		return invalid("Failed to read request body. Try again.")
	}
	if optional && len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, into); err != nil {
		return invalid("Request body must be a valid JSON object matching this route's schema.")
	}
	return nil
}

// Flag parses a boolean, numeric, or string flag value, returning otherwise if unrecognized.
func Flag(value any, otherwise bool) bool {
	switch v := value.(type) {
	case bool:
		return v
	case float64:
		return v != 0
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		}
	}
	return otherwise
}

// tuning holds per-request reasoning effort and service tier overrides.
type tuning struct {
	effort, speed string
}

// tuned extracts reasoning effort and service tier from OpenAI top-level fields or nested model_options.
func tuned(raw []byte) (tuning, error) {
	type options struct {
		Reasoning json.RawMessage `json:"reasoning"`
		Effort    any             `json:"reasoning_effort"`
		Tier      any             `json:"service_tier"`
		Fast      any             `json:"fast"`
	}
	var body struct {
		options
		Options *options `json:"model_options"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return tuning{}, nil
	}
	var out tuning
	for _, asked := range []*options{&body.options, body.Options} {
		if asked == nil {
			continue
		}
		var reasoning struct {
			Enabled *bool `json:"enabled"`
			Effort  any   `json:"effort"`
		}
		json.Unmarshal(asked.Reasoning, &reasoning)
		effort := strings.ToLower(strings.TrimSpace(cast.ToString(asked.Effort)))
		if effort == "" {
			effort = strings.ToLower(strings.TrimSpace(cast.ToString(reasoning.Effort)))
		}
		if reasoning.Enabled != nil && !*reasoning.Enabled {
			effort = "none"
		}
		if effort != "" {
			if !slices.Contains(provider.Efforts, effort) {
				return tuning{}, &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_reasoning_effort",
					Param: "reasoning_effort", Message: "Unsupported reasoning effort " + effort + ". Choose " +
						strs.Or(provider.Efforts) + "."}
			}
			out.effort = effort
		}
		// Ignore unrecognized or provider-delegated service tiers.
		switch strings.ToLower(strings.TrimSpace(cast.ToString(asked.Tier))) {
		case "priority", "fast", "on":
			out.speed = "fast"
		case "ultrafast", "ultra":
			out.speed = "ultrafast"
		case "default", "normal", "standard", "off":
			out.speed = "normal"
		case "":
			if asked.Fast != nil {
				out.speed = map[bool]string{true: "fast", false: "normal"}[Flag(asked.Fast, false)]
			}
		}
	}
	return out, nil
}

// keepalive is the interval between SSE comment lines sent on idle streams, inside the 20 second idle deadline common to API clients and
// proxies.
const keepalive = 10 * time.Second

// stream writes Server-Sent Events to an HTTP response writer.
type stream struct {
	mu      sync.Mutex
	w       http.ResponseWriter
	flusher http.Flusher
	// gone is set after a write failure to suppress further writes.
	gone bool
}

// events starts a server-sent event stream with custom and standard SSE headers.
func events(w http.ResponseWriter, headers map[string]string) *stream {
	for name, value := range headers {
		w.Header().Set(name, value)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	s := &stream{w: w, flusher: flusher}
	s.flush()
	return s
}

func (s *stream) flush() {
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

// send writes one SSE event, JSON-encoding non-string values.
func (s *stream) send(name string, data any) bool {
	var body []byte
	switch value := data.(type) {
	case string:
		body = []byte(value)
	case []byte:
		body = value
	default:
		encoded, err := json.Marshal(data)
		if err != nil {
			return false
		}
		body = encoded
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gone {
		return false
	}
	var out strings.Builder
	if name != "" {
		out.WriteString("event: " + name + "\n")
	}
	for line := range strings.SplitSeq(string(body), "\n") {
		out.WriteString("data: " + line + "\n")
	}
	out.WriteString("\n")
	if _, err := io.WriteString(s.w, out.String()); err != nil {
		s.gone = true
		return false
	}
	s.flush()
	return true
}

// numbered writes an SSE event with an id for Last-Event-ID resumption.
func (s *stream) numbered(id int, data any) bool {
	body, err := json.Marshal(data)
	if err != nil {
		return false
	}
	return s.raw("id: " + strconv.Itoa(id) + "\ndata: " + string(body) + "\n\n")
}

// raw writes preformatted SSE lines and flushes.
func (s *stream) raw(lines string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gone {
		return false
	}
	if _, err := io.WriteString(s.w, lines); err != nil {
		s.gone = true
		return false
	}
	s.flush()
	return true
}

// beat writes an SSE keepalive comment.
func (s *stream) beat() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gone {
		return false
	}
	if _, err := io.WriteString(s.w, ": keepalive\n\n"); err != nil {
		s.gone = true
		return false
	}
	s.flush()
	return true
}

// Feed answers a registrant's route with a server-sent event stream that has the API's stream headers and sends the keepalive comment
// every keepalive interval. follow writes the events through send, which writes one named event and reports false once the client is
// gone. send encodes data in JSON, and writes a string or bytes unchanged. The context given to follow ends when the request ends or a
// write fails, and Feed returns after follow returns and the keepalive comments stop. While the stream is open its client counts as
// attached (Attend), so the server neither ends nor suspends itself for idleness under it.
func Feed(w http.ResponseWriter, r *http.Request, follow func(ctx context.Context, send func(name string, data any) bool)) {
	defer Attend(r)()
	out := events(w, nil)
	ctx, cancel := context.WithCancel(r.Context())
	var beats sync.WaitGroup
	defer beats.Wait()
	defer cancel()
	beats.Go(func() {
		beat := time.NewTicker(keepalive)
		defer beat.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-beat.C:
				if !out.beat() {
					cancel()
					return
				}
			}
		}
	})
	follow(ctx, func(name string, data any) bool {
		if out.send(name, data) {
			return true
		}
		cancel()
		return false
	})
}

// cors sets CORS response headers when the Origin header matches a configured allowed origin.
func cors(w http.ResponseWriter, r *http.Request, cfg *config.Config) {
	origin := r.Header.Get("Origin")
	allowed := cfg.GetStringSlice(apiconfig.CORSOrigins)
	if origin == "" || len(allowed) == 0 {
		return
	}
	switch {
	case slices.Contains(allowed, "*"):
		w.Header().Set("Access-Control-Allow-Origin", "*")
	case slices.Contains(allowed, origin):
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Add("Vary", "Origin")
	default:
		return
	}
	w.Header().Set("Access-Control-Allow-Methods", allowedMethods)
	w.Header().Set("Access-Control-Allow-Headers", allowedHeaders)
	w.Header().Set("Access-Control-Expose-Headers", exposedHeaders)
	w.Header().Set("Access-Control-Max-Age", "600")
}

// CORS sets the CORS headers an HTTP API answer carries for the origins in api.cors_origins of cfg, on a route that another registrant
// serves under the paths the API claims, such as the public status at /api/status. The API answers the browser preflight for such a
// route (Mount).
func CORS(w http.ResponseWriter, r *http.Request, cfg *config.Config) {
	cors(w, r, cfg)
}
