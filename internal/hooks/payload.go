package hooks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	hooksconfig "github.com/lotekrelay/icebath/v2/internal/hooks/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// caps bounds nesting depth, string length, and container item counts for sanitized payloads. Zero means unbounded.
type caps struct{ depth, text, items int }

// tried lists progressively tighter bounds applied when a payload exceeds hooks.payload_max_chars.
var tried = []caps{{depth: 8, text: 8000, items: 200}, {depth: 8, text: 1000, items: 50}}

// sensitive lists header and field keys always redacted before passing to hooks.
var sensitive = []string{"api_key", "authorization", "proxy_authorization", "cookie", "set_cookie"}

// Sanitize converts value into a JSON-compatible structure with secrets masked and bounded by hooks.payload_max_chars.
// Secrets are redacted before truncation so tokens are never split, and oversized payloads fall back to a truncated preview.
func Sanitize(cfg *config.Config, value any) any {
	limit := cfg.GetInt(hooksconfig.PayloadMaxChars)
	data, err := json.Marshal(value)
	if err != nil {
		return limited(lone(cfg, fmt.Sprint(value)), limit)
	}
	read := json.NewDecoder(bytes.NewReader(data))
	read.UseNumber()
	var plain any
	if read.Decode(&plain) != nil {
		return limited(lone(cfg, string(data)), limit)
	}
	plain = redact.Structured(cfg.Profile(), plain)
	masked := bounded(plain, 0, caps{})
	if limit <= 0 {
		return masked
	}
	encoded := ""
	for _, c := range append([]caps{{}}, tried...) {
		view := masked
		if c != (caps{}) {
			view = bounded(plain, 0, c)
		}
		text, err := json.Marshal(view)
		if err != nil {
			return limited(fmt.Sprint(view), limit)
		}
		if encoded = string(text); utf8.RuneCountInString(encoded) <= limit {
			return view
		}
	}
	return map[string]any{"_truncated": true, "original_type": kindOf(plain), "preview": strs.Head(encoded, limit)}
}

// lone redacts a standalone fallback string or returns redact.Unverified if redaction cannot verify it.
func lone(cfg *config.Config, text string) string {
	if masked, ok := redact.Structured(cfg.Profile(), text).(string); ok {
		return masked
	}
	return redact.Unverified
}

// limited truncates text to limit runes when limit is positive.
func limited(text string, limit int) string {
	if limit <= 0 {
		return text
	}
	return strs.Head(text, limit)
}

// bounded recursively applies caps and sensitive-key redaction to value.
func bounded(value any, depth int, c caps) any {
	if c.depth > 0 && depth > c.depth {
		return fmt.Sprintf("<%s depth limit>", kindOf(value))
	}
	switch v := value.(type) {
	case string:
		if dropped := utf8.RuneCountInString(v) - c.text; c.text > 0 && dropped > 0 {
			return strs.Head(v, c.text) + fmt.Sprintf("...[truncated %d chars]", dropped)
		}
		return v
	case map[string]any:
		out := map[string]any{}
		for i, key := range slices.Sorted(maps.Keys(v)) {
			if c.items > 0 && i >= c.items {
				out["_truncated_items"] = len(v) - c.items
				break
			}
			if secret(key) {
				out[key] = "<redacted>"
				continue
			}
			out[key] = bounded(v[key], depth+1, c)
		}
		return out
	case []any:
		kept := v
		if c.items > 0 {
			kept = v[:min(len(v), c.items)]
		}
		out := make([]any, 0, len(kept)+1)
		for _, item := range kept {
			out = append(out, bounded(item, depth+1, c))
		}
		if len(kept) < len(v) {
			out = append(out, map[string]any{"_truncated_items": len(v) - len(kept)})
		}
		return out
	}
	return value
}

// secret reports whether key is a sensitive credential field.
func secret(key string) bool {
	lowered := strings.ReplaceAll(strings.ToLower(key), "-", "_")
	return slices.Contains(sensitive, lowered) || strings.HasSuffix(lowered, "_api_key")
}

// kindOf returns the Python-style type label used in truncated payload previews.
func kindOf(value any) string {
	switch value := value.(type) {
	case map[string]any:
		return "dict"
	case []any:
		return "list"
	case string:
		return "str"
	case json.Number:
		if strings.ContainsAny(value.String(), ".eE") {
			return "float"
		}
		return "int"
	case float64:
		return "float"
	case bool:
		return "bool"
	case nil:
		return "NoneType"
	}
	return fmt.Sprintf("%T", value)
}
