package provider

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Error signatures returned by the ChatGPT backend when rejecting a replayed encrypted reasoning item.
const (
	maskedCode    = "invalid_prompt"
	maskedMessage = "request blocked."
	maskedDetail  = "unsupported content type"
)

// refusal classifies masked ChatGPT backend errors (HTTP 400 or status 0) as encrypted reasoning replay failures so the caller can strip reasoning and retry or fall back.
func refusal(failure *provider.APIError) {
	if failure.StatusCode != 0 && failure.StatusCode != http.StatusBadRequest || !masked(failure) {
		return
	}
	failure.Reason = provider.ReasonEncrypted
	failure.Kind = failure.Reason.Kind()
	failure.Hints = provider.Hints{Fallback: true}
	failure.RouteRejects = false
	// Mark the error as originating from the provider, even if initially treated as an empty reply.
	failure.Own = false
}

// masked reports whether failure matches one of the ChatGPT backend's masked replay-refusal signatures.
func masked(failure *provider.APIError) bool {
	texts := errorTexts(failure)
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

// errorTexts returns the normalized lowercase message and underlying error string from failure.
func errorTexts(failure *provider.APIError) []string {
	texts := []string{strings.ToLower(strings.TrimSpace(failure.Message))}
	if failure.Err != nil {
		texts = append(texts, strings.ToLower(strings.TrimSpace(failure.Err.Error())))
	}
	return texts
}

// bodyMessage extracts the first non-empty error message from body (checking error.message, message, errorMessage, errorArgs.reason, and detail) in trimmed lowercase.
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
