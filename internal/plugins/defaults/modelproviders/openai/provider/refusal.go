package provider

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// What the ChatGPT backend answers when it refuses a replayed encrypted reasoning item behind a mask: the code and message of its error,
// the two as the text of a failed reply, and the detail of the bare body it sends in their place
const (
	maskedCode    = "invalid_prompt"
	maskedMessage = "request blocked."
	maskedDetail  = "unsupported content type"
)

// refusal reads a refusal of a replayed encrypted reasoning item that the ChatGPT backend masks as a blocked request, with no status or a
// 400, as the refused replay it is: the wire drops the replayed reasoning and asks again when it has some, otherwise the session falls back
func refusal(failure *provider.APIError) {
	if failure.StatusCode != 0 && failure.StatusCode != http.StatusBadRequest || !masked(failure) {
		return
	}
	failure.Reason = provider.ReasonEncrypted
	failure.Kind = failure.Reason.Kind()
	failure.Hints = provider.Hints{Fallback: true}
	failure.RouteRejects = false
	// The words are the provider's, also on a failed reply the wire first took for an empty one
	failure.Own = false
}

// masked reports the exact bodies and texts of a masked replay refusal: a body whose detail is the unsupported content type, a text body
// that names that detail, the invalid_prompt code with the request blocked message, or the two as the whole text of a failed reply
func masked(failure *provider.APIError) bool {
	texts := said(failure)
	if detail, ok := failure.Body["detail"].(string); ok && strings.ToLower(strings.TrimSpace(detail)) == maskedDetail {
		return true
	}
	if len(failure.Body) == 0 && slices.ContainsFunc(texts, func(text string) bool {
		return strings.Contains(text, maskedDetail) && strings.Contains(text, "detail")
	}) {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(failure.Code), maskedCode) && bodyMessage(failure.Body) == maskedMessage {
		return true
	}
	return slices.Contains(texts, maskedCode+": "+maskedMessage)
}

// said returns the failure's message and the text of its error, each in lower case without the space around it
func said(failure *provider.APIError) []string {
	texts := []string{strings.ToLower(strings.TrimSpace(failure.Message))}
	if failure.Err != nil {
		texts = append(texts, strings.ToLower(strings.TrimSpace(failure.Err.Error())))
	}
	return texts
}

// bodyMessage returns the first message a body states, in lower case without the space around it: its error object's, its own, a relay's
// errorMessage or errorArgs reason, then its detail. Empty when it states none
func bodyMessage(body map[string]any) string {
	inner, _ := body["error"].(map[string]any)
	candidates := []any{inner["message"], body["message"], body["errorMessage"]}
	if args, ok := body["errorArgs"].(map[string]any); ok {
		candidates = append(candidates, args["reason"])
	}
	switch detail := body["detail"].(type) {
	case map[string]any:
		candidates = append(candidates, detail["message"])
	case string:
		candidates = append(candidates, detail)
	}
	for _, candidate := range candidates {
		switch value := candidate.(type) {
		case nil:
		case string:
			if value != "" {
				return strings.ToLower(strings.TrimSpace(value))
			}
		case bool:
			if value {
				return "true"
			}
		case float64:
			if value != 0 {
				return strings.ToLower(strings.TrimSpace(fmt.Sprint(value)))
			}
		case map[string]any:
			if len(value) > 0 {
				return strings.ToLower(strings.TrimSpace(fmt.Sprint(value)))
			}
		case []any:
			if len(value) > 0 {
				return strings.ToLower(strings.TrimSpace(fmt.Sprint(value)))
			}
		default:
			return strings.ToLower(strings.TrimSpace(fmt.Sprint(value)))
		}
	}
	return ""
}
