package traces

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	langfuseconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// items is the maximum number of elements retained per map or slice.
const items = 50

// Line preview bounds for shortened read_file outputs.
const (
	headLines = 25
	tailLines = 15
)

// numberedLine matches a line-numbered read_file output line, compiled on first use.
var numberedLine = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^\s*(\d+)\|(.*)$`) })

// readFacts lists metadata fields preserved on shortened file-read outputs.
var readFacts = []string{"total_lines", "file_size", "truncated", "is_binary", "is_image", "hint", "_warning", "mime_type", "dimensions",
	"similar_files", "error"}

// capturer prepares trace payloads for export, applying capture limits, secret redaction, and media deduplication.
type capturer struct {
	mode         string
	chars, depth int
	known        []string
	media        bool
	// Profile name used to look up profile-specific secrets to redact.
	profile string
	// Hex trace/span IDs and observation field used for media upload references.
	trace, span, field string
	uploads            []upload
	seen               map[string]bool
}

// value prepares a field value for export under the configured capture mode.
func (c *capturer) value(v any, field string) any {
	c.field = field
	return c.walk(v, 0, false, false)
}

// walk recursively sanitizes and truncates v. The third parameter marks session content, and parse enables JSON string decoding.
func (c *capturer) walk(v any, depth int, said, parse bool) any {
	if depth > c.depth {
		return "<max-depth>"
	}
	switch v := v.(type) {
	case nil, bool:
		return v
	case content:
		return c.vouched(c.walk(v.value, depth, true, parse), said)
	case structured:
		return c.walk(string(v), depth, said, true)
	case toolOutput:
		return c.vouched(c.walk(c.tool(v), depth, true, false), said)
	case *media:
		return c.reference(v.mime, v.data, "bytes")
	case string:
		if !said {
			return c.cut(redact.Known(v, c.known...))
		}
		return c.text(v, depth, parse)
	case []byte:
		if utf8.Valid(v) {
			return c.walk(string(v), depth, said, parse)
		}
		return map[string]any{"omitted": true, "type": "bytes", "length": len(v)}
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, json.Number:
		if said && c.mode == langfuseconfig.CaptureMetadata {
			return map[string]any{"omitted": true, "type": "number"}
		}
		return v
	case map[string]any:
		return c.object(v, depth, said)
	case map[string]string:
		out := make(map[string]any, len(v))
		for key, value := range v {
			out[key] = value
		}
		return c.object(out, depth, said)
	case []any:
		return c.list(v, depth, said)
	case []map[string]any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = item
		}
		return c.list(out, depth, said)
	case []string:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = item
		}
		return c.list(out, depth, said)
	}
	// Marshal unknown struct or slice types (such as subagent steps) to JSON before walking.
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("<%T>", v)
	}
	var decoded any
	read := json.NewDecoder(bytes.NewReader(data))
	read.UseNumber()
	if read.Decode(&decoded) != nil {
		return fmt.Sprintf("<%T>", v)
	}
	return c.walk(decoded, depth, said, parse)
}

// vouched applies structured credential redaction once at the outermost session content boundary (skipped in full capture mode).
func (c *capturer) vouched(walked any, inside bool) any {
	if inside || c.mode == langfuseconfig.CaptureFull {
		return walked
	}
	return redact.Structured(c.profile, walked)
}

// text handles session string content according to capture mode, decoding embedded JSON or data-URI media when applicable.
func (c *capturer) text(text string, depth int, parse bool) any {
	if c.mode == langfuseconfig.CaptureMetadata {
		return map[string]any{"omitted": true, "type": "text", "chars": utf8.RuneCountInString(text)}
	}
	if parse {
		if parsed, ok := decodeJSON(text); ok {
			return c.walk(parsed, depth, true, false)
		}
	}
	if mime, data, ok := dataURI(text); ok {
		return c.reference(mime, data, "base64_data_uri")
	}
	if c.mode == langfuseconfig.CaptureFull {
		return c.cut(redact.Known(text, c.known...))
	}
	return c.cut(redact.Shared(text, c.known...))
}

// cut truncates text to c.chars runes and appends the truncated rune count.
func (c *capturer) cut(text string) string {
	over := utf8.RuneCountInString(text) - c.chars
	if over <= 0 {
		return text
	}
	return string([]rune(text)[:c.chars]) + fmt.Sprintf("... [truncated %d chars]", over)
}

// object sanitizes map keys and values up to items entries, shortening file-read results and extracting embedded media blocks.
func (c *capturer) object(v map[string]any, depth int, said bool) any {
	if said {
		if shortened, ok := shorten(v, "", nil); ok {
			return c.walk(shortened, depth, true, false)
		}
		if found, ok := c.embedded(v, depth); ok {
			return found
		}
	}
	keys := slices.Sorted(maps.Keys(v))
	out := make(map[string]any, min(len(keys), items))
	for i, key := range keys {
		if i >= items {
			out["_truncated_items"] = len(keys) - items
			break
		}
		value, named := v[key], redact.Known(key, c.known...)
		if said && c.mode == langfuseconfig.CaptureSanitized && redact.SecretName(key) && filled(value) {
			out[named] = "[REDACTED]"
			continue
		}
		out[named] = c.walk(value, depth+1, said, false)
	}
	return out
}

// filled reports whether value is non-empty scalar or content data.
func filled(value any) bool {
	switch value := value.(type) {
	case string:
		return value != ""
	case content:
		return filled(value.value)
	case nil, bool, map[string]any, []any:
		return false
	}
	return true
}

// list copies and walks up to items slice elements.
func (c *capturer) list(v []any, depth int, said bool) any {
	out := make([]any, 0, min(len(v), items)+1)
	for i, item := range v {
		if i >= items {
			out = append(out, map[string]any{"_truncated_items": len(v) - items})
			break
		}
		out = append(out, c.walk(item, depth+1, said, false))
	}
	return out
}

// embedded extracts base64, media, or inline_data blocks into Langfuse media references and queued uploads.
func (c *capturer) embedded(v map[string]any, depth int) (any, bool) {
	kind, _ := v["type"].(string)
	data, isText := v["data"].(string)
	for _, shape := range [][2]string{{"base64", "media_type"}, {"media", "mime_type"}} {
		mime, named := v[shape[1]].(string)
		if kind != shape[0] || !named || !isText || referenced(data) {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(strings.NewReplacer("-", "+", "_", "/").Replace(data))
		if err != nil {
			return nil, false
		}
		out := c.aside(v, depth, "type", shape[1], "data")
		out["data"] = c.reference(mime, raw, "base64_data_uri")
		return out, true
	}
	for _, key := range []string{"inline_data", "inlineData"} {
		inline, ok := v[key].(map[string]any)
		if !ok {
			continue
		}
		data, isText := inline["data"].(string)
		mime, _ := inline["mime_type"].(string)
		if mime == "" {
			mime, _ = inline["mimeType"].(string)
		}
		if !isText || mime == "" || referenced(data) {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(strings.NewReplacer("-", "+", "_", "/").Replace(data))
		if err != nil {
			return nil, false
		}
		inner := c.aside(inline, depth+1, "mime_type", "mimeType", "data")
		inner["data"] = c.reference(mime, raw, "base64_data_uri")
		out := c.aside(v, depth, key)
		out[key] = inner
		return out, true
	}
	return nil, false
}

// aside clones a media map while walking non-media fields and masking known secrets in keys.
func (c *capturer) aside(v map[string]any, depth int, kept ...string) map[string]any {
	out := make(map[string]any, len(v))
	for key, value := range v {
		if slices.Contains(kept, key) {
			out[key] = value
			continue
		}
		out[redact.Known(key, c.known...)] = c.walk(value, depth+1, true, false)
	}
	return out
}

// referenced reports whether text is already a Langfuse media reference token.
func referenced(text string) bool {
	return strings.HasPrefix(text, "@@@langfuseMedia:") && strings.HasSuffix(text, "@@@")
}

// reference queues a deduplicated media upload and returns a Langfuse reference token, or metadata when media upload is disabled.
func (c *capturer) reference(mime string, data []byte, source string) any {
	if c.mode == langfuseconfig.CaptureMetadata || !c.media || len(data) == 0 || mime == "" {
		return map[string]any{"omitted": true, "type": "media", "media_type": mime, "bytes": len(data)}
	}
	sum := sha256.Sum256(data)
	hash := base64.StdEncoding.EncodeToString(sum[:])
	id := strings.NewReplacer("+", "-", "/", "_").Replace(hash)[:22]
	if !c.seen[id] {
		if c.seen == nil {
			c.seen = map[string]bool{}
		}
		c.seen[id] = true
		c.uploads = append(c.uploads, upload{ID: id, Mime: mime, Hash: hash, Data: data, Trace: c.trace, Span: c.span, Field: c.field})
	}
	return "@@@langfuseMedia:type=" + mime + "|id=" + id + "|source=" + source + "@@@"
}

// dataURI parses a base64 data URI into its MIME type and decoded bytes.
func dataURI(text string) (string, []byte, bool) {
	rest, ok := strings.CutPrefix(text, "data:")
	if !ok {
		return "", nil, false
	}
	header, data, found := strings.Cut(rest, ",")
	if !found || header == "" || data == "" {
		return "", nil, false
	}
	parts := strings.Split(header, ";")
	if !slices.Contains(parts, "base64") || parts[0] == "" {
		return "", nil, false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.NewReplacer("-", "+", "_", "/").Replace(strings.TrimSpace(data)))
	if err != nil {
		return "", nil, false
	}
	return parts[0], raw, true
}

// decodeJSON parses a JSON object or array prefix and preserves any trailing hint or text.
func decodeJSON(text string) (any, bool) {
	stripped := strings.TrimSpace(text)
	if len(stripped) < 2 || stripped[0] != '{' && stripped[0] != '[' {
		return nil, false
	}
	read := json.NewDecoder(strings.NewReader(stripped))
	read.UseNumber()
	var parsed any
	if read.Decode(&parsed) != nil {
		return nil, false
	}
	trailing := strings.TrimSpace(stripped[read.InputOffset():])
	if trailing == "" {
		return parsed, true
	}
	key := "_trailing_text"
	if strings.HasPrefix(trailing, "[Hint:") {
		key = "_hint"
	}
	if object, ok := parsed.(map[string]any); ok {
		if _, taken := object[key]; taken {
			key = "_trailing_text"
		}
		object[key] = trailing
		return object, true
	}
	return map[string]any{"data": parsed, key: trailing}, true
}

// tool decodes tool result JSON and shortens recognized file-read outputs.
func (c *capturer) tool(out toolOutput) any {
	var value any = out.result
	if parsed, ok := decodeJSON(out.result); ok {
		value = parsed
	}
	if object, ok := value.(map[string]any); ok {
		if shortened, ok := shorten(object, out.name, out.args); ok {
			return shortened
		}
	}
	return value
}

// shorten condenses file-read tool outputs to head/tail line previews, preserving metadata and omitting base64 image payloads.
func shorten(value map[string]any, tool string, args map[string]any) (map[string]any, bool) {
	text, isText := value["content"].(string)
	if !isText || truthy(value["error"]) {
		return nil, false
	}
	for _, key := range []string{"total_lines", "file_size", "is_binary", "is_image"} {
		if _, ok := value[key]; !ok {
			return nil, false
		}
	}
	out := map[string]any{}
	if tool == "read_file" {
		if path, ok := args["path"].(string); ok && path != "" {
			out["path"] = path
		}
		for _, key := range []string{"offset", "limit"} {
			if n, ok := args[key]; ok && n != nil {
				out[key] = n
			}
		}
	}
	var lines []any
	if text != "" {
		numbered := numberedLine()
		for line := range strings.SplitSeq(text, "\n") {
			match := numbered.FindStringSubmatch(strings.TrimRight(line, "\r"))
			if match == nil {
				lines = nil
				break
			}
			n, err := strconv.Atoi(match[1])
			if err != nil {
				lines = nil
				break
			}
			lines = append(lines, map[string]any{"line": n, "text": match[2]})
		}
	}
	switch {
	case len(lines) > 0:
		first, last := lines[0].(map[string]any)["line"], lines[len(lines)-1].(map[string]any)["line"]
		out["returned_lines"] = map[string]any{"start": first, "end": last, "count": len(lines)}
		if len(lines) <= headLines+tailLines {
			out["content_preview"] = map[string]any{"lines": lines}
		} else {
			out["content_preview"] = map[string]any{"head": lines[:headLines], "tail": lines[len(lines)-tailLines:],
				"omitted_line_count": len(lines) - headLines - tailLines}
		}
	case text != "":
		out["content_preview"] = map[string]any{"text": text}
	}
	for _, key := range readFacts {
		if fact, ok := value[key]; ok {
			out[key] = fact
		}
	}
	if encoded, ok := value["base64_content"].(string); ok && encoded != "" {
		out["base64_content"] = map[string]any{"omitted": true, "length": utf8.RuneCountInString(encoded)}
	}
	return out, true
}

// truthy reports whether a decoded JSON value is logically true or non-empty.
func truthy(value any) bool {
	switch value := value.(type) {
	case nil:
		return false
	case bool:
		return value
	case string:
		return value != ""
	case json.Number:
		return value.String() != "0"
	case float64:
		return value != 0
	case []any:
		return len(value) > 0
	case map[string]any:
		return len(value) > 0
	}
	return true
}
