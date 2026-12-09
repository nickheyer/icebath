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
	"unicode/utf8"

	langfuseconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// Most items of one map or list a trace keeps, as alpha kept them
const items = 50

// Lines of a file read whose start and end a result shows, the rest counted
const (
	headLines = 25
	tailLines = 15
)

// A numbered line of a file read: its number, a bar and its text
var numberedLine = regexp.MustCompile(`^\s*(\d+)\|(.*)$`)

// Facts of a file read a shortened result keeps beside the lines it shows
var readFacts = []string{"total_lines", "file_size", "truncated", "is_binary", "is_image", "hint", "_warning", "mime_type", "dimensions",
	"similar_files", "error"}

// How the content of one batch leaves this computer: the profile's capture mode and bounds, its own secrets known by their values, and the
// media found, each a reference in what is sent and an upload kept for once the batch went
type capturer struct {
	mode         string
	chars, depth int
	known        []string
	media        bool
	// Profile the batch is of, whose held values masked content never carries, every profile's when none is named
	profile string
	// Trace and observation the values written now are of, as hex, and the field they fill, which an upload names
	trace, span, field string
	uploads            []upload
	seen               map[string]bool
}

// The value made ready to leave: what a session said as the mode says, the rest as it is with the profile's secrets masked
func (c *capturer) value(v any, field string) any {
	c.field = field
	return c.walk(v, 0, false, false)
}

// One value at a depth: said is whether it is what a session said, parse whether text that holds JSON is read as such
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
	// Anything else, such as the steps a subagent tells of, as the JSON it writes as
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

// What a session said, walked, as every mode but full content lets it leave: every text, key and number in it that holds a credential
// masked as redact.Structured masks it, the shape kept, so a secret under any key of a tool's arguments or result, or of a message's
// parts, is masked whole while the safe values beside it stay, a secret a key itself holds is masked in masked content and in metadata
// alike, and what the redaction cannot vouch for leaves as its content-free mark. Done once, at the outermost value a session said,
// inside is whether the value lies within one already. Full content leaves it as walked, the profile's own secrets alone masked
func (c *capturer) vouched(walked any, inside bool) any {
	if inside || c.mode == langfuseconfig.CaptureFull {
		return walked
	}
	return redact.Structured(c.profile, walked)
}

// Text a session said as the mode lets it leave: its size alone, otherwise masked by icebath's redaction of what leaves the computer, or
// with the profile's own secrets alone masked, then cut to size. Text that holds JSON is read as such when asked. A data address of an
// image is its media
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

// Text cut to the most characters a value keeps, saying how many were cut
func (c *capturer) cut(text string) string {
	over := utf8.RuneCountInString(text) - c.chars
	if over <= 0 {
		return text
	}
	return string([]rune(text)[:c.chars]) + fmt.Sprintf("... [truncated %d chars]", over)
}

// A map: a file read shortened to the lines of its start and end, media in the shapes models take written as references, otherwise its keys
// in order, at most fifty, each value walked one level down and each key with the profile's secrets masked, as a session can make a key of
// any text. In masked text a value of a key that names a secret is never sent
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

// Whether a value holds text or a number that a key naming a secret would give away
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

// A list, at most fifty items, each walked one level down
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

// Media in the shapes models and their clients take, written as a reference with its upload kept: a block of a type base64 or media with
// its kind and data, or inline data with its kind. What else the block holds is walked as what a session said. false for a map that holds
// none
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

// Copy of a block of media as a trace shows it: the keys named, which say what the media is or hold it, as they are, and every other key
// walked as what a session said, with the profile's secrets masked in its name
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

// Whether text is a reference to media Langfuse keeps already
func referenced(text string) bool {
	return strings.HasPrefix(text, "@@@langfuseMedia:") && strings.HasSuffix(text, "@@@")
}

// Media as what is sent says it: a reference to it in Langfuse's media, its upload kept for once the batch went. Said by its kind and size
// where the mode keeps content back or the profile sends no media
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

// The kind and bytes of a data address that holds them in base64, false for other text or one that does not decode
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

// The JSON object or list text holds, the text after it kept as a hint or trailing text of it. false for text that holds none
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

// The result of a tool call as a trace shows it: the JSON it holds read as such, a file read shortened to the lines of its start and end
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

// A file read as a trace shows it, as alpha shortened it: the path, offset and limit asked for, the lines returned with the first and last
// of them shown and the rest counted, its facts, and the base64 of an image said by its length. false for a value that is no file read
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
		for line := range strings.SplitSeq(text, "\n") {
			match := numberedLine.FindStringSubmatch(strings.TrimRight(line, "\r"))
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

// Whether a JSON value counts as set: true, a number but zero, text, a list or a map with something in it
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
