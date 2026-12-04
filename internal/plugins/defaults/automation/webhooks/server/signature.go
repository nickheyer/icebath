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

// Headers icebath's own webhooks name their event and delivery by, as the shell hooks post them
const (
	icebathEvent    = "X-Icebath-Event"
	icebathDelivery = "X-Icebath-Delivery"
)

// Webhooks of a profile told already in the log that they took a signature of the body alone, as alpha warns once a route
var weakTold sync.Map

// Checks the event's signature in the scheme the webhook takes, any scheme of the table for none, against its secret and, while a rotation
// overlaps, the one before it: what proved it, or why it was refused, a sentence. A signature of the body alone is taken and logged once a
// webhook, as alpha does, as whoever saw the event can send it again
func verify(profile string, hook *Hook, header http.Header, body []byte) (hooksig.Verdict, error) {
	verdict, err := hooksig.Verify(hooksig.Request{Header: header, Body: body, Now: time.Now()}, hook.Scheme,
		hooksig.Secrets{Current: hook.Secret, Previous: hook.Previous, PreviousUntil: hook.PreviousUntil})
	if err == nil && verdict.Replayable && verdict.Scheme == hooksig.GenericV1 {
		if _, told := weakTold.LoadOrStore(profile+"\x00"+hook.Name, true); !told {
			log.Warn().Str("webhook", hook.Name).Msg("The webhook accepted a body-only signature (" + hooksig.SignatureV1Header + "), " +
				"which allows replays by anyone who saw the event. Have its sender add " + hooksig.TimestampHeader + " and sign with " +
				hooksig.SignatureV2Header + ": HMAC-SHA256 over the timestamp, a full stop and the body.")
		}
	}
	return verdict, err
}

// Id the sender gives the event, so a resent one is known, otherwise a new one
func deliveryID(header http.Header) string {
	for _, name := range []string{"X-GitHub-Delivery", icebathDelivery, "svix-id", "webhook-id", "X-Request-ID"} {
		if id := header.Get(name); id != "" {
			return id
		}
	}
	return strs.Random(16)
}

// The body as JSON, otherwise as a form. false when it is neither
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

// Type of the event: the header GitHub, GitLab or icebath names it in, otherwise the payload's event_type, type or hook_event_name,
// otherwise unknown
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

// Text of a single value, empty for nothing, a list or an object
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

// Headers by name, the last value of each
func headerMap(header http.Header) map[string]any {
	out := map[string]any{}
	for name, values := range header {
		if len(values) > 0 {
			out[name] = values[len(values)-1]
		}
	}
	return out
}
