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

	"github.com/nickheyer/icebath/v2/pkg/hooksig"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
