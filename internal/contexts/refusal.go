package contexts

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Refusal identifies why a provider rejected a request due to size, guiding compaction recovery.
type Refusal string

const (
	// Overflow indicates the request exceeded the model's context window.
	Overflow = Refusal(provider.ReasonContextOverflow)
	// TooLarge indicates the request payload exceeded the provider's size limit.
	TooLarge = Refusal(provider.ReasonPayloadTooLarge)
	// LongTier indicates a long request requires a higher-tier quota or extra usage.
	LongTier = Refusal(provider.ReasonLongContextTier)
	// ImageTooLarge indicates an attached image exceeded the provider's size or dimension limit.
	ImageTooLarge = Refusal(provider.ReasonImageTooLarge)
)

// ErrExhausted signals that a session can no longer fit in the model's context window and must continue in a new session.
var ErrExhausted = errors.New("The session no longer fits the model's context window.")

// Load summarizes request size against the model's window for classifying ambiguous provider errors.
type Load struct {
	Tokens   int
	Window   int
	Messages int
	// Reasons indicates a reasoning model, where connection drops usually reflect gateway idle timeouts rather than size overflow.
	Reasons bool
}

// large reports whether the session exceeds share of the context window or absolute token/message thresholds.
func (l Load) large(share float64, tokens, messages int) bool {
	return l.Window > 0 && float64(l.Tokens) > float64(l.Window)*share ||
		l.Window <= 256000 && (l.Tokens > tokens || l.Messages > messages)
}

// Refused classifies err as a size-related Refusal given load, or returns "" for unrelated errors.
func Refused(err error, load Load) Refusal {
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok {
		return ""
	}
	// Honor explicit plugin/hook Compress overrides before heuristic classification.
	if failure.Compress != nil && !*failure.Compress {
		return ""
	}
	switch refusal := Refusal(failure.Reason); refusal {
	case Overflow, TooLarge, LongTier, ImageTooLarge:
		return refusal
	}
	if failure.Compress != nil {
		return Overflow
	}
	switch {
	// Fall back to Kind when Reason is unset.
	case failure.Reason == "" && failure.Kind == provider.ErrContextOverflow && failure.StatusCode == 413:
		return TooLarge
	case failure.Reason == "" && failure.Kind == provider.ErrContextOverflow:
		return Overflow
	// Treat mid-stream disconnects and unexplained bare 400s on large sessions as likely overflow.
	case severed(failure) && !load.Reasons && load.large(0.6, 120000, 200):
		return Overflow
	case bare(failure) && load.large(0.4, 80000, 80):
		return Overflow
	}
	return ""
}

// severed reports whether the server dropped an already-established connection without a response.
func severed(failure *provider.APIError) bool {
	return failure.StatusCode == 0 && failure.Reason == provider.ReasonTimeout && failure.Disconnected && !unopened(failure.Err)
}

// unopened reports whether err occurred before a connection was established or during a TLS alert.
func unopened(err error) bool {
	if errors.Is(err, http.ErrSchemeMismatch) {
		return true
	}
	if _, ok := errors.AsType[tls.RecordHeaderError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return true
	}
	if op, ok := errors.AsType[*net.OpError](err); ok {
		switch op.Op {
		case "dial", "proxyconnect", "remote error", "local error":
			return true
		}
	}
	return false
}

// bare reports whether failure is an unexplained HTTP 400 with a generic body message under 30 characters.
func bare(failure *provider.APIError) bool {
	if failure.StatusCode != 400 {
		return false
	}
	switch failure.Reason {
	case provider.ReasonFormat:
		// Route-level rejections indicate the model/route mismatch rather than payload size.
		if !failure.Unexplained || failure.RouteRejects {
			return false
		}
	case "":
		if failure.Kind != "" && failure.Kind != provider.ErrInvalidRequest && failure.Kind != provider.ErrUnknown {
			return false
		}
	default:
		return false
	}
	return utf8.RuneCountInString(ownMessage(failure.Body)) < 30
}

// ownMessage extracts the provider error message from common JSON response body fields.
func ownMessage(body map[string]any) string {
	inner, _ := body["error"].(map[string]any)
	args, _ := body["errorArgs"].(map[string]any)
	candidates := []any{inner["message"], body["message"], body["errorMessage"], args["reason"]}
	switch detail := body["detail"].(type) {
	case map[string]any:
		candidates = append(candidates, detail["message"])
	case string:
		candidates = append(candidates, detail)
	}
	for _, candidate := range candidates {
		if text := strings.TrimSpace(textOf(candidate)); text != "" {
			return text
		}
	}
	return ""
}

// textOf formats a JSON value as text, returning "" for null, false, zero, or empty containers.
func textOf(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case nil:
		return ""
	case bool:
		if !v {
			return ""
		}
	case float64:
		if v == 0 {
			return ""
		}
	case map[string]any:
		if len(v) == 0 {
			return ""
		}
	case []any:
		if len(v) == 0 {
			return ""
		}
	}
	return fmt.Sprint(value)
}
