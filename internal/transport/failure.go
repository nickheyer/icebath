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

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// ErrorBodyLimit caps how many bytes icebath reads from a refused request's error body
const ErrorBodyLimit = 1 << 20

// Phases of a request a timeout can stop it in
const (
	PhaseConnect = "connect"
	PhaseRead    = "read"
)

// Request that ran out of time in a phase
type TimeoutError struct {
	Phase string
	Err   error
}

func (e *TimeoutError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return "The request took too long."
}

func (e *TimeoutError) Unwrap() error { return e.Err }

func (e *TimeoutError) Timeout() bool { return true }

// StreamError is an error that a provider put inside its stream or sent as the reply text, together with the body it gave
type StreamError struct {
	Status int
	Body   map[string]any
	Text   string
	Header http.Header
}

func (e *StreamError) Error() string {
	object, _ := e.Body["error"].(map[string]any)
	text := "The provider sent an error in its reply"
	if e.Status != 0 {
		text += fmt.Sprintf(", with HTTP status %d", e.Status)
	}
	if code := scalar(object["code"]); code != "" {
		text += ", code " + code
	}
	if message := scalar(object["message"]); message != "" {
		text += ": " + message
	}
	return text
}

// CodeNotJSON and CodeEmptyFrame are the error codes for a stream frame that wasn't JSON and for an empty stream frame. CodePromptBlocked is
// the code of a stream error a wire returns when the provider's safety filter blocked the prompt and sent no reply, with the block's reason
// as its message
const (
	CodeNotJSON       = "provider_stream_non_json_data"
	CodeEmptyFrame    = "provider_stream_empty_frame"
	CodePromptBlocked = "prompt_blocked"
)

// FrameError returns the error for a stream frame that the decoder refused or that was empty. The frame's text is masked whatever the
// profile says, the values every profile keeps as secrets too, as the error is shown and logged
func FrameError(raw string, header http.Header) *StreamError {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return &StreamError{Body: ErrorBody(map[string]any{"code": CodeEmptyFrame,
			"message": "The provider's reply held an empty piece with nothing in it."}, 0), Header: header}
	}
	safe := redact.Text("", strings.ToValidUTF8(raw, "�"), redact.Mode{Force: true})
	return &StreamError{Body: ErrorBody(map[string]any{"code": CodeNotJSON, "message": safe}, 0), Text: safe, Header: header}
}

// Finish reasons a relay ends with when the reply's text is an error
var errorFinishes = []string{"error", "error_finish"}

// TextError returns the error that a relay sent as the reply text, or nil when the reply is not an error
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

// Error payload in OpenAI's shape, with an error object holding its message and code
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
	message = cmp.Or(message, "The provider sent an error in its reply.")
	normalized := map[string]any{"message": message, "code": code}
	for _, key := range []string{"request_id", "param", "type"} {
		if v, ok := payload[key]; ok && v != nil && v != "" {
			normalized[key] = v
		}
	}
	return map[string]any{"error": normalized}
}

// HTTP status a payload or its error object names in its status fields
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

// First value given as text, skipping empty ones and objects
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

// object parses text as a JSON object after trimming spaces and a byte order mark. It returns nil when the text is not a JSON object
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

// Refused describes a failed request for the classifier: the provider and model that received it, whether the kind's own address served it,
// and the kind's hints for a refusal there
type Refused struct {
	Route provider.Route
	Model string
	// Kind of the provider, for its hints and its address
	Spec provider.Spec
	// Classify receives each failure after classification and before the wire acts on it, for example the session's plugin hooks that
	// classify failures. It is nil when nothing receives failures
	Classify func(failure *provider.APIError)
	// Sent is the request body that went out, or nil when the wire does not keep it. When the provider refuses a field that the body did not
	// carry, the provider's own server added that field
	Sent map[string]any
	// Known is what is known of the request's model on its route, which tells a 404 for a bare model id the catalog lists only under a
	// vendor prefix from a wrong address. It is nil when the wire knows nothing of the model
	Known *Model
}

// HTTP returns the error for a request the provider refused, with the status and the whole body. The whole body is read with its message,
// as a provider's code, type and param say what its words may not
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

// Stream returns the error for a provider error inside a stream
func (r Refused) Stream(err *StreamError) *provider.APIError {
	encoded, _ := json.Marshal(err.Body)
	failure := r.classify(err.Status, string(encoded), err.Header, err, err.Error(), false)
	if failure.Message == "" {
		failure.Message = strs.Head(err.Error(), messageLimit)
	}
	return failure
}

// Transport returns the error for a request that failed in transit, before or while the answer came. It returns the context error when the
// context was cancelled. A refusal from a registrant on the wire keeps the registrant's message, and the request is never sent again
func (r Refused) Transport(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if refusal, ok := errors.AsType[*Refusal](err); ok {
		return &provider.APIError{Provider: r.Route.Provider, Model: r.Model, Kind: vFormat.reason.Kind(), Reason: vFormat.reason,
			Hints: vFormat.hints, Message: refusal.Message, Err: err, Own: true}
	}
	return r.classify(0, "", nil, err, err.Error(), false)
}

// Empty returns the error for a reply that came back empty, with the given message
func (r Refused) Empty(message string, err error) *provider.APIError {
	v := verdictOf(provider.ReasonEmpty)
	failure := &provider.APIError{Provider: r.Route.Provider, Model: r.Model, Kind: v.reason.Kind(), Reason: v.reason, Hints: v.hints,
		Message: message, Err: err, Own: true}
	r.classified(failure)
	return failure
}

// shownHost returns the host from the route address for the user, spelled the way the settings write it, with every ${NAME} unchanged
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

// owns reports whether the route address belongs to the provider kind. A sign in refused at such an address did not go to another server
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

// bodyStatus returns the HTTP error status that a body gives in its error object or code, or 0 when the body has no such status
func bodyStatus(body map[string]any) int {
	inner := errorObject(body)
	for _, candidate := range []any{inner["status_code"], inner["status"], inner["http_status"], inner["code"], body["code"]} {
		if f, ok := candidate.(float64); ok && f == float64(int(f)) && f >= 400 && f < 600 {
			return int(f)
		}
	}
	return 0
}

// Texts a body may give its message under, in order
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

// extracted returns the whole error message for the user: the body's own message, otherwise the raw text.
func extracted(raw string, body map[string]any) string {
	for _, m := range messages(body) {
		if strings.TrimSpace(m) != "" {
			return strings.TrimSpace(m)
		}
	}
	return raw
}

// messageOf returns the lower case text that classifies a refusal: the raw error, the body's message, and the upstream error message that
// OpenRouter wraps. The text is only matched, never shown: a body that is not JSON adds its first 8000 characters, which bounds the
// matching.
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

// errorCode returns the code that a body gives its error, for example rate_limit_exceeded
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

// watched reports whether a watch cut the request. A watch error explains the cause in its own words
func watched(err error) bool {
	_, stalled := errors.AsType[*StallError](err)
	_, quiet := errors.AsType[*QuietError](err)
	_, capped := errors.AsType[*LifetimeError](err)
	_, cut := errors.AsType[*CutError](err)
	return stalled || quiet || capped || cut
}

// Summary returns a line with the request's timeout phase and the setting to raise, or false for another error
func Summary(err error, provider string) (string, bool) {
	switch Phase(err) {
	case PhaseConnect:
		return "The connection to the provider took too long to open. Check the provider's Base URL in /providers and your network", true
	case PhaseRead:
		name := cmp.Or(strings.TrimSpace(provider), "the provider")
		return "The provider took too long to answer. If the model needs longer, raise " + name + "'s Timeout in /providers", true
	}
	return "", false
}

// Phase of a timeout in the error's chain, empty for another error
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

// Timed marks a failure in transit with the phase where it timed out. It returns err unchanged when err is not a timeout or already has a
// phase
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
