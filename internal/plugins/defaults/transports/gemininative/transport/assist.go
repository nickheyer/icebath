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

// Requests one Code Assist turn may take, its first and the continuations it ends on, as Antigravity's backend serves at most
const assistLegs = 32

// Longest wait of a rate limit that is still one: a longer one is a quota spent until it resets
const assistRateWait = 5 * time.Minute

// Reasons Code Assist gives for a quota spent, which lifts when it resets rather than after a short wait
var assistQuota = map[string]bool{"QUOTA_EXHAUSTED": true, "QUOTA_ENDPOINT_EXHAUSTED": true, "QUOTA_PRODUCT_EXHAUSTED": true,
	"QUOTA_RECIPE_EXHAUSTED": true, "INSUFFICIENT_G1_CREDITS_BALANCE": true}

// Reasons Code Assist gives when Google has no room for the model now, which no account of the user changes
var assistCapacity = map[string]bool{"MODEL_CAPACITY_EXHAUSTED": true, "MODEL_CAPACITY_EXCEEDED": true, "PREFILL_QUEUE_OVERLOADED": true,
	"TPU_EXECUTE_ERROR": true, "THROTTLED_TASK_LIMIT": true}

// Wait a Code Assist message names, such as "Your quota will reset after 3s" or "Please retry in 1m30s"
var assistMessageWait = regexp.MustCompile(`(?i)\b(?:after|retry\s+in)\s+((?:\d+(?:\.\d+)?(?:h|ms|m|s))+)`)

// wrap makes the generateContent request of a turn a Code Assist request: its system instruction as the user's, as the API takes it, no
// service tier, which it has none of, and the envelope of the account's project and the model, which the kind then makes its own
func (c *client) wrap(call *provider.Call, model string, request map[string]any) map[string]any {
	delete(request, "service_tier")
	if system, ok := request["systemInstruction"].(map[string]any); ok {
		system["role"] = "user"
	}
	// Code Assist reads a thinking level as the name of its enum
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

// enveloped returns the envelope with the request one send carries, such as the turn's request with the token of its continuation
func enveloped(envelope, request map[string]any) map[string]any {
	out := maps.Clone(envelope)
	out["request"] = request
	return out
}

// unwrapped returns the generateContent answer a Code Assist event carries, its trace id as the answer's id where it names none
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

// What the details of a Google error say: its ErrorInfo reason and metadata, the wait of its RetryInfo, the quota ids of its QuotaFailure
// and the first link of its Help
type assistDetails struct {
	reason   string
	domain   string
	metadata map[string]any
	retry    time.Duration
	quotas   []string
	link     string
}

// details reads the details of a Google error object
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

// googleDuration reads a duration as Google writes one, such as 3.957s, 539.47ms or 1m30s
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

// wait returns how long until the refused request may go again: the RetryInfo's wait, the reset its quota metadata names, the wait its
// message names, zero when none says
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

// Whether a quota id names a daily quota, spent until the day's reset
func daily(ids []string) bool {
	for _, id := range ids {
		if lower := strings.ToLower(id); strings.Contains(lower, "perday") || strings.Contains(lower, "daily") {
			return true
		}
	}
	return false
}

// assistRefusal reads a refusal of Google's Code Assist API into what icebath does about it: a quota spent sets the model aside on the
// account until it resets, a short rate limit is waited out, Google out of room for the model is tried again later, an account Google asks
// to verify or suspended moves to the next account, each with the words of what to do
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
		text += "\n\nGoogle has turned off this service for the account, saying its terms of service were broken. Signing in again won't " +
			"change that."
		if appeal := transport.Text(info.metadata["appeal_url"]); appeal != "" {
			text += " Google takes appeals at " + appeal + "."
		}
	case info.reason == "VALIDATION_REQUIRED":
		failure.Reason, failure.Hints = provider.ReasonAuth, provider.Hints{Rotate: true, Fallback: true}
		failure.Kind, failure.Rotate, failure.Retry = failure.Reason.Kind(), &yes, &no
		link := cmp.Or(info.link, transport.Text(info.metadata["validation_link"]), transport.Text(info.metadata["validation_url"]))
		text += "\n\nGoogle asks you to verify this account before it serves it."
		if link != "" {
			text += " Open " + link + ", finish there, then send your message again."
		}
	case assistCapacity[info.reason] || status == 503 && strings.Contains(lower, "capacity"):
		failure.Reason, failure.Hints = provider.ReasonOverloaded, provider.Hints{Retry: true}
		failure.Kind, failure.Rotate = failure.Reason.Kind(), &no
		text += "\n\nGoogle has no room for this model right now, which no account of yours changes. Try again in a moment, or pick " +
			"another model with /model."
	case assistQuota[info.reason] || daily(info.quotas) || wait > assistRateWait:
		failure.Reason, failure.Hints = provider.ReasonBilling, provider.Hints{Rotate: true, Fallback: true}
		failure.Kind = failure.Reason.Kind()
		text += "\n\nThis account's quota for the model is used up" + resetText(wait, now) + ". Other models keep their own quota, so " +
			"/model can pick one that has some left."
	case info.reason == "RATE_LIMIT_EXCEEDED" || status == 429 && wait > 0:
		failure.Reason, failure.Hints = provider.ReasonRateLimit, provider.Hints{Retry: true, Rotate: true, Fallback: true}
		failure.Kind = failure.Reason.Kind()
	case status == 429 && (strings.Contains(lower, "exhausted your capacity") || strings.Contains(lower, "quota")):
		failure.Reason, failure.Hints = provider.ReasonBilling, provider.Hints{Rotate: true, Fallback: true}
		failure.Kind = failure.Reason.Kind()
		text += "\n\nThis account's quota for the model is used up. Other models keep their own quota, so /model can pick one that has " +
			"some left."
	case status == 404:
		failure.Reason, failure.Hints = provider.ReasonModelNotFound, provider.Hints{Fallback: true}
		failure.Kind = failure.Reason.Kind()
		text += "\n\nThis account's Google plan doesn't serve the model. Pick another with /model."
	}
	failure.Message = text
	return failure
}

// When a wait from now ends, as words after the sentence it ends, empty when there is none
func resetText(wait time.Duration, now time.Time) string {
	if wait <= 0 {
		return ""
	}
	if wait < 2*time.Minute {
		return " until it resets in " + strs.About(wait)
	}
	return " until it resets at " + now.Add(wait).Local().Format("15:04 on Jan 2")
}
