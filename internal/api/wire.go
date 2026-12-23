package api

import (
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
	allowedMethods = "GET, POST, PATCH, DELETE, OPTIONS"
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

// stored maps storage and refusal errors to HTTP failures, setting Retry-After on transient store errors.
func stored(err error) *failure {
	if refusal, refused := fault.Refused(err); refused {
		return refusedBy(refusal, err)
	}
	if fault.StoreFailure(err) {
		return &failure{Status: http.StatusServiceUnavailable, Kind: serverError, Code: fault.ReasonStorageUnavailable, Message: plain(err),
			Headers: map[string]string{"Retry-After": "1"}}
	}
	return &failure{Status: http.StatusInternalServerError, Kind: serverError, Code: "internal_error", Message: err.Error()}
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
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, bodyLimit))
	if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
		return &failure{Status: http.StatusRequestEntityTooLarge, Kind: invalidRequest, Code: "request_too_large",
			Message: "Request exceeds the " + strs.Size(bodyLimit) + " limit. Send less data in one request."}
	}
	if err != nil {
		return invalid("Failed to read request body. Try again.")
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
