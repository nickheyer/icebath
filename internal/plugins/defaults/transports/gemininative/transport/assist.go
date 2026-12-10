package transport

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// assistLegs caps the number of continuation hops per Code Assist turn.
const assistLegs = 32

// assistRateWait separates short rate limits from exhausted quotas.
const assistRateWait = 5 * time.Minute

// assistQuota lists Google ErrorInfo reasons that indicate an exhausted quota.
var assistQuota = map[string]bool{"QUOTA_EXHAUSTED": true, "QUOTA_ENDPOINT_EXHAUSTED": true, "QUOTA_PRODUCT_EXHAUSTED": true,
	"QUOTA_RECIPE_EXHAUSTED": true, "INSUFFICIENT_G1_CREDITS_BALANCE": true}

// assistCapacity lists Google ErrorInfo reasons for temporary server capacity exhaustion.
var assistCapacity = map[string]bool{"MODEL_CAPACITY_EXHAUSTED": true, "MODEL_CAPACITY_EXCEEDED": true, "PREFILL_QUEUE_OVERLOADED": true,
	"TPU_EXECUTE_ERROR": true, "THROTTLED_TASK_LIMIT": true}

// assistMessageWait matches retry durations embedded in Code Assist error messages.
var assistMessageWait = regexp.MustCompile(`(?i)\b(?:after|retry\s+in)\s+((?:\d+(?:\.\d+)?(?:h|ms|m|s))+)`)

// wrap packages a generateContent request into a Code Assist envelope with model and project.
func (c *client) wrap(call *provider.Call, model string, request map[string]any) map[string]any {
	delete(request, "service_tier")
	if system, ok := request["systemInstruction"].(map[string]any); ok {
		system["role"] = "user"
	}
	// Code Assist expects thinkingLevel in uppercase enum form.
	generation, _ := request["generationConfig"].(map[string]any)
	if thinking, ok := generation["thinkingConfig"].(map[string]any); ok {
		if level, ok := thinking["thinkingLevel"].(string); ok {
			thinking["thinkingLevel"] = strings.ToUpper(strings.TrimSpace(level))
		}
	}
	envelope := map[string]any{"model": model, "project": c.route.Project, "request": request}
	if c.assist.Shape != nil {
		c.assist.Shape(call, envelope, request)
	}
	return envelope
}

// enveloped clones envelope with a new inner request payload.
func enveloped(envelope, request map[string]any) map[string]any {
	out := maps.Clone(envelope)
	out["request"] = request
	return out
}

// unwrapped extracts the inner generateContent response from a Code Assist event, using traceId as a fallback responseId.
func unwrapped(event map[string]any) map[string]any {
	inner, ok := event["response"].(map[string]any)
	if !ok {
		return event
	}
	if trace := transport.Text(event["traceId"]); trace != "" && transport.Text(inner["responseId"]) == "" {
		inner = maps.Clone(inner)
		inner["responseId"] = trace
	}
	return inner
}

// assistDetails stores parsed fields from a Google RPC error details array.
type assistDetails struct {
	reason   string
	domain   string
	metadata map[string]any
	retry    time.Duration
	quotas   []string
	link     string
}

// details parses ErrorInfo, RetryInfo, QuotaFailure, and Help entries from a Google error object.
func details(object map[string]any) assistDetails {
	var out assistDetails
	list, _ := object["details"].([]any)
	for _, raw := range list {
		detail, _ := raw.(map[string]any)
		kind := transport.Text(detail["@type"])
		switch {
		case strings.HasSuffix(kind, "google.rpc.ErrorInfo"):
			out.reason = cmp.Or(out.reason, transport.Text(detail["reason"]))
			out.domain = cmp.Or(out.domain, transport.Text(detail["domain"]))
			if metadata, ok := detail["metadata"].(map[string]any); ok && out.metadata == nil {
				out.metadata = metadata
			}
		case strings.HasSuffix(kind, "google.rpc.RetryInfo"):
			if wait, ok := googleDuration(transport.Text(detail["retryDelay"])); ok && out.retry == 0 {
				out.retry = wait
			}
		case strings.HasSuffix(kind, "google.rpc.QuotaFailure"):
			violations, _ := detail["violations"].([]any)
			for _, v := range violations {
				violation, _ := v.(map[string]any)
				if id := transport.Text(violation["quotaId"]); id != "" {
					out.quotas = append(out.quotas, id)
				}
			}
		case strings.HasSuffix(kind, "google.rpc.Help"):
			links, _ := detail["links"].([]any)
			for _, l := range links {
				link, _ := l.(map[string]any)
				if url := transport.Text(link["url"]); url != "" && out.link == "" {
					out.link = url
				}
			}
		}
	}
	return out
}

// googleDuration parses a Google protobuf duration string.
func googleDuration(text string) (time.Duration, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0, false
	}
	if wait, err := time.ParseDuration(text); err == nil && wait >= 0 {
		return wait, true
	}
	if seconds, err := strconv.ParseFloat(strings.TrimSuffix(text, "s"), 64); err == nil && seconds >= 0 {
		return time.Duration(seconds * float64(time.Second)), true
	}
	return 0, false
}

// wait returns the retry delay from RetryInfo, quota reset metadata, or the error message.
func (d assistDetails) wait(message string, now time.Time) time.Duration {
	if d.retry > 0 {
		return d.retry
	}
	for _, key := range []string{"quotaResetDelay", "quota_reset_delay"} {
		if wait, ok := googleDuration(transport.Text(d.metadata[key])); ok && wait > 0 {
			return wait
		}
	}
	for _, key := range []string{"quotaResetTimeStamp", "quota_reset_time_stamp"} {
		if at, err := time.Parse(time.RFC3339, transport.Text(d.metadata[key])); err == nil && at.After(now) {
			return at.Sub(now)
		}
	}
	if m := assistMessageWait.FindStringSubmatch(message); m != nil {
		if wait, ok := googleDuration(m[1]); ok {
			return wait
		}
	}
	return 0
}

// daily reports whether any quota ID represents a daily limit.
func daily(ids []string) bool {
	for _, id := range ids {
		if lower := strings.ToLower(id); strings.Contains(lower, "perday") || strings.Contains(lower, "daily") {
			return true
		}
	}
	return false
}

// assistRefusal classifies a Code Assist error response and attaches actionable guidance.
func assistRefusal(failure *provider.APIError, status int, data []byte) *provider.APIError {
	var payload map[string]any
	_ = json.Unmarshal(data, &payload)
	object, _ := payload["error"].(map[string]any)
	message := strings.TrimSpace(transport.Text(object["message"]))
	state := strings.TrimSpace(transport.Text(object["status"]))
	info := details(object)
	now := time.Now()
	wait := info.wait(message, now)
	if wait > 0 {
		failure.RetryAfter = wait
	}
	text := fmt.Sprintf("HTTP %d: %s", status, strings.ToValidUTF8(string(data), "�"))
	if message != "" {
		text = fmt.Sprintf("HTTP %d: %s, %s", status, cmp.Or(state, "error"), message)
	}
	no, yes := false, true
	lower := strings.ToLower(message)
	switch {
	case info.reason == "TOS_VIOLATION":
		failure.Reason, failure.Hints = provider.ReasonAuthPermanent, provider.Hints{Rotate: true, Fallback: true}
		failure.Kind, failure.Rotate, failure.Retry = failure.Reason.Kind(), &yes, &no
		text += "\n\nGoogle disabled this service for this account due to a Terms of Service violation. Signing in again will not resolve this."
		if appeal := transport.Text(info.metadata["appeal_url"]); appeal != "" {
			text += " Appeals: " + appeal + "."
		}
	case info.reason == "VALIDATION_REQUIRED":
		failure.Reason, failure.Hints = provider.ReasonAuth, provider.Hints{Rotate: true, Fallback: true}
		failure.Kind, failure.Rotate, failure.Retry = failure.Reason.Kind(), &yes, &no
		link := cmp.Or(info.link, transport.Text(info.metadata["validation_link"]), transport.Text(info.metadata["validation_url"]))
		text += "\n\nGoogle requires account verification before using this service."
		if link != "" {
			text += " Open " + link + ", complete verification, then retry."
		}
	case assistCapacity[info.reason] || status == 503 && strings.Contains(lower, "capacity"):
		failure.Reason, failure.Hints = provider.ReasonOverloaded, provider.Hints{Retry: true}
		failure.Kind, failure.Rotate = failure.Reason.Kind(), &no
		text += "\n\nGoogle currently has insufficient capacity for this model across all accounts. Try again shortly or switch models with /model."
	case assistQuota[info.reason] || daily(info.quotas) || wait > assistRateWait:
		failure.Reason, failure.Hints = provider.ReasonBilling, provider.Hints{Rotate: true, Fallback: true}
		failure.Kind = failure.Reason.Kind()
		text += "\n\nThis account's quota for this model is exhausted" + resetText(wait, now) + ". Other models have separate quotas; " +
			"switch with /model."
	case info.reason == "RATE_LIMIT_EXCEEDED" || status == 429 && wait > 0:
		failure.Reason, failure.Hints = provider.ReasonRateLimit, provider.Hints{Retry: true, Rotate: true, Fallback: true}
		failure.Kind = failure.Reason.Kind()
	case status == 429 && (strings.Contains(lower, "exhausted your capacity") || strings.Contains(lower, "quota")):
		failure.Reason, failure.Hints = provider.ReasonBilling, provider.Hints{Rotate: true, Fallback: true}
		failure.Kind = failure.Reason.Kind()
		text += "\n\nThis account's quota for this model is exhausted. Other models have separate quotas; switch with /model."
	case status == 404:
		failure.Reason, failure.Hints = provider.ReasonModelNotFound, provider.Hints{Fallback: true}
		failure.Kind = failure.Reason.Kind()
		text += "\n\nThis account's Google plan does not include this model. Switch models with /model."
	}
	failure.Message = text
	return failure
}

// resetText formats when a quota reset wait ends, or returns empty string if wait <= 0.
func resetText(wait time.Duration, now time.Time) string {
	if wait <= 0 {
		return ""
	}
	if wait < 2*time.Minute {
		return " until it resets in " + strs.About(wait)
	}
	return " until it resets at " + now.Add(wait).Local().Format("15:04 on Jan 2")
}
