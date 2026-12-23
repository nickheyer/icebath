package transport

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ErrorBodyLimit caps the number of bytes read from an HTTP error response body.
const ErrorBodyLimit = 1 << 20

// Timeout phase identifiers.
const (
	PhaseConnect = "connect"
	PhaseRead    = "read"
)

// TimeoutError wraps a timeout failure with the request phase in which it occurred.
type TimeoutError struct {
	Phase string
	Err   error
}

func (e *TimeoutError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return "Request timed out."
}

func (e *TimeoutError) Unwrap() error { return e.Err }

func (e *TimeoutError) Timeout() bool { return true }

// StreamError represents an error payload received inside a response stream or error-finish text.
type StreamError struct {
	Status int
	Body   map[string]any
	Text   string
	Header http.Header
}

func (e *StreamError) Error() string {
	object, _ := e.Body["error"].(map[string]any)
	text := "Provider stream error"
	if e.Status != 0 {
		text += fmt.Sprintf(" (HTTP %d)", e.Status)
	}
	if code := scalar(object["code"]); code != "" {
		text += ", code " + code
	}
	if message := scalar(object["message"]); message != "" {
		text += ": " + message
	}
	return text
}

// CodeNotJSON and CodeEmptyFrame identify malformed or empty stream frames.
// CodePromptBlocked indicates the provider safety filter blocked the prompt without generating a reply.
const (
	CodeNotJSON       = "provider_stream_non_json_data"
	CodeEmptyFrame    = "provider_stream_empty_frame"
	CodePromptBlocked = "prompt_blocked"
)

// FrameError builds a StreamError for an empty or non-JSON stream frame, redacting any secrets before logging or display.
func FrameError(raw string, header http.Header) *StreamError {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return &StreamError{Body: ErrorBody(map[string]any{"code": CodeEmptyFrame,
			"message": "The provider returned an empty stream frame."}, 0), Header: header}
	}
	safe := redact.Text("", strings.ToValidUTF8(raw, "�"), redact.Mode{Force: true})
	return &StreamError{Body: ErrorBody(map[string]any{"code": CodeNotJSON, "message": safe}, 0), Text: safe, Header: header}
}

// Finish reasons indicating the response text itself contains an error payload.
var errorFinishes = []string{"error", "error_finish"}

// TextError parses an error payload returned as response text when finish indicates an error, or returns nil.
func TextError(text, finish string, header http.Header) *StreamError {
	if text == "" || !containsFold(errorFinishes, finish) {
		return nil
	}
	made := func(payload map[string]any, status int) *StreamError {
		return &StreamError{Status: status, Body: ErrorBody(payload, status), Text: text, Header: header}
	}
	for _, frame := range ParseEvents(text) {
		payload := object(frame.Data)
		status := frame.Status
		if status == 0 {
			status = PayloadStatus(payload)
		}
		if status >= 400 || strings.EqualFold(strings.TrimSpace(frame.Event), "error") || errorShaped(payload) {
			if payload == nil {
				payload = map[string]any{}
			}
			return made(payload, status)
		}
	}
	if payload := object(text); payload != nil {
		return made(payload, PayloadStatus(payload))
	}
	if strings.TrimSpace(text) != "" {
		return made(map[string]any{}, 0)
	}
	return nil
}

func containsFold(list []string, s string) bool {
	for _, item := range list {
		if strings.EqualFold(item, s) {
			return true
		}
	}
	return false
}

// ErrorBody normalizes a stream error payload into an OpenAI-style {"error": {...}} object.
func ErrorBody(payload map[string]any, status int) map[string]any {
	if payload == nil {
		payload = map[string]any{}
	} else if _, ok := payload["error"].(map[string]any); ok {
		return payload
	}
	code := first(payload["code"], payload["error_code"], payload["type"])
	if code == "" {
		code = "provider_stream_error"
		if status != 0 {
			code = fmt.Sprintf("HTTP_%d", status)
		}
	}
	message := first(payload["message"], payload["error_description"], payload["error"])
	message = cmp.Or(message, "The provider returned an error in the stream.")
	normalized := map[string]any{"message": message, "code": code}
	for _, key := range []string{"request_id", "param", "type"} {
		if v, ok := payload[key]; ok && v != nil && v != "" {
			normalized[key] = v
		}
	}
	return map[string]any{"error": normalized}
}

// PayloadStatus extracts an HTTP status code from status or error fields in payload.
func PayloadStatus(payload map[string]any) int {
	if payload == nil {
		return 0
	}
	candidates := []any{payload["status_code"], payload["status"], payload["http_status"]}
	if inner, ok := payload["error"].(map[string]any); ok {
		candidates = append(candidates, inner["status_code"], inner["status"], inner["http_status"], inner["code"])
	}
	for _, candidate := range append(candidates, payload["code"]) {
		if code := StatusOf(candidate); candidate != nil && code != 0 {
			return code
		}
	}
	return 0
}

func errorShaped(payload map[string]any) bool {
	if payload == nil {
		return false
	}
	switch payload["error"].(type) {
	case map[string]any, string:
		return true
	}
	return first(payload["message"]) != "" && (first(payload["code"], payload["error_code"]) != "" || PayloadStatus(payload) != 0)
}

// first returns the first non-empty scalar string representation from values.
func first(values ...any) string {
	for _, v := range values {
		switch c := v.(type) {
		case nil, map[string]any, []any:
		case string:
			if c != "" {
				return c
			}
		case bool:
			if c {
				return "true"
			}
		case float64:
			return strconv.FormatFloat(c, 'f', -1, 64)
		default:
			return fmt.Sprint(c)
		}
	}
	return ""
}

func scalar(v any) string {
	return first(v)
}

// object parses text as a JSON object after stripping whitespace and any UTF-8 BOM, returning nil otherwise.
func object(text string) map[string]any {
	text = strings.TrimSpace(strings.TrimPrefix(text, "\xef\xbb\xbf"))
	if !strings.HasPrefix(text, "{") {
		return nil
	}
	var out map[string]any
	if json.Unmarshal([]byte(text), &out) != nil {
		return nil
	}
	return out
}

// Refused provides request context for classifying HTTP, stream, and transport failures.
type Refused struct {
	Route provider.Route
	Model string
	// Provider spec used for error-code overrides and host ownership checks.
	Spec provider.Spec
	// Kinds is the registry whose provider kinds declare the error wording their servers send, or nil to match only the wording every
	// request format shares.
	Kinds *provider.Registry
	// Optional post-classification hook (such as extension hooks).
	Classify func(failure *provider.APIError)
	// Sent request body, used to distinguish client-sent parameters from server-injected parameters.
	Sent map[string]any
	// Known model facts, used to detect vendor-prefixed model names on 404 errors.
	Known *Model
}

// HTTP classifies an HTTP error response from its status code, body, and headers.
func (r Refused) HTTP(status int, body []byte, header http.Header) *provider.APIError {
	text := strings.ToValidUTF8(string(body), "�")
	raw := fmt.Sprintf("HTTP %d: %s", status, strings.TrimSpace(text))
	if payload := object(text); payload != nil {
		if message := scalar(errorObject(payload)["message"]); message != "" {
			raw = fmt.Sprintf("HTTP %d: %s", status, message)
		}
	} else if strings.TrimSpace(text) == "" {
		raw = fmt.Sprintf("HTTP %d: %s", status, http.StatusText(status))
	}
	return r.classify(status, text, header, errors.New(raw), raw, true)
}

// Stream classifies an error received inside a response stream.
func (r Refused) Stream(err *StreamError) *provider.APIError {
	encoded, _ := json.Marshal(err.Body)
	failure := r.classify(err.Status, string(encoded), err.Header, err, err.Error(), false)
	if failure.Message == "" {
		failure.Message = strs.Head(err.Error(), messageLimit)
	}
	return failure
}

// Transport classifies a transport-level failure, returning context errors directly and preserving Refusal messages without retries.
func (r Refused) Transport(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if refusal, ok := errors.AsType[*Refusal](err); ok {
		return &provider.APIError{Provider: r.Route.Provider, Model: r.Model, Kind: vFormat.reason.Kind(), Reason: vFormat.reason,
			Hints: vFormat.hints, Message: refusal.Message, Err: err, Own: true}
	}
	// icebath's own reader panicked: the same reply would hit the same code again, so the route is not retried and the failure keeps
	// icebath's words.
	if crash, ok := errors.AsType[*CrashError](err); ok {
		v := verdictOf(provider.ReasonUnknown)
		return &provider.APIError{Provider: r.Route.Provider, Model: r.Model, Kind: v.reason.Kind(), Reason: v.reason, Hints: v.hints,
			Message: crash.Error(), Err: err, Own: true, Retry: new(false)}
	}
	return r.classify(0, "", nil, err, err.Error(), false)
}

// Empty builds an APIError for an empty response with the given message.
func (r Refused) Empty(message string, err error) *provider.APIError {
	v := verdictOf(provider.ReasonEmpty)
	failure := &provider.APIError{Provider: r.Route.Provider, Model: r.Model, Kind: v.reason.Kind(), Reason: v.reason, Hints: v.hints,
		Message: message, Err: err, Own: true}
	r.classified(failure)
	return failure
}

// shownHost extracts the display host from route while preserving unexpanded ${VAR} placeholders.
func shownHost(route provider.Route) string {
	shown := route.Shown()
	if shown == route.BaseURL {
		return httpx.BaseHost(route.BaseURL)
	}
	if _, rest, found := strings.Cut(shown, "://"); found {
		shown = rest
	}
	if end := strings.IndexAny(shown, "/?#"); end >= 0 {
		shown = shown[:end]
	}
	return shown
}

// owns reports whether route.BaseURL belongs to r.Spec's canonical domains.
func (r Refused) owns() bool {
	host := httpx.BaseHost(r.Route.BaseURL)
	if host == "" || r.Spec.Name == "" || host == httpx.BaseHost(r.Spec.BaseURL) {
		return true
	}
	for _, domain := range r.Spec.Hostnames {
		if httpx.BaseHostMatches(r.Route.BaseURL, domain) {
			return true
		}
	}
	if r.Spec.Claims != nil && r.Spec.Claims(r.Route.BaseURL) {
		return true
	}
	return r.Spec.BaseURL == ""
}

func errorObject(body map[string]any) map[string]any {
	if inner, ok := body["error"].(map[string]any); ok {
		return inner
	}
	return map[string]any{}
}

// bodyStatus extracts a 4xx/5xx HTTP status code from error fields in body, or returns 0.
func bodyStatus(body map[string]any) int {
	inner := errorObject(body)
	for _, candidate := range []any{inner["status_code"], inner["status"], inner["http_status"], inner["code"], body["code"]} {
		if f, ok := candidate.(float64); ok && f == float64(int(f)) && f >= 400 && f < 600 {
			return int(f)
		}
	}
	return 0
}

// messages returns candidate error message strings from body in priority order.
func messages(body map[string]any) []string {
	if body == nil {
		return nil
	}
	out := []string{Text(errorObject(body)["message"]), Text(body["message"]), Text(body["errorMessage"])}
	if args, ok := body["errorArgs"].(map[string]any); ok {
		out = append(out, Text(args["reason"]))
	}
	switch detail := body["detail"].(type) {
	case map[string]any:
		out = append(out, Text(detail["message"]))
	case string:
		out = append(out, detail)
	}
	return out
}

// extracted returns the primary user-facing error message from body, falling back to raw.
func extracted(raw string, body map[string]any) string {
	for _, m := range messages(body) {
		if strings.TrimSpace(m) != "" {
			return strings.TrimSpace(m)
		}
	}
	return raw
}

// messageOf builds a lowercase text corpus for pattern matching from raw, body, and a routing gateway's upstream error metadata.
func messageOf(raw string, body map[string]any, text string) string {
	parts := []string{raw}
	if body == nil {
		if t := strings.ToLower(strings.TrimSpace(text)); t != "" && !strings.Contains(raw, t) {
			parts = append(parts, strs.Head(t, 8000))
		}
		return strings.Join(parts, " ")
	}
	inner := errorObject(body)
	message := strings.ToLower(scalar(inner["message"]))
	message = cmp.Or(message, strings.ToLower(scalar(body["message"])))
	if message != "" && !strings.Contains(raw, message) {
		parts = append(parts, message)
	}
	if metadata, ok := inner["metadata"].(map[string]any); ok {
		wrapped, _ := metadata["raw"].(string)
		if upstream := strings.ToLower(scalar(errorObject(object(wrapped))["message"])); upstream != "" && !strings.Contains(raw, upstream) &&
			!strings.Contains(message, upstream) {
			parts = append(parts, upstream)
		}
	}
	return strings.Join(parts, " ")
}

// errorCode extracts the provider error code or type string from body.
func errorCode(body map[string]any) string {
	if len(body) == 0 {
		return ""
	}
	return codeOf(body, []string{"code", "error_code", "errorCode"}, true)
}

func codeOf(payload map[string]any, keys []string, nested bool) string {
	if payload == nil {
		return ""
	}
	if inner, ok := payload["error"].(map[string]any); ok {
		code := inner["code"]
		if !truthy(code) {
			code = inner["type"]
		}
		if !truthy(code) {
			code = ""
		}
		if _, text := code.(string); !text && truthy(inner["status"]) {
			code = inner["status"]
		}
		if s, ok := code.(string); ok && strings.TrimSpace(s) != "" && strings.TrimSpace(s) != "400" {
			return strings.TrimSpace(s)
		}
		if message, ok := inner["message"].(string); nested && ok && strings.HasPrefix(strings.TrimSpace(message), "{") {
			if code := codeOf(object(message), []string{"code", "error_code"}, false); code != "" {
				return code
			}
		}
	}
	for _, key := range keys {
		value := payload[key]
		if !truthy(value) {
			continue
		}
		text := ""
		switch t := value.(type) {
		case string:
			text = strings.TrimSpace(t)
		case float64:
			if t == math.Trunc(t) && !math.IsInf(t, 0) {
				text = strconv.FormatFloat(t, 'f', -1, 64)
			}
		case bool:
			text = "True"
		}
		if text != "" && text != "400" {
			return text
		}
		break
	}
	return ""
}

// watched reports whether err is a timeout or cut produced by a stream Watch.
func watched(err error) bool {
	_, stalled := errors.AsType[*StallError](err)
	_, quiet := errors.AsType[*QuietError](err)
	_, capped := errors.AsType[*LifetimeError](err)
	_, cut := errors.AsType[*CutError](err)
	return stalled || quiet || capped || cut
}

// Summary returns a user-facing message for a connect or read timeout, or false for other errors.
func Summary(err error, provider string) (string, bool) {
	switch Phase(err) {
	case PhaseConnect:
		return "Connecting to the provider timed out. Check the provider's Base URL in /providers and your network.", true
	case PhaseRead:
		name := cmp.Or(strings.TrimSpace(provider), "the provider")
		return "The provider timed out waiting for a response. Raise " + name + "'s Timeout in /providers if the model needs longer.", true
	}
	return "", false
}

// Phase returns the timeout phase (PhaseConnect or PhaseRead) for err, or empty for non-timeout errors.
func Phase(err error) string {
	phase := ""
	for current := err; current != nil; current = errors.Unwrap(current) {
		switch e := current.(type) {
		case *provider.APIError:
			continue
		case *TimeoutError:
			if e.Phase == PhaseConnect {
				return PhaseConnect
			}
			phase = PhaseRead
			continue
		case *net.OpError:
			if !e.Timeout() {
				return phase
			}
			if e.Op == "dial" {
				return PhaseConnect
			}
			phase = PhaseRead
			continue
		}
		if current == context.DeadlineExceeded || current == os.ErrDeadlineExceeded {
			return PhaseRead
		}
		if timeout, ok := current.(interface{ Timeout() bool }); ok && timeout.Timeout() {
			phase = PhaseRead
			continue
		}
		if phase != "" {
			break
		}
	}
	return phase
}

// Timed wraps err in a TimeoutError with phase if it is a timeout and not already wrapped.
func Timed(err error, phase string) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*TimeoutError](err); ok {
		return err
	}
	timeout := errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded)
	if t, ok := errors.AsType[interface {
		error
		Timeout() bool
	}](err); ok && t.Timeout() {
		timeout = true
	}
	if !timeout {
		return err
	}
	if found := Phase(err); found != "" {
		phase = found
	}
	return &TimeoutError{Phase: phase, Err: err}
}
