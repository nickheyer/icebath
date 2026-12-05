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

	"github.com/spf13/cast"

	apiconfig "github.com/nickheyer/icebath/v2/internal/api/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most bytes of the body of a request
const bodyLimit = 10_000_000

// Kinds of failure, as an OpenAI client tells them apart
const (
	invalidRequest = "invalid_request_error"
	serverError    = "server_error"
	notFound       = "not_found_error"
	rateLimited    = "rate_limit_error"
)

// The ways a browser is told a page of an allowed website may ask, the headers it may send and those of an answer it may read
const (
	allowedMethods = "GET, POST, PATCH, DELETE, OPTIONS"
	allowedHeaders = "Authorization, Content-Type, Idempotency-Key, Last-Event-ID, X-Icebath-Session-Id, X-Icebath-Session-Key"
	exposedHeaders = "X-Icebath-Session-Id, X-Icebath-Session-Key, X-Icebath-Completed, X-Icebath-Partial, X-Icebath-Error, " +
		"Idempotency-Replayed, Retry-After"
)

// Header of an answer given before to a request sent again under the same idempotency key
const replayedHeader = "Idempotency-Replayed"

// Headers of every answer, which keep a browser from doing anything with it a program would not
var guarded = [][2]string{
	{"Content-Security-Policy", "default-src 'none';frame-ancestors 'none'"},
	{"Permissions-Policy", "camera=(), microphone=(), geolocation=()"},
	{"X-Content-Type-Options", "nosniff"},
	{"X-Frame-Options", "DENY"},
	{"X-XSS-Protection", "0"},
	{"Referrer-Policy", "no-referrer"},
}

// A failure as the API answers it
type failure struct {
	Status              int
	Kind, Code, Message string
	// Which part of the request it is about, empty for none
	Param string
	// Headers the answer carries, such as when to try again
	Headers map[string]string
}

func (f *failure) Error() string { return f.Message }

// A request that asked for something the API can't make sense of
func invalid(message string, args ...any) *failure {
	return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Message: fmt.Sprintf(message, args...)}
}

// A request whose JSON holds a field of another kind than the route takes, such as text where a list belongs
func unshaped() *failure {
	return invalid("A request field has the wrong type for this route, such as a string in place of a list. Send each field " +
		"with the documented type.")
}

// Something the request named that is not there
func missing(code, message string, args ...any) *failure {
	return &failure{Status: http.StatusNotFound, Kind: notFound, Code: code, Message: fmt.Sprintf(message, args...)}
}

// Writes the value as the JSON answer of the status
func Write(w http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		status, body = http.StatusInternalServerError, []byte(`{"error":{"message":"The answer could not be written.","type":"server_error"}}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
}

// Answers with the failure in the shape an OpenAI client reads. Any other error is the server's own
func fail(w http.ResponseWriter, err error) {
	told, ok := errors.AsType[*failure](err)
	if !ok {
		told = &failure{Status: http.StatusInternalServerError, Kind: serverError, Code: "internal_error", Message: err.Error()}
	}
	for name, value := range told.Headers {
		w.Header().Set(name, value)
	}
	body := map[string]any{"message": told.Message, "type": told.Kind, "param": nil, "code": nil}
	if told.Param != "" {
		body["param"] = told.Param
	}
	if told.Code != "" {
		body["code"] = told.Code
	}
	Write(w, told.Status, map[string]any{"error": body})
}

// Reads the JSON a request carries into the value, at most as many bytes as a request may be. What it failed for is answered in the
// shape an OpenAI client reads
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

// A flag of a request that clients send as true, as a number or as a word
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

// What a request asks of the model that answers it, beside which model that is: how hard it thinks, and how fast it answers where the
// provider sells a faster tier. Empty for what the request leaves as it is
type tuning struct {
	effort, speed string
}

// Reads what the body of a request asks of its model. Programs say it the way the OpenAI API has them say it, as reasoning_effort, as
// the effort of reasoning and as service_tier, or all in one under model_options, which counts over the rest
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
				return tuning{}, &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_reasoning_effort", Param: "reasoning_effort",
					Message: "The reasoning effort " + effort + " is none a model thinks at. Ask for " + strs.Or(provider.Efforts) + "."}
			}
			out.effort = effort
		}
		// A tier the agent has no word for, such as the one a program leaves to the provider, changes nothing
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

// How often a stream that has nothing to say says so, which keeps what carries it from giving it up
const keepalive = 15 * time.Second

// An answer sent as events while it is made
type stream struct {
	mu      sync.Mutex
	w       http.ResponseWriter
	flusher http.Flusher
	// The program stopped listening, so nothing more is written
	gone bool
}

// Begins an answer of events, with the headers given beside those every stream has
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

// Sends one event under the number programs name it by when they come back for what followed it
func (s *stream) numbered(id int, data any) bool {
	body, err := json.Marshal(data)
	if err != nil {
		return false
	}
	return s.raw("id: " + strconv.Itoa(id) + "\ndata: " + string(body) + "\n\n")
}

// Writes the lines as they are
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

// Says the stream still lives, as a line no client reads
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

// Adds what a browser needs to let a page of an allowed website read the answer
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
