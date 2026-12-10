package promptcache

import (
	"encoding/json"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// span represents an active or in-flight cache entry's deadline, TTL, and tier.
type span struct {
	until time.Time
	life  time.Duration
	tier  string
}

// inFlightWindow computes the cache span for an outgoing request, requiring a cache marker or a proven/declared prior window.
func inFlightWindow(w *Window, sent *provider.Sent, ceiling string, now time.Time) (span, bool) {
	proven := w != nil && (w.Confidence == Proven || w.Confidence == Declared)
	if !proven && sent.Attempt.Marker == "" {
		return span{}, false
	}
	tier := RequestTier(sent, ceiling, 1)
	if tier == "" && w != nil {
		tier = w.Tier
	}
	life, ok := Tiers[tier]
	if !ok || life <= 0 {
		return span{}, false
	}
	at := sent.At
	if at.IsZero() {
		at = now
	}
	return span{until: at.Add(life), life: life, tier: tier}, true
}

// Split estimates cached and uncached prompt tokens in sent using image as the per-image token weight, splitting at the last cache marker.
func Split(sent *provider.Sent, image int) (int64, int64) {
	return split(bodyOf(sent), image)
}

func split(body map[string]any, image int) (int64, int64) {
	items, head := itemsOf(body), headOf(body)
	last := -1
	for i, item := range items {
		if carriesMarker(item) {
			last = i
		}
	}
	if last < 0 && !carriesMarker(head) {
		return tokens(items, head, image), 0
	}
	return tokens(items[:last+1], head, image), tokens(items[last+1:], nil, image)
}

// stablePrefix estimates token count for the shared request prefix (tools, system prompt, and leading system/developer message).
func stablePrefix(body map[string]any, image int) int64 {
	items := itemsOf(body)
	if len(items) > 0 && itemKind(items[0]) == "system" {
		return tokens(items[:1], headOf(body), image)
	}
	return tokens(nil, headOf(body), image)
}

// bodyOf decodes the JSON request body from sent, unwrapping Gemini native envelopes, or returns nil.
func bodyOf(sent *provider.Sent) map[string]any {
	if sent == nil {
		return nil
	}
	var body map[string]any
	if json.Unmarshal(sent.Body, &body) != nil {
		return nil
	}
	if inner, ok := body["request"].(map[string]any); ok && sent.Mode == provider.ModeGeminiNative {
		return inner
	}
	return body
}

// itemsOf extracts the message or input item slice from body.
func itemsOf(body map[string]any) []any {
	for _, key := range bodies {
		if items, ok := body[key].([]any); ok {
			return items
		}
	}
	return nil
}

// headOf extracts tool definitions and system instructions from body across provider field names.
func headOf(body map[string]any) []any {
	var head []any
	for _, part := range heads {
		if value, ok := body[part.key]; ok && value != nil {
			head = append(head, value)
		}
	}
	return head
}

// tokens estimates the token count for items and head using image as the per-image token cost.
func tokens(items, head []any, image int) int64 {
	return int64(transport.Tokens(map[string]any{"messages": items, "system": head}, image))
}

// carriesMarker reports whether value contains a cache_control or cachePoint field.
func carriesMarker(value any) bool {
	switch value := value.(type) {
	case map[string]any:
		if _, ok := value["cache_control"]; ok {
			return true
		}
		if _, ok := value["cachePoint"]; ok {
			return true
		}
		for _, inner := range value {
			if carriesMarker(inner) {
				return true
			}
		}
	case []any:
		for _, inner := range value {
			if carriesMarker(inner) {
				return true
			}
		}
	}
	return false
}
