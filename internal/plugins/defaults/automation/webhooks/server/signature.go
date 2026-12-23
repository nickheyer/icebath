package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/hooksig"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Headers used by internal icebath webhooks for event type and delivery ID.
const (
	icebathEvent    = "X-Icebath-Event"
	icebathDelivery = "X-Icebath-Delivery"
)

// weakTold tracks profile/hook pairs already warned about body-only signatures.
var weakTold sync.Map

// verify checks the request signature against the hook's current and overlapping previous secrets, warning once per hook on body-only v1 signatures.
func verify(profile string, hook *Hook, header http.Header, body []byte) (hooksig.Verdict, error) {
	verdict, err := hooksig.Verify(hooksig.Request{Header: header, Body: body, Now: time.Now()}, hook.Scheme,
		hooksig.Secrets{Current: hook.Secret, Previous: hook.Previous, PreviousUntil: hook.PreviousUntil})
	if err == nil && verdict.Replayable && verdict.Scheme == hooksig.GenericV1 {
		if _, told := weakTold.LoadOrStore(profile+"\x00"+hook.Name, true); !told {
			log.Warn().Str("webhook", hook.Name).Msg("Webhook accepted a body-only signature (" + hooksig.SignatureV1Header + "), " +
				"which is vulnerable to replay attacks. Add " + hooksig.TimestampHeader + " and sign with " +
				hooksig.SignatureV2Header + " (HMAC-SHA256 over timestamp, dot, and body).")
		}
	}
	return verdict, err
}

// refusals counts, per profile and webhook, the refusals journaled in the current minute.
type refusals struct {
	mu   sync.Mutex
	seen map[string]refusalWindow
}

// refusalWindow is the start of a webhook's current minute and the refusals counted in it.
type refusalWindow struct {
	start time.Time
	count int
}

// allow reports whether one more refusal for key may be journaled now, at most limit a minute. Windows of earlier minutes are dropped
// once many keys have accumulated, so the counts stay bounded by the webhooks that saw traffic recently.
func (r *refusals) allow(key string, limit int, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == nil {
		r.seen = map[string]refusalWindow{}
	}
	if len(r.seen) > refusalKeys {
		for stale, window := range r.seen {
			if now.Sub(window.start) >= time.Minute {
				delete(r.seen, stale)
			}
		}
	}
	window := r.seen[key]
	if now.Sub(window.start) >= time.Minute {
		window = refusalWindow{start: now}
	}
	window.count++
	r.seen[key] = window
	return window.count <= max(limit, 1)
}

// refusalKeys is how many webhook refusal windows are kept before windows of earlier minutes are dropped.
const refusalKeys = 256

// deliveryID returns the sender's delivery ID header or generates a random ID.
func deliveryID(header http.Header) string {
	for _, name := range []string{"X-GitHub-Delivery", icebathDelivery, "svix-id", "webhook-id", "X-Request-ID"} {
		if id := header.Get(name); id != "" {
			return id
		}
	}
	return strs.Random(16)
}

// parseBody decodes body as JSON or URL-encoded form data.
func parseBody(body []byte) (any, bool) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var payload any
	if err := decoder.Decode(&payload); err == nil {
		return payload, true
	}
	values, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, false
	}
	form := map[string]any{}
	for key, list := range values {
		if len(list) > 0 && list[len(list)-1] != "" {
			form[key] = list[len(list)-1]
		}
	}
	return form, true
}

// eventType extracts the event name from standard headers or payload fields, defaulting to "unknown".
func eventType(header http.Header, payload any) string {
	for _, name := range []string{"X-GitHub-Event", "X-GitLab-Event", icebathEvent} {
		if value := header.Get(name); value != "" {
			return value
		}
	}
	if object, ok := payload.(map[string]any); ok {
		for _, key := range []string{"event_type", "type", "hook_event_name"} {
			if text := scalar(object[key]); text != "" {
				return text
			}
		}
	}
	return "unknown"
}

// scalar converts a JSON scalar value to a string, returning "" for nil, slices, or objects.
func scalar(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	case bool:
		return strconv.FormatBool(v)
	}
	return ""
}

// headerMap converts HTTP headers to a flat map using the last value per header.
func headerMap(header http.Header) map[string]any {
	out := map[string]any{}
	for name, values := range header {
		if len(values) > 0 {
			out[name] = values[len(values)-1]
		}
	}
	return out
}
