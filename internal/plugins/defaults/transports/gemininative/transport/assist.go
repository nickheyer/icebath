package transport

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// assistLegs caps the number of continuation hops per Code Assist turn.
const assistLegs = 32

// assistRateWait separates short rate limits from exhausted quotas.
const assistRateWait = 5 * time.Minute

// assistQuota reports whether a Google ErrorInfo reason indicates an exhausted quota.
func assistQuota(reason string) bool {
	switch reason {
	case "QUOTA_EXHAUSTED", "QUOTA_ENDPOINT_EXHAUSTED", "QUOTA_PRODUCT_EXHAUSTED", "QUOTA_RECIPE_EXHAUSTED",
		"INSUFFICIENT_G1_CREDITS_BALANCE":
		return true
	}
	return false
}

// assistCapacity reports whether a Google ErrorInfo reason indicates temporary server capacity exhaustion.
func assistCapacity(reason string) bool {
	switch reason {
	case "MODEL_CAPACITY_EXHAUSTED", "MODEL_CAPACITY_EXCEEDED", "PREFILL_QUEUE_OVERLOADED", "TPU_EXECUTE_ERROR",
		"THROTTLED_TASK_LIMIT", "SERVICE_UNAVAILABLE", "RESOURCE_TEMPORARILY_UNAVAILABLE", "INSUFFICIENT_CAPACITY",
		"NO_CAPACITY_AVAILABLE", "MODEL_SATURATED", "SERVER_OVERLOADED", "OVERLOADED", "REQUEST_SHED", "QUEUE_TIMEOUT",
		"UNAVAILABLE":
		return true
	}
	return false
}

// assistSaturationPhrases lists lowercase substrings that say the service itself is short of room: saturation, queue shedding, no
// capacity. Wording about how soon to retry is left out, since a rate limit and a bad request are worded that way too.
var assistSaturationPhrases = []string{
	"is saturated", "model saturated", "server saturated", "saturated, retry",
	"request shed", "load shed", "timed out in queue", "queue timeout", "queue is full", "queue full",
	"overloaded", "high demand", "temporarily unavailable",
	"insufficient capacity", "no capacity", "at capacity", "over capacity", "model capacity",
}

// assistSaturated reports whether lowercase error text describes server capacity exhaustion or queue shedding.
func assistSaturated(lower string) bool {
	for _, phrase := range assistSaturationPhrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// assistMessageWait matches retry durations embedded in Code Assist error messages, compiled on first use.
var assistMessageWait = lazyRegexp(`(?i)\b(?:after|retry\s+in)\s+((?:\d+(?:\.\d+)?(?:h|ms|m|s))+)`)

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

// retryWait returns an explicit server retry delay from RetryInfo or non-quota error text.
func (d assistDetails) retryWait(message string) time.Duration {
	if d.retry > 0 {
		return d.retry
	}
	lower := strings.ToLower(message)
	if strings.Contains(lower, "quota will reset") || strings.Contains(lower, "quota resets") {
		return 0
	}
	if m := assistMessageWait().FindStringSubmatch(message); m != nil {
		if wait, ok := googleDuration(m[1]); ok {
			return wait
		}
	}
	return 0
}

// quotaWait returns the quota window reset delay from ErrorInfo metadata or error text.
func (d assistDetails) quotaWait(message string, now time.Time) time.Duration {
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
	if m := assistMessageWait().FindStringSubmatch(message); m != nil {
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

// assistRefusal classifies a Code Assist error response and attaches actionable guidance. picky says the service is known to turn
// down a request over text in its system prompt.
func assistRefusal(failure *provider.APIError, status int, data []byte, picky bool) *provider.APIError {
	var payload map[string]any
	_ = json.Unmarshal(data, &payload)
	object, _ := payload["error"].(map[string]any)
	message := strings.TrimSpace(transport.Text(object["message"]))
	state := strings.TrimSpace(transport.Text(object["status"]))
	info := details(object)
	if info.reason != "" && failure.Code == "" {
		failure.Code = info.reason
	}
	now := time.Now()
	retryWait := info.retryWait(message)
	quotaWait := info.quotaWait(message, now)
	text := fmt.Sprintf("HTTP %d: %s", status, strings.ToValidUTF8(string(data), "�"))
	if message != "" {
		text = fmt.Sprintf("HTTP %d: %s, %s", status, cmp.Or(state, "error"), message)
	}
	no, yes := false, true
	lower := strings.ToLower(message)
	quotaWindowWait := quotaWait
	if retryWait > quotaWindowWait && (assistQuota(info.reason) || retryWait > assistRateWait) {
		quotaWindowWait = retryWait
	}
	// Treat overload text as capacity saturation only when no account-specific limit is reported (5xx, status 0, or bare 429).
	// A 429 RATE_LIMIT_EXCEEDED rotates accounts with its requested backoff, and 400 errors keep their original reason.
	limitNamed := info.reason == "RATE_LIMIT_EXCEEDED" || assistQuota(info.reason) || len(info.quotas) > 0 || quotaWait > 0 ||
		strings.Contains(lower, "quota") || strings.Contains(lower, "exhausted your capacity") || strings.Contains(lower, "rate limit")
	saturated := assistSaturated(lower) && !limitNamed && (status >= 500 || status == 0 || status == http.StatusTooManyRequests)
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
	case status == http.StatusServiceUnavailable || status == 529 || strings.EqualFold(state, "UNAVAILABLE") ||
		assistCapacity(info.reason) || saturated:
		failure.Reason, failure.Hints = provider.ReasonOverloaded, provider.Hints{Retry: true}
		failure.Kind, failure.Rotate = failure.Reason.Kind(), &no
		if retryWait > 0 && retryWait <= time.Minute {
			failure.RetryAfter = retryWait
		} else {
			failure.RetryAfter = 0
		}
		text += "\n\nGoogle currently has insufficient capacity for this model across all accounts. Try again shortly or switch models with /model."
	case (status == http.StatusTooManyRequests || status == http.StatusPaymentRequired || status == http.StatusForbidden || status == 0) &&
		info.reason != "RATE_LIMIT_EXCEEDED" &&
		(assistQuota(info.reason) || daily(info.quotas) || (retryWait == 0 || retryWait > assistRateWait) && quotaWindowWait > assistRateWait):
		failure.Reason, failure.Hints = provider.ReasonBilling, provider.Hints{Rotate: true, Fallback: true}
		failure.Kind = failure.Reason.Kind()
		if quotaWindowWait > 0 {
			failure.RetryAfter = quotaWindowWait
		}
		text += "\n\nThis account's quota for this model is exhausted" + resetText(quotaWindowWait, now) + ". Other models have separate quotas; " +
			"switch with /model."
	case info.reason == "RATE_LIMIT_EXCEEDED" || status == http.StatusTooManyRequests && cmp.Or(retryWait, quotaWait) > 0:
		failure.Reason, failure.Hints = provider.ReasonRateLimit, provider.Hints{Retry: true, Rotate: true, Fallback: true}
		failure.Kind = failure.Reason.Kind()
		if w := cmp.Or(retryWait, quotaWait); w > 0 {
			failure.RetryAfter = w
		}
	case picky && status == http.StatusTooManyRequests && info.reason == "" && len(info.quotas) == 0 &&
		!strings.Contains(lower, "exhausted your capacity"):
		// A limit names its reason, its quota or when to come back, and the cases above have read all three. A 429 bare of them is
		// how the service turns down a request over text in its system prompt. It answers every account the same way, so none is
		// rotated out or counted as spent, and sending the same request again changes nothing.
		failure.Reason, failure.Hints = provider.ReasonPolicyBlocked, provider.Hints{Fallback: true}
		failure.Kind, failure.Rotate, failure.Retry = failure.Reason.Kind(), &no, &no
		text += "\n\nThis is not a quota. Google answers with this error, naming no limit and no time to retry, when it turns a request " +
			"down over text in its system prompt, such as wording that names another AI agent, whatever quota the account has left. " +
			"Choose the parts of icebath's prompt this provider is sent under System prompt in /providers, and look through custom " +
			"instructions, memory and project instruction files for such wording."
	case status == http.StatusTooManyRequests && (strings.Contains(lower, "exhausted your capacity") || strings.Contains(lower, "quota")):
		failure.Reason, failure.Hints = provider.ReasonBilling, provider.Hints{Rotate: true, Fallback: true}
		failure.Kind = failure.Reason.Kind()
		text += "\n\nThis account's quota for this model is exhausted. Other models have separate quotas; switch with /model."
		if info.reason == "" && len(info.quotas) == 0 && !strings.Contains(lower, "exhausted your capacity") {
			text += "\n\nIf the account still has quota left, Google is refusing the request over text in icebath's system prompt instead. " +
				"Choose the parts it is sent under System prompt in /providers."
		}
	case status == http.StatusNotFound:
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
