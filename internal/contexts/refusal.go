package contexts

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Way a provider refused a request for its size, which a compression may cure
type Refusal string

const (
	// The request is over the model's context window
	Overflow = Refusal(provider.ReasonContextOverflow)
	// The request body is over what the provider takes
	TooLarge = Refusal(provider.ReasonPayloadTooLarge)
	// A long request the account's tier does not cover without extra usage
	LongTier = Refusal(provider.ReasonLongContextTier)
	// A picture of the request is over what the provider takes
	ImageTooLarge = Refusal(provider.ReasonImageTooLarge)
)

// ErrExhausted ends a turn whose session can not be made to fit the model's context window, so later messages go to a new session
var ErrExhausted = errors.New("The session no longer fits the model's context window.")

// Size of the request a refusal is weighed against: its tokens, the model's window and its messages
type Load struct {
	Tokens   int
	Window   int
	Messages int
	// Reasons reports a model that takes reasoning, whose dropped connection is a gateway cutting a long silence more often than a size
	Reasons bool
}

// Whether the session is large enough for a vague refusal to be read as one of its size
func (l Load) large(share float64, tokens, messages int) bool {
	return l.Window > 0 && float64(l.Tokens) > float64(l.Window)*share ||
		l.Window <= 256000 && (l.Tokens > tokens || l.Messages > messages)
}

// How the provider refused the request for its size, empty for a failure of anything else
func Refused(err error, load Load) Refusal {
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok {
		return ""
	}
	// A plugin's classification decides whether a compression may cure the failure, and how the size refused it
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
	// A failure no classifier read is weighed by its kind
	case failure.Reason == "" && failure.Kind == provider.ErrContextOverflow && failure.StatusCode == 413:
		return TooLarge
	case failure.Reason == "" && failure.Kind == provider.ErrContextOverflow:
		return Overflow
	// The classifier does not know the session's size, so a dropped connection and a 400 that names nothing are read here as refusals of
	// a session large enough
	case severed(failure) && !load.Reasons && load.large(0.6, 120000, 200):
		return Overflow
	case bare(failure) && load.large(0.4, 80000, 80):
		return Overflow
	}
	return ""
}

// Whether the provider's server dropped a connection that had opened with no answer, as the classifier read the failure
func severed(failure *provider.APIError) bool {
	return failure.StatusCode == 0 && failure.Reason == provider.ReasonTimeout && failure.Disconnected && !unopened(failure.Err)
}

// Whether the error is of a connection that never opened or of a TLS alert, which no size of a request causes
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

// Whether the failure is a 400 that names nothing wrong: one no rule of the classifier read, or one no classifier read, with a message
// of its own under 30 characters
func bare(failure *provider.APIError) bool {
	if failure.StatusCode != 400 {
		return false
	}
	switch failure.Reason {
	case provider.ReasonFormat:
		// A route that does not serve the model says what is wrong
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

// The message a refusal's body gives as its own: the error object's, the body's, a Bedrock proxy's, a FastAPI relay's detail. Empty when
// it gives none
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

// The text of a JSON value, empty for null, false, zero and an empty object or list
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
