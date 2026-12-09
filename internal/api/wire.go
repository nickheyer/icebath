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

	apiconfig "github.com/nickheyer/icebath/v2/internal/api/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// bodyLimit is the size limit in bytes for a request body
const bodyLimit = 10_000_000

// The failure types below are the error types that an OpenAI client distinguishes
const (
	invalidRequest = "invalid_request_error"
	serverError    = "server_error"
	notFound       = "not_found_error"
	rateLimited    = "rate_limit_error"
)

// allowedMethods and allowedHeaders list the methods and request headers that a page from an allowed website may send. exposedHeaders
// lists the response headers that such a page may read
const (
	allowedMethods = "GET, POST, PATCH, DELETE, OPTIONS"
	allowedHeaders = "Authorization, Content-Type, Idempotency-Key, Last-Event-ID, X-Icebath-Session-Id, X-Icebath-Session-Key"
	exposedHeaders = "X-Icebath-Session-Id, X-Icebath-Session-Key, X-Icebath-Completed, X-Icebath-Partial, X-Icebath-Error, " +
		"Idempotency-Replayed, Retry-After"
)

// replayedHeader marks a response that the API gave before to a request sent again under the same idempotency key
const replayedHeader = "Idempotency-Replayed"

// guarded lists the headers that every response carries. They keep a browser from framing, sniffing or running the response, and from
// sending the referrer
var guarded = [][2]string{
	{"Content-Security-Policy", "default-src 'none';frame-ancestors 'none'"},
	{"Permissions-Policy", "camera=(), microphone=(), geolocation=()"},
	{"X-Content-Type-Options", "nosniff"},
	{"X-Frame-Options", "DENY"},
	{"X-XSS-Protection", "0"},
	{"Referrer-Policy", "no-referrer"},
}

// failure is an API error: the HTTP status and the error object that an OpenAI client reads
type failure struct {
	Status              int
	Kind, Code, Message string
	// Param is the request field that the failure concerns, and it is empty when the failure concerns the whole request
	Param string
	// Field and Detail identify the check that refused and why, for a refusal by the session store. Both are empty when the failure is
	// not such a refusal
	Field, Detail string
	// Headers are the response headers that the failure sets, for example when to try again
	Headers map[string]string
}

func (f *failure) Error() string { return f.Message }

// invalid returns the failure for a request that the API can't understand, with the message formatted from args
func invalid(message string, args ...any) *failure {
	return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Message: fmt.Sprintf(message, args...)}
}

// unshaped returns the failure for a request with a JSON field in the wrong type for the route, for example text in place of a list
func unshaped() *failure {
	return invalid("A request field has the wrong type for this route, such as a string in place of a list. Send each field " +
		"with the documented type.")
}

// missing returns the not found failure with the code, for a record that the request names and the API does not have
func missing(code, message string, args ...any) *failure {
	return &failure{Status: http.StatusNotFound, Kind: notFound, Code: code, Message: fmt.Sprintf(message, args...)}
}

// Write sends the value as the JSON response body with the status
func Write(w http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		status, body = http.StatusInternalServerError, []byte(`{"error":{"message":"The answer could not be written.","type":"server_error"}}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
}

// fail answers with the failure in the shape that an OpenAI client reads. A refusal by the session store answers with its reason as the
// code and the status for the reason, and a session store failure answers as storage_unavailable. Any other error is an internal
// server error. The message never carries a secret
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

// stored returns the API failure for an error that the API did not make. A refusal by the session store gives the failure for its
// reason. A session store failure gives a storage_unavailable failure with status 503, and the client may try again after a second,
// because a busy or failing store may answer the same request later. Any other error gives an internal server error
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

// refusedBy returns the API failure for a refusal by the session store: the reason as its code, the check that fired and why, and the
// status for the reason. The message is the plain sentence from the service error that err carries. A refusal that a retry clears also
// asks the client to try again after a second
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

// plain returns the sentence from the service error in the chain of err, without the prefixes that wrapping adds. An error with no
// service error, or with an empty message on it, gives its own text
func plain(err error) string {
	if sent, ok := errors.AsType[*connect.Error](err); ok && sent.Message() != "" {
		return sent.Message()
	}
	return err.Error()
}

// Decode reads the JSON request body into the value, up to bodyLimit bytes. A body that is too large, unreadable or not JSON in the
// shape the route expects gives a failure in the shape that an OpenAI client reads
func Decode(w http.ResponseWriter, r *http.Request, into any) error {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, bodyLimit))
	if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
		return &failure{Status: http.StatusRequestEntityTooLarge, Kind: invalidRequest, Code: "request_too_large",
			Message: "The request is over the " + strs.Size(bodyLimit) + " limit. Send less in one request."}
	}
	if err != nil {
		return invalid("The body of the request could not be read. Send it again.")
	}
	if err := json.Unmarshal(data, into); err != nil {
		return invalid("The request body is not JSON in the shape this route expects. Send its fields as a JSON object.")
	}
	return nil
}

// Flag returns a request flag that clients send as a boolean, a number or a word, and otherwise for a value that is none of those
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

// tuning is the reasoning effort and the speed that a request wants from its model, beside the model choice. The speed applies where the
// provider sells a faster tier, and an empty field leaves that setting unchanged
type tuning struct {
	effort, speed string
}

// tuned reads the reasoning effort and the speed that a request body wants from its model. Programs send them with the field names of
// the OpenAI API: reasoning_effort or the effort inside reasoning, and service_tier or fast. The same fields under model_options win over
// the top level fields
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
					Param: "reasoning_effort", Message: "The reasoning effort " + effort + " is not a level that models support. Ask for " +
						strs.Or(provider.Efforts) + "."}
			}
			out.effort = effort
		}
		// A tier with no meaning here, for example a tier that a program leaves to the provider, changes nothing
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

// keepalive is the interval between comment lines on a quiet stream, which keep proxies from closing the connection
const keepalive = 15 * time.Second

// stream is a response sent as server-sent events while the API produces it
type stream struct {
	mu      sync.Mutex
	w       http.ResponseWriter
	flusher http.Flusher
	// gone reports that the client stopped reading, so the stream writes nothing more
	gone bool
}

// events starts a server-sent event response with the given headers and the headers that every stream sets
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

// send writes one server-sent event: the event name when it is set, then the data, with values encoded as JSON and text sent unchanged.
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

// numbered sends one event with an id, which a client that reconnects passes back to receive the events after it
func (s *stream) numbered(id int, data any) bool {
	body, err := json.Marshal(data)
	if err != nil {
		return false
	}
	return s.raw("id: " + strconv.Itoa(id) + "\ndata: " + string(body) + "\n\n")
}

// raw writes the lines unchanged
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

// beat writes a comment line that clients ignore, which shows that the stream is still open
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

// cors adds the headers that let a page from an allowed website read the response in a browser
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
