package promptcache

import (
	"encoding/json"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// span is a cache entry's guaranteed end, its lifetime and the tier it was written for
type span struct {
	until time.Time
	life  time.Duration
	tier  string
}

// inFlightWindow returns the entry a request going out now writes or reads: from its send, for the tier it asks under the route's rule and
// ceiling, else the window's tier. A request with cache markers declares its tier; an automatic cache must have proven itself on the clock
// first, with a proven or declared window, expired or not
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

// Split returns the rough prompt tokens of a sent request that its cache holds once it is sent and the ones billed as plain input on every
// replay, each picture at the image price: with cache markers, the tools, the system prompt and the messages through the last marked one
// are cached and the messages after it are not; without markers, an automatic cache holds the whole prompt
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

// stablePrefix returns the rough tokens of the part of the prompt every request of the session shares, each picture at the image price:
// the tools, the system prompt, and a system or developer message that leads the messages
func stablePrefix(body map[string]any, image int) int64 {
	items := itemsOf(body)
	if len(items) > 0 && itemKind(items[0]) == "system" {
		return tokens(items[:1], headOf(body), image)
	}
	return tokens(nil, headOf(body), image)
}

// bodyOf decodes the sent body, the request a Code Assist envelope holds, nil for a body that is no JSON object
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

// itemsOf returns the messages or input items of the body
func itemsOf(body map[string]any) []any {
	for _, key := range bodies {
		if items, ok := body[key].([]any); ok {
			return items
		}
	}
	return nil
}

// headOf returns the tools and system prompt of the body, on every wire's spelling
func headOf(body map[string]any) []any {
	var head []any
	for _, part := range heads {
		if value, ok := body[part.key]; ok && value != nil {
			head = append(head, value)
		}
	}
	return head
}

// tokens returns the rough tokens of the items with the head beside them, each picture at the image price
func tokens(items, head []any, image int) int64 {
	return int64(transport.Tokens(map[string]any{"messages": items, "system": head}, image))
}

// carriesMarker reports a cache marker anywhere in the value: a cache_control field or a Converse cachePoint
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
