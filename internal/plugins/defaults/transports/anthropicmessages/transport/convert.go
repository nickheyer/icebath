package transport

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// emptyText replaces blank text blocks rejected by the API.
const emptyText = "(empty)"

var (
	thinkingTypes  = []string{"thinking", "redacted_thinking"}
	cacheableTypes = []string{"text", "tool_use"}
	imageTypes     = []string{"image/jpeg", "image/png", "image/gif", "image/webp"}
)

func kind(b any) string {
	block, _ := b.(map[string]any)
	kind, _ := block["type"].(string)
	return kind
}

func hasKind(blocks []any, kinds []string) bool {
	return slices.ContainsFunc(blocks, func(b any) bool { return slices.Contains(kinds, kind(b)) })
}

// blank reports whether b is a text block with only whitespace.
func blank(b any) bool {
	if kind(b) != "text" {
		return false
	}
	block, _ := b.(map[string]any)
	s, ok := block["text"].(string)
	return !ok || strings.TrimSpace(s) == ""
}

func marker(b any) map[string]any {
	block, _ := b.(map[string]any)
	m, _ := block["cache_control"].(map[string]any)
	return m
}

func textBlock(s string) map[string]any { return map[string]any{"type": "text", "text": s} }

// cited creates a text block preserving any citations.
func cited(s any, citations any) map[string]any {
	block := map[string]any{"type": "text", "text": s}
	if list, ok := citations.([]any); ok && len(list) > 0 {
		block["citations"] = list
	}
	return block
}

// arguments parses JSON tool arguments while preserving number formatting, defaulting to an empty object.
func arguments(raw any) any {
	s, ok := raw.(string)
	if !ok {
		return raw
	}
	var decoded any
	if !transport.Exact([]byte(s), &decoded) {
		return map[string]any{}
	}
	return decoded
}

// badToolID matches each character a tool call ID may not hold, compiled on first use.
var badToolID = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`[^a-zA-Z0-9_-]`) })

// toolID sanitizes a tool call ID to [a-zA-Z0-9_-].
func toolID(id string) string {
	if out := badToolID().ReplaceAllString(id, "_"); out != "" {
		return out
	}
	return "tool_0"
}

func toolUse(id, name string, input any) map[string]any {
	return map[string]any{"type": "tool_use", "id": toolID(id), "name": name, "input": input}
}

func carry(out map[string]any, from any) map[string]any {
	if m := marker(from); m != nil {
		out["cache_control"] = transport.DeepCopy(m)
	}
	return out
}

// inputSchema normalizes a JSON schema by collapsing nullable unions, removing top-level combinators, and ensuring object properties.
func inputSchema(schema any) map[string]any {
	m, ok := stripNullable(transport.DeepCopy(schema)).(map[string]any)
	if !ok || len(m) == 0 {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	banned := false
	for _, k := range []string{"oneOf", "allOf", "anyOf"} {
		if _, has := m[k]; has {
			delete(m, k)
			banned = true
		}
	}
	if _, has := m["type"]; banned && !has {
		m["type"] = "object"
	}
	if m["type"] == "object" {
		if _, ok := m["properties"].(map[string]any); !ok {
			m["properties"] = map[string]any{}
		}
	}
	return m
}

// unionMeta lists schema keys preserved when collapsing nullable unions.
var unionMeta = []string{"title", "description", "default", "examples"}

// stripNullable collapses single-branch nullable anyOf/oneOf unions and preserves union metadata.
func stripNullable(node any) any {
	switch n := node.(type) {
	case []any:
		for i, item := range n {
			n[i] = stripNullable(item)
		}
		return n
	case map[string]any:
		for k, v := range n {
			n[k] = stripNullable(v)
		}
		for _, key := range []string{"anyOf", "oneOf"} {
			branches, ok := n[key].([]any)
			if !ok {
				continue
			}
			kept := slices.DeleteFunc(slices.Clone(branches), func(b any) bool { branch, _ := b.(map[string]any); return branch["type"] == "null" })
			if len(kept) != 1 || len(kept) == len(branches) {
				continue
			}
			replacement, _ := transport.DeepCopy(kept[0]).(map[string]any)
			if replacement == nil {
				replacement = map[string]any{}
			}
			for _, meta := range unionMeta {
				_, ref := replacement["$ref"]
				if value, present := n[meta]; present && replacement[meta] == nil && !(meta == "default" && ref) {
					replacement[meta] = value
				}
			}
			return stripNullable(replacement)
		}
		return n
	}
	return node
}

// convertTools converts OpenAI tool definitions to Anthropic format, deduplicating by name.
func convertTools(tools []map[string]any) []map[string]any {
	var out []map[string]any
	seen := map[string]bool{}
	for _, t := range tools {
		function, _ := t["function"].(map[string]any)
		name := transport.Text(function["name"])
		if name != "" && seen[name] {
			continue
		}
		seen[name] = true
		params := function["parameters"]
		if params == nil {
			params = map[string]any{}
		}
		out = append(out, carry(map[string]any{"name": name, "description": transport.Text(function["description"]), "input_schema": inputSchema(params)}, t))
	}
	return out
}

// unsupportedImage returns the MIME type if u is an unsupported inline image data URL.
func unsupportedImage(u string) string {
	header, _, _ := strings.Cut(strings.ToLower(u), ",")
	rest, ok := strings.CutPrefix(header, "data:image/")
	if !ok {
		return ""
	}
	subtype, _, _ := strings.Cut(rest, ";")
	subtype = strings.TrimSpace(subtype)
	subtype = cmp.Or(subtype, "unknown")
	media := "image/" + subtype
	if subtype == "jpg" {
		media = "image/jpeg"
	}
	if slices.Contains(imageTypes, media) {
		return ""
	}
	return media
}

// rasterize converts an SVG data URL into a PNG data URL via transport.Rasterize.
func rasterize(u string) string {
	header, payload, found := strings.Cut(u, ",")
	if !found {
		return ""
	}
	var raw []byte
	if strings.Contains(strings.ToLower(header), ";base64") {
		decoded, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			return ""
		}
		raw = decoded
	} else {
		unescaped, err := url.PathUnescape(payload)
		if err != nil {
			return ""
		}
		raw = []byte(unescaped)
	}
	drawn, err := transport.Rasterize(context.Background(), raw)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to rasterize SVG image to PNG, omitting image")
		return ""
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(drawn)
}

// imageBlock converts an image URL or data URL into an Anthropic image block or an omission note if unsupported.
func imageBlock(u string) map[string]any {
	u = strings.TrimSpace(u)
	if !strings.HasPrefix(u, "data:") {
		return map[string]any{"type": "image", "source": map[string]any{"type": "url", "url": u}}
	}
	refused := unsupportedImage(u)
	if refused == "image/svg+xml" {
		if png := rasterize(u); png != "" {
			u, refused = png, ""
		}
	}
	if refused != "" {
		return textBlock("[image omitted: " + refused + " is not a supported image format]")
	}
	header, data, _ := strings.Cut(u, ",")
	mime, _, _ := strings.Cut(strings.TrimPrefix(header, "data:"), ";")
	media := "image/jpeg"
	if strings.HasPrefix(strings.TrimSpace(mime), "image/") {
		media = strings.TrimSpace(mime)
	}
	if strings.EqualFold(media, "image/jpg") {
		media = "image/jpeg"
	}
	return map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": media, "data": data}}
}

// convertPart converts an OpenAI content part to an Anthropic content block.
func convertPart(part any) any {
	if part == nil {
		return nil
	}
	p, ok := part.(map[string]any)
	if !ok {
		if s, ok := part.(string); ok {
			return textBlock(s)
		}
		raw, _ := json.Marshal(part)
		return textBlock(string(raw))
	}
	var block map[string]any
	switch kind := transport.Text(p["type"]); kind {
	case "input_text", "text":
		var citations any
		if kind == "text" {
			citations = p["citations"]
		}
		value := p["text"]
		if value == nil {
			value = ""
		}
		block = cited(value, citations)
	case "image_url", "input_image":
		u := transport.Text(p["image_url"])
		if inner, ok := p["image_url"].(map[string]any); ok {
			u = transport.Text(inner["url"])
		}
		block = imageBlock(u)
	default:
		return transport.DeepCopy(p)
	}
	if m := marker(p); m != nil {
		if _, has := block["cache_control"]; !has {
			block["cache_control"] = transport.DeepCopy(m)
		}
	}
	return block
}

func convertContent(content any) any {
	list, ok := content.([]any)
	if !ok {
		return content
	}
	out := make([]any, 0, len(list))
	for _, p := range list {
		if b := convertPart(p); b != nil {
			out = append(out, b)
		}
	}
	return out
}

// resultBlocks extracts text and image blocks from tool result content parts.
func resultBlocks(parts any) []any {
	list, _ := parts.([]any)
	var out []any
	for _, p := range list {
		block, _ := convertPart(p).(map[string]any)
		switch transport.Text(block["type"]) {
		case "text":
			if s := transport.Text(block["text"]); s != "" {
				out = append(out, textBlock(s))
			}
		case "image":
			if source, ok := block["source"].(map[string]any); ok && len(source) > 0 {
				out = append(out, map[string]any{"type": "image", "source": source})
			}
		}
	}
	return out
}

// preservedThinking extracts thinking and redacted_thinking blocks from same-provider assistant messages.
func preservedThinking(message map[string]any) []any {
	details, _ := message["reasoning_details"].([]any)
	if foreign, _ := message["foreign_issuer"].(bool); foreign {
		return nil
	}
	var out []any
	for _, d := range details {
		if detail, ok := d.(map[string]any); ok && slices.Contains(thinkingTypes, strings.ToLower(strings.TrimSpace(transport.Text(detail["type"])))) {
			out = append(out, transport.DeepCopy(detail))
		}
	}
	return out
}

// sanitize filters a stored content block down to fields accepted on input.
func sanitize(b any) map[string]any {
	block, ok := b.(map[string]any)
	if !ok {
		return nil
	}
	switch transport.Text(block["type"]) {
	case "text":
		if blank(block) {
			return nil
		}
		return carry(cited(block["text"], block["citations"]), block)
	case "thinking":
		out := map[string]any{"type": "thinking", "thinking": transport.Text(block["thinking"])}
		if signature := transport.Text(block["signature"]); signature != "" {
			out["signature"] = signature
		}
		return out
	case "redacted_thinking":
		if data := transport.Text(block["data"]); data != "" {
			return map[string]any{"type": "redacted_thinking", "data": data}
		}
	case "tool_use":
		input := block["input"]
		if input == nil {
			input = map[string]any{}
		}
		return carry(toolUse(transport.Text(block["id"]), transport.Text(block["name"]), input), block)
	case "image":
		if source, ok := block["source"].(map[string]any); ok {
			return map[string]any{"type": "image", "source": source}
		}
	}
	return nil
}

// markLast attaches cache_control m to the last cacheable block without an existing marker.
func markLast(blocks []any, m any) {
	cc, ok := m.(map[string]any)
	if !ok || cc == nil {
		return
	}
	for i := len(blocks) - 1; i >= 0; i-- {
		if slices.Contains(cacheableTypes, kind(blocks[i])) {
			block := blocks[i].(map[string]any)
			if _, has := block["cache_control"]; !has {
				block["cache_control"] = transport.DeepCopy(cc)
			}
			return
		}
	}
}

// replayOrdered rebuilds an assistant turn in its original block order using current tool_calls inputs.
func replayOrdered(message map[string]any, ordered []any) []any {
	inputs := map[string]any{}
	calls, _ := message["tool_calls"].([]any)
	for _, c := range calls {
		call, _ := c.(map[string]any)
		function, _ := call["function"].(map[string]any)
		args := function["arguments"]
		if args == nil {
			args = "{}"
		}
		inputs[toolID(transport.Text(call["id"]))] = arguments(args)
	}
	var out []any
	var relocated map[string]any
	droppedBlank := false
	for _, b := range ordered {
		clean := sanitize(b)
		if clean == nil {
			droppedBlank = droppedBlank || kind(b) == "text"
			if m := marker(b); m != nil {
				relocated = m
			}
			continue
		}
		if clean["type"] == "tool_use" {
			input, ok := inputs[transport.Text(clean["id"])]
			if !ok {
				// Skip tool_use blocks removed before persistence so signed thinking stays intact and unredacted inputs are not re-sent.
				continue
			}
			clean["input"] = input
		}
		out = append(out, clean)
	}
	if !hasKind(out, cacheableTypes) && (droppedBlank || relocated != nil) {
		out = append(out, textBlock(emptyText))
	}
	if len(out) == 0 {
		return nil
	}
	markLast(out, relocated)
	markLast(out, message["cache_control"])
	if content, ok := message["content"].([]any); ok {
		for _, part := range content {
			if m := marker(part); m != nil {
				markLast(out, m)
				break
			}
		}
	}
	return out
}

// dropBlank removes blank text blocks and returns the last cache_control marker found on a dropped block.
func dropBlank(blocks []any) ([]any, map[string]any) {
	var kept []any
	var relocated map[string]any
	for _, b := range blocks {
		if blank(b) {
			if m := marker(b); m != nil {
				relocated = m
			}
			continue
		}
		kept = append(kept, b)
	}
	return kept, relocated
}

func convertAssistant(message map[string]any) map[string]any {
	if ordered, ok := message["anthropic_content_blocks"].([]any); ok && len(ordered) > 0 {
		if blocks := replayOrdered(message, ordered); len(blocks) > 0 {
			return map[string]any{"role": "assistant", "content": blocks}
		}
	}
	blocks := preservedThinking(message)
	var relocated map[string]any
	switch content := message["content"].(type) {
	case []any:
		converted, _ := convertContent(content).([]any)
		var kept []any
		kept, relocated = dropBlank(converted)
		blocks = append(blocks, kept...)
	case string:
		if strings.TrimSpace(content) != "" {
			blocks = append(blocks, textBlock(content))
		}
	}
	calls, _ := message["tool_calls"].([]any)
	for _, c := range calls {
		call, _ := c.(map[string]any)
		if len(call) == 0 {
			continue
		}
		function, _ := call["function"].(map[string]any)
		args := function["arguments"]
		if args == nil {
			args = "{}"
		}
		blocks = append(blocks, toolUse(transport.Text(call["id"]), transport.Text(function["name"]), arguments(args)))
	}
	if reasoning, ok := message["reasoning_content"].(string); ok && reasoning != "" && !hasKind(blocks, thinkingTypes) {
		blocks = append([]any{map[string]any{"type": "thinking", "thinking": reasoning}}, blocks...)
	}
	if len(blocks) == 0 {
		blocks = []any{textBlock(emptyText)}
	}
	markLast(blocks, relocated)
	markLast(blocks, message["cache_control"])
	return map[string]any{"role": "assistant", "content": blocks}
}

// resultContent converts tool result content into image/text blocks or plain text, defaulting to "(no output)".
func resultContent(message map[string]any) any {
	if list, ok := message["content"].([]any); ok {
		if converted := resultBlocks(list); hasKind(converted, []string{"image"}) {
			return converted
		}
	}
	var s string
	switch c := message["content"].(type) {
	case string:
		s = c
	case nil:
	case []any:
		var parts []string
		for _, p := range c {
			if part, ok := p.(map[string]any); ok && part["type"] == "text" {
				parts = append(parts, transport.Text(part["text"]))
			}
		}
		s = strings.Join(parts, "\n")
	default:
		raw, _ := json.Marshal(c)
		s = string(raw)
	}
	if s == "" {
		return "(no output)"
	}
	return s
}

// appendResult appends a tool_result block, coalescing consecutive tool results into one user message.
func appendResult(result []map[string]any, message map[string]any) []map[string]any {
	tr := carry(map[string]any{"type": "tool_result", "tool_use_id": toolID(transport.Text(message["tool_call_id"])), "content": resultContent(message)}, message)
	if n := len(result); n > 0 && result[n-1]["role"] == "user" {
		if content, ok := result[n-1]["content"].([]any); ok && len(content) > 0 && kind(content[0]) == "tool_result" {
			result[n-1]["content"] = append(content, tr)
			return result
		}
	}
	return append(result, map[string]any{"role": "user", "content": []any{tr}})
}

func convertUser(content any) map[string]any {
	if list, ok := content.([]any); ok {
		converted, _ := convertContent(list).([]any)
		return map[string]any{"role": "user", "content": fillBlank(converted, "(empty message)")}
	}
	if s, ok := content.(string); !ok || strings.TrimSpace(s) == "" {
		return map[string]any{"role": "user", "content": "(empty message)"}
	}
	return map[string]any{"role": "user", "content": content}
}

func ids(blocks []any, kind, field string) map[string]bool {
	out := map[string]bool{}
	for _, b := range blocks {
		if block, ok := b.(map[string]any); ok && block["type"] == kind {
			out[transport.Text(block[field])] = true
		}
	}
	return out
}

// dropOrphans removes unpaired tool_use and tool_result blocks and marks turns where signed thinking lost a sibling block.
func dropOrphans(result []map[string]any) {
	for i, message := range result {
		content, ok := message["content"].([]any)
		if message["role"] != "assistant" || !ok {
			continue
		}
		uses := ids(content, "tool_use", "id")
		if len(uses) == 0 {
			continue
		}
		answered := map[string]bool{}
		if i+1 < len(result) && result[i+1]["role"] == "user" {
			if next, ok := result[i+1]["content"].([]any); ok {
				answered = ids(next, "tool_result", "tool_use_id")
			}
		}
		var kept []any
		for _, b := range content {
			if kind(b) == "tool_use" && !answered[transport.Text(b.(map[string]any)["id"])] {
				continue
			}
			kept = append(kept, b)
		}
		if len(kept) == len(content) {
			continue
		}
		if hasKind(content, thinkingTypes) {
			message["invalidated"] = true
		}
		if len(kept) == 0 {
			kept = []any{textBlock("(tool call removed)")}
		}
		message["content"] = kept
	}
	surviving := map[string]bool{}
	for _, message := range result {
		if content, ok := message["content"].([]any); ok && message["role"] == "assistant" {
			for id := range ids(content, "tool_use", "id") {
				surviving[id] = true
			}
		}
	}
	for _, message := range result {
		content, ok := message["content"].([]any)
		if message["role"] != "user" || !ok {
			continue
		}
		var kept []any
		for _, b := range content {
			if kind(b) == "tool_result" && !surviving[transport.Text(b.(map[string]any)["tool_use_id"])] {
				continue
			}
			kept = append(kept, b)
		}
		if len(kept) != len(content) {
			if len(kept) == 0 {
				kept = []any{textBlock("(tool result removed)")}
			}
			message["content"] = kept
		}
	}
}

func blocksOf(content any) []any {
	if s, ok := content.(string); ok {
		return []any{textBlock(s)}
	}
	list, _ := content.([]any)
	return slices.Clone(list)
}

// mergeRoles coalesces consecutive same-role messages, stripping thinking from merged assistant turns.
func mergeRoles(result []map[string]any, heads []int) ([]map[string]any, []int) {
	var fixed []map[string]any
	var led []int
	for i, message := range result {
		if len(fixed) == 0 || fixed[len(fixed)-1]["role"] != message["role"] {
			fixed, led = append(fixed, message), append(led, heads[i])
			continue
		}
		last := fixed[len(fixed)-1]
		if message["role"] != "user" {
			if message["invalidated"] == true {
				last["invalidated"] = true
			}
			if list, ok := message["content"].([]any); ok {
				message["content"] = slices.DeleteFunc(slices.Clone(list), func(b any) bool { return slices.Contains(thinkingTypes, kind(b)) })
			}
		}
		last["content"] = append(blocksOf(last["content"]), blocksOf(message["content"])...)
	}
	return fixed, led
}

// validThinking retains valid thinking blocks and demotes voided readable thinking blocks to plain text.
func validThinking(content []any, voided bool) []any {
	var out []any
	for _, b := range content {
		if !slices.Contains(thinkingTypes, kind(b)) {
			out = append(out, b)
			continue
		}
		switch keep, demoted := thinkingFate(b.(map[string]any), voided); {
		case keep:
			out = append(out, b)
		case demoted != "":
			out = append(out, textBlock(demoted))
		}
	}
	return out
}

// thinkingFate decides whether to keep a thinking block as-is or demote its readable text after signature invalidation.
func thinkingFate(block map[string]any, voided bool) (keep bool, demoted string) {
	redacted := block["type"] == "redacted_thinking"
	signed := transport.Text(block["signature"])
	if redacted {
		signed = transport.Text(block["data"])
	}
	thought := transport.Text(block["thinking"])
	switch {
	case !voided && (signed != "" || !redacted && thought != ""):
		return true, ""
	case voided:
		return false, thought
	}
	return false, ""
}

// manageThinking retains, demotes, or strips thinking blocks across assistant turns based on model capabilities and validity.
func manageThinking(result []map[string]any, facts provider.Facts) {
	replays := facts.Sends(fieldReplayedThinking)
	for _, message := range result {
		content, ok := message["content"].([]any)
		if message["role"] != "assistant" || !ok {
			continue
		}
		switch {
		case !replays:
			content = slices.DeleteFunc(slices.Clone(content), func(b any) bool { return slices.Contains(thinkingTypes, kind(b)) })
			if len(content) == 0 {
				content = []any{textBlock("(thinking elided)")}
			}
		default:
			content = validThinking(content, message["invalidated"] == true)
			if len(content) == 0 {
				content = []any{textBlock(emptyText)}
			}
		}
		for _, b := range content {
			if slices.Contains(thinkingTypes, kind(b)) {
				delete(b.(map[string]any), "cache_control")
			}
		}
		message["content"] = content
		delete(message, "invalidated")
	}
}

// sizeProbe limits how many base64 bytes are decoded to inspect an image header.
const sizeProbe = 32 * 1024

// imageData returns the base64 payload of an image block, or empty for URL-based images.
func imageData(b any) string {
	block, _ := b.(map[string]any)
	source, _ := block["source"].(map[string]any)
	return transport.Text(source["data"])
}

// small reports whether a base64-encoded image fits within the multi-image dimension threshold.
func small(data string) bool {
	payload := strings.TrimSpace(data)
	if rest, ok := strings.CutPrefix(payload, "data:"); ok {
		header, encoded, found := strings.Cut(rest, ",")
		if !found || !strings.Contains(strings.ToLower(header), ";base64") {
			return false
		}
		payload = strings.TrimSpace(encoded)
	}
	raw, _ := base64.StdEncoding.DecodeString(payload[:min(len(payload), sizeProbe)])
	return contexts.SmallImage(raw)
}

// evictScreenshots replaces images in the oldest tool results with placeholders when image count or bytes exceed limits.
func evictScreenshots(result []map[string]any) {
	type carrier struct {
		block map[string]any
		data  []string
	}
	var reserved []string
	for _, message := range result {
		content, _ := message["content"].([]any)
		for _, b := range content {
			if kind(b) == "image" {
				reserved = append(reserved, imageData(b))
			}
		}
	}
	var carriers []carrier
	for mi := len(result) - 1; mi >= 0; mi-- {
		content, _ := result[mi]["content"].([]any)
		for bi := len(content) - 1; bi >= 0; bi-- {
			block, ok := content[bi].(map[string]any)
			inner, _ := block["content"].([]any)
			if !ok || block["type"] != "tool_result" || !hasKind(inner, []string{"image"}) {
				continue
			}
			c := carrier{block: block}
			for _, b := range inner {
				if kind(b) == "image" {
					c.data = append(c.data, imageData(b))
				}
			}
			carriers = append(carriers, c)
		}
	}
	if len(carriers) == 0 {
		return
	}
	allSmall := !slices.ContainsFunc(reserved, func(d string) bool { return !small(d) })
	blocks, sizes := make([]int, len(carriers)), make([]int, len(carriers))
	for i, c := range carriers {
		blocks[i] = len(c.data)
		for _, d := range c.data {
			sizes[i] += len(d)
			allSmall = allSmall && small(d)
		}
	}
	reservedBytes := 0
	for _, d := range reserved {
		reservedBytes += len(d)
	}
	retire := contexts.RetireCount(blocks, len(reserved), sizes, reservedBytes, allSmall)
	for _, c := range carriers[len(carriers)-retire:] {
		inner, _ := c.block["content"].([]any)
		replaced := make([]any, 0, len(inner))
		for _, b := range inner {
			if kind(b) == "image" {
				replaced = append(replaced, textBlock("[screenshot removed to save context]"))
			} else {
				replaced = append(replaced, b)
			}
		}
		c.block["content"] = replaced
	}
}

// fillBlank removes blank text blocks, preserves any cache marker, and inserts standIn if no blocks remain.
func fillBlank(blocks []any, standIn string) []any {
	kept, relocated := dropBlank(blocks)
	if len(kept) == 0 {
		kept = []any{textBlock(standIn)}
	}
	markLast(kept, relocated)
	return kept
}

// scrubBlank removes remaining blank text blocks from all messages and tool results.
func scrubBlank(result []map[string]any) {
	for _, message := range result {
		content, ok := message["content"].([]any)
		if !ok || len(content) == 0 {
			continue
		}
		standIn := "(empty message)"
		if message["role"] == "assistant" {
			standIn = emptyText
		}
		fixed := fillBlank(content, standIn)
		message["content"] = fixed
		for _, b := range fixed {
			block, ok := b.(map[string]any)
			if inner, isList := block["content"].([]any); ok && block["type"] == "tool_result" && isList && len(inner) > 0 {
				block["content"] = fillBlank(inner, "(no output)")
			}
		}
	}
}

// convertSystem converts system content to a string or to content blocks when cache_control markers are present.
func convertSystem(content any) any {
	list, ok := content.([]any)
	if !ok {
		return content
	}
	if !slices.ContainsFunc(list, func(p any) bool { return marker(p) != nil }) {
		var texts []string
		for _, p := range list {
			if kind(p) == "text" {
				texts = append(texts, transport.Text(p.(map[string]any)["text"]))
			}
		}
		return strings.Join(texts, "\n")
	}
	out := make([]any, 0, len(list))
	for _, p := range list {
		part, ok := p.(map[string]any)
		if !ok {
			continue
		}
		if _, isText := part["text"].(string); isText && blank(part) {
			part = transport.DeepCopy(part).(map[string]any)
			part["text"] = emptyText
		}
		out = append(out, part)
	}
	return out
}

// convert transforms OpenAI-shaped messages into Anthropic system and message payloads.
func convert(messages []map[string]any, facts provider.Facts) (any, []map[string]any) {
	system, result, _ := shaped(messages, nil)
	manageThinking(result, facts)
	evictScreenshots(result)
	scrubBlank(result)
	return system, result
}

// shaped converts messages into Anthropic turns before thinking management, tracking source message indices in heads.
func shaped(messages []map[string]any, rows []int) (any, []map[string]any, []int) {
	var system any
	var result []map[string]any
	var heads []int
	for i, m := range messages {
		head := -1
		if i < len(rows) {
			head = rows[i]
		}
		switch transport.Text(m["role"]) {
		case "system":
			system = convertSystem(m["content"])
		case "assistant":
			result, heads = append(result, convertAssistant(m)), append(heads, head)
		case "tool":
			if result = appendResult(result, m); len(result) > len(heads) {
				heads = append(heads, -1)
			}
		default:
			result, heads = append(result, convertUser(m["content"])), append(heads, -1)
		}
	}
	dropOrphans(result)
	result, heads = mergeRoles(result, heads)
	if len(result) > 0 && result[0]["role"] != "user" {
		result = append([]map[string]any{{"role": "user", "content": []any{textBlock(emptyText)}}}, result...)
		heads = append([]int{-1}, heads...)
	}
	return system, result, heads
}
