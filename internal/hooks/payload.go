package hooks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	hooksconfig "github.com/nickheyer/icebath/v2/internal/hooks/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// caps bounds a view hooks are handed: how deep it nests, and how long its texts and lists run. A zero field leaves that part unbounded.
type caps struct{ depth, text, items int }

// tried lists the bounds tried in turn when a view runs past the hooks.payload_max_chars limit the user set.
var tried = []caps{{depth: 8, text: 8000, items: 200}, {depth: 8, text: 1000, items: 50}}

// sensitive lists the keys with credential values, which are never passed to a hook, whatever their values look like.
var sensitive = strs.Set("api_key", "authorization", "proxy_authorization", "cookie", "set_cookie")

// Sanitize returns a request or response for hooks: plain JSON data with credentials masked. Every text, every key and every number that
// holds a credential is masked as redact.Structured masks it, the shape of the data kept, before anything is cut, so a token under any key
// is masked whole and never cut into a part no pattern knows. The values of the keys sensitive lists are masked too, whatever they look
// like. Numbers keep every digit they had. The view is complete unless it runs past the hooks.payload_max_chars limit the user set. Then
// tighter bounds are tried in turn, and past those the view is a preview. The data marks each cut: a text ends with the count of cut
// characters, a list or object gets a _truncated_items count, and a preview has _truncated set. A value with no JSON form is handed over
// as its text, masked the same and cut to the limit.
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

// lone returns the text masked as redact.Structured masks a text that is the whole payload, or the content-free mark it gives when it
// cannot vouch for the text.
func lone(cfg *config.Config, text string) string {
	if masked, ok := redact.Structured(cfg.Profile(), text).(string); ok {
		return masked
	}
	return redact.Unverified
}

// limited returns the text whole when no limit is set, otherwise at most limit characters of it.
func limited(text string, limit int) string {
	if limit <= 0 {
		return text
	}
	return strs.Head(text, limit)
}

// bounded returns the value cut to the bounds, with credentials masked.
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

// Whether the key names a credential, such as api_key, authorization or any name ending in _api_key
func secret(key string) bool {
	lowered := strings.ReplaceAll(strings.ToLower(key), "-", "_")
	return sensitive[lowered] || strings.HasSuffix(lowered, "_api_key")
}

// Kind of a JSON value as its preview names it: a number written without a fraction or an exponent is an int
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
