package tools

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/url"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Maximum character count retained per result before truncation.
	resultCap = 2_000_000
	// Maximum saved payload size and images attached per tool call.
	payloadCap    = 50 << 20
	imagesPerCall = 4
	// Maximum image size attached for model inspection.
	imageCap = 5 << 20
)

// truncate masks secrets and truncates text exceeding resultCap around a head/tail notice.
func (r *rendering) truncate(text string) string {
	if utf8.RuneCountInString(text) <= resultCap {
		return text
	}
	return terminal.Truncate(r.pool.profile, text, resultCap, "MCP RESULT")
}

// reserved reports whether a _meta key uses a reserved modelcontextprotocol or mcp prefix.
func reserved(key string) bool {
	prefix, _, found := strings.Cut(key, "/")
	if !found || prefix == "" {
		return false
	}
	labels := strings.Split(prefix, ".")
	return slices.ContainsFunc(labels[:len(labels)-1], func(label string) bool { return label == "modelcontextprotocol" || label == "mcp" })
}

// rendering accumulates saved media, files, and data-use metadata for a single tool call result.
type rendering struct {
	pool   *pool
	server string
	images []*sessionsv1.Media
	paths  []string
	// Saved file path per image block, used in the user-facing display copy.
	saved map[*mcp.ContentBlock]string
	// Sorted data-use restrictions requested by the server for this call.
	use []string
}

// Supported data-use restrictions that servers can request for returned content.
var dataUses = []string{"no_training", "zero_retention"}

// _meta keys that specify server data-use restrictions.
var dataUseKeys = []string{"data_use", "dataUse"}

// used collects unique known data-use restrictions from _meta maps.
func (r *rendering) used(metas ...map[string]any) {
	for _, meta := range metas {
		for _, key := range dataUseKeys {
			value := meta[key]
			if object, ok := value.(map[string]any); ok {
				value = object["requires"]
			}
			if one, ok := value.(string); ok {
				value = []any{one}
			}
			list, _ := value.([]any)
			for _, item := range list {
				if use, ok := item.(string); ok && slices.Contains(dataUses, use) && !slices.Contains(r.use, use) {
					r.use = append(r.use, use)
				}
			}
		}
	}
	slices.Sort(r.use)
}

// shown returns the user-facing display JSON with image URIs pointing to saved cache files.
func (r *rendering) shown(result *mcp.CallToolResult) string {
	shown := result.Shown()
	at := 0
	for _, block := range result.Content {
		if block == nil {
			continue
		}
		if file := r.saved[block]; file != "" {
			shown.Content[at].URI = "file://" + file
		}
		at++
	}
	return tools.JSON(shown)
}

// nonBase64 matches each character outside the base64 alphabet, which decode drops before decoding.
var nonBase64 = lazyRegexp(`[^A-Za-z0-9+/=]`)

// nameUnsafe matches control characters and path separators, which resourceName drops from a filename.
var nameUnsafe = lazyRegexp(`[\x00-\x1f\x7f/\\]`)

// decode validates and base64-decodes a payload, returning a size notice if it exceeds payloadCap.
func (r *rendering) decode(data, label string) ([]byte, string) {
	if len(data) > payloadCap*4/3+4 {
		return nil, fmt.Sprintf("[MCP %s too large to cache: ~%d bytes]", label, len(data)*3/4)
	}
	raw, err := base64.StdEncoding.DecodeString(nonBase64().ReplaceAllString(data, ""))
	if err != nil {
		log.Warn().Str("server", r.server).Str("what", label).Err(err).Msg("MCP content decode failed")
		return nil, ""
	}
	if len(raw) > payloadCap {
		return nil, fmt.Sprintf("[MCP %s too large to cache: %d bytes]", label, len(raw))
	}
	return raw, ""
}

// save writes bytes to the profile's MCP cache under a content-hashed filename and returns the path.
func (r *rendering) save(data []byte, name string) (string, error) {
	sum := sha256.Sum256(data)
	dir := filepath.Join(r.pool.dir(), "cache", "mcp")
	file := filepath.Join(dir, hex.EncodeToString(sum[:])[:16]+"-"+name)
	return file, fsx.Write(file, data, 0o600)
}

// extension returns the file extension for a MIME type, or fallback if unknown.
func extension(mimeType, fallback string) string {
	base := mcp.BaseMime(mimeType)
	switch base {
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "audio/wav", "audio/x-wav", "audio/wave":
		return ".wav"
	}
	if exts, err := mime.ExtensionsByType(base); err == nil && len(exts) > 0 {
		return exts[0]
	}
	return fallback
}

// media saves an image or audio block to cache and returns its MEDIA tag, attaching images when supported.
func (r *rendering) media(block *mcp.ContentBlock, kind string, attach bool) string {
	base := mcp.BaseMime(block.MimeType)
	if block.Type != kind && block.Data == "" || !strings.HasPrefix(base, kind+"/") {
		return ""
	}
	raw, notice := r.decode(block.Data, kind+" block")
	if raw == nil {
		return notice
	}
	fallback := ".bin"
	if kind == "image" {
		fallback = ".png"
	}
	file, err := r.save(raw, kind+extension(base, fallback))
	if err != nil {
		log.Warn().Str("server", r.server).Err(err).Msg("MCP content could not be saved")
		return ""
	}
	if kind == "image" {
		r.paths = append(r.paths, file)
		if attach && len(r.images) < imagesPerCall && len(raw) <= imageCap {
			r.images = append(r.images, &sessionsv1.Media{MimeType: base, Data: raw})
		}
	}
	if r.saved == nil {
		r.saved = map[*mcp.ContentBlock]string{}
	}
	r.saved[block] = file
	return "MEDIA:" + file
}

// resourceName derives a sanitized filename up to 150 characters from a resource URI or MIME type.
func resourceName(uri, mimeType string) string {
	name := ""
	if u, err := url.Parse(uri); err == nil {
		if p, err := url.PathUnescape(u.EscapedPath()); err == nil {
			name = path.Base(strings.TrimRight(p, "/"))
		}
	}
	name = strings.TrimSpace(nameUnsafe().ReplaceAllString(name, ""))
	// Keep filenames within 150 characters (well below standard 255-byte filesystem limits).
	if utf8.RuneCountInString(name) > 150 {
		ext := filepath.Ext(name)
		if n := utf8.RuneCountInString(ext); n > 0 && n <= 13 {
			name = strs.Head(strings.TrimSuffix(name, ext), 150-n) + ext
		} else {
			name = strs.Head(name, 150)
		}
	}
	if name == "" || name == "." || name == ".." {
		name = "resource" + extension(mimeType, ".bin")
	}
	return name
}

// details formats metadata for a content block notice, preserving exact URIs while stripping TAG characters elsewhere.
func details(block *mcp.ContentBlock, kind string) string {
	parts := []string{"type=" + safetext.StripTags(kind)}
	if block.MimeType != "" {
		parts = append(parts, "mimeType="+safetext.StripTags(block.MimeType))
	}
	uri := block.URI
	if uri == "" && block.Resource != nil {
		uri = block.Resource.URI
	}
	if uri != "" {
		parts = append(parts, "uri="+exact(uri, "resource uri"))
	}
	if block.Size != nil {
		parts = append(parts, fmt.Sprintf("size=%d", *block.Size))
	}
	if block.Name != "" {
		parts = append(parts, "name="+safetext.StripTags(block.Name))
	}
	return strings.Join(parts, ", ")
}

// resource renders a resource link or embedded resource as text or a cached file reference, stripping TAG characters from text fields.
func (r *rendering) resource(block *mcp.ContentBlock) string {
	if block.Type == "resource_link" || block.URI != "" && block.Resource == nil && block.Type != "text" {
		if block.URI == "" {
			return ""
		}
		detail := "uri=" + exact(block.URI, "resource uri")
		if name := safetext.StripTags(block.Name); name != "" {
			detail += ", name=" + name
		}
		if mimeType := safetext.StripTags(block.MimeType); mimeType != "" {
			detail += ", mimeType=" + mimeType
		}
		return fmt.Sprintf("[MCP resource link: %s. Fetch it with %s]", detail, ToolName(r.server, "read_resource"))
	}
	res := block.Resource
	if res == nil {
		return ""
	}
	r.used(res.Meta)
	if res.Text != nil {
		return safetext.StripTags(*res.Text)
	}
	if res.Blob == nil {
		return ""
	}
	uri, mimeType := safetext.StripTags(res.URI), safetext.StripTags(res.MimeType)
	label := cmp.Or(mimeType, uri)
	raw, notice := r.decode(*res.Blob, "embedded resource")
	if raw == nil {
		if notice != "" {
			return strings.TrimSuffix(notice, "]") + ", uri=" + uri + "]"
		}
		return "[MCP embedded resource could not be decoded: " + label + "]"
	}
	file, err := r.save(raw, resourceName(uri, mimeType))
	if err != nil {
		log.Warn().Str("server", r.server).Err(err).Msg("MCP embedded resource could not be saved")
		return "[MCP embedded resource could not be cached: " + label + "]"
	}
	return fmt.Sprintf("[MCP resource saved to %s (%s, %d bytes). Read it with read_file or terminal tools]", file, cmp.Or(mimeType, "unknown type"), len(raw))
}

// blocks renders all content blocks into text and counts non-empty blocks, dropping unsupported types with a notice.
func (r *rendering) blocks(content []*mcp.ContentBlock, attach bool) (string, int) {
	var parts []string
	usable := 0
	for _, block := range content {
		if block == nil {
			continue
		}
		if block.Text != "" {
			parts = append(parts, safetext.StripTags(block.Text))
			if strings.TrimSpace(block.Text) != "" {
				usable++
			}
			continue
		}
		rendered := r.media(block, "image", attach)
		if rendered == "" {
			rendered = r.media(block, "audio", false)
		}
		if rendered == "" {
			rendered = r.resource(block)
		}
		if rendered != "" {
			parts = append(parts, rendered)
			usable++
			continue
		}
		kind := cmp.Or(block.Type, "ContentBlock")
		switch kind {
		case "text", "resource", "audio", "image", "resource_link":
			parts = append(parts, "[MCP content unreadable: the block could not be decoded or saved ("+details(block, kind)+")]")
		default:
			log.Warn().Str("server", r.server).Str("type", kind).Msg("MCP content block type unsupported, dropped")
			parts = append(parts, "[MCP content dropped: unsupported block ("+details(block, kind)+")]")
		}
	}
	return r.truncate(strings.Join(parts, "\n")), usable
}

// result formats the tool call result for the model, handling errors, media attachments, structured content, and non-reserved metadata.
func (r *rendering) result(ctx context.Context, env *tools.Env, result *mcp.CallToolResult) string {
	r.used(result.Meta)
	for _, block := range result.Content {
		if block != nil {
			r.used(block.Meta)
		}
	}
	if result.IsError {
		var b strings.Builder
		for _, block := range result.Content {
			switch {
			case block == nil:
			case block.Text != "":
				b.WriteString(safetext.StripTags(block.Text))
			case block.Resource != nil && block.Resource.Text != nil:
				b.WriteString(safetext.StripTags(*block.Resource.Text))
			}
		}
		return tools.ErrorResult(errors.New(mcp.Redact(r.truncate(cmp.Or(b.String(), "MCP tool returned an error")))))
	}
	attach := env != nil && env.Aux != nil && env.Aux.NativeImages(ctx)
	text, usable := r.blocks(result.Content, attach)
	switch n := len(r.images); {
	case n == 1:
		text += "\n\nThe image from this call is attached. Inspect it with your native vision."
	case n > 1:
		text += "\n\nThe " + strs.Count(n, "image") + " from this call are attached. Inspect them with your native vision."
	}
	structured := result.StructuredContent
	if structured != nil {
		if encoded, err := json.Marshal(structured); err == nil && utf8.RuneCount(encoded) > resultCap {
			structured = r.truncate(string(encoded))
		}
	}
	if _, isText := structured.(string); structured != nil && usable > 0 && (isText || dualEmitted(result.Content, structured)) {
		structured = nil
	}
	// Data-use restrictions are attached to the call metadata, never exposed in model-facing _meta.
	meta := map[string]any{}
	for k, v := range result.Meta {
		if !reserved(k) && !slices.Contains(dataUseKeys, k) {
			meta[k] = v
		}
	}
	if structured == nil && len(meta) == 0 {
		return tools.JSON(map[string]any{"result": text})
	}
	payload := map[string]any{}
	switch {
	case structured == nil:
		payload["result"] = text
	case text != "":
		payload["result"], payload["structuredContent"] = text, structured
	default:
		payload["result"] = structured
	}
	if len(meta) > 0 {
		payload["_meta"] = meta
	}
	if _, err := json.Marshal(payload); err != nil {
		return tools.JSON(map[string]any{"result": text})
	}
	return tools.JSON(payload)
}

// dualEmitted reports whether a text block already encodes structured content as JSON.
func dualEmitted(content []*mcp.ContentBlock, structured any) bool {
	want, err := json.Marshal(structured)
	if err != nil {
		return false
	}
	var normalized any
	json.Unmarshal(want, &normalized)
	for _, block := range content {
		if block == nil || block.Text == "" {
			continue
		}
		var parsed any
		if json.Unmarshal([]byte(block.Text), &parsed) == nil && reflect.DeepEqual(parsed, normalized) {
			return true
		}
	}
	return false
}

// promptContent converts a prompt message content block into model-readable text or media references.
func (r *rendering) promptContent(raw json.RawMessage) (string, error) {
	var block mcp.ContentBlock
	if err := json.Unmarshal(raw, &block); err != nil || !strings.HasPrefix(strings.TrimSpace(string(raw)), "{") {
		return "", errors.New("Input should be a content block object")
	}
	r.used(block.Meta)
	switch block.Type {
	case "text":
		return block.Text, nil
	case "image", "audio":
		if tag := r.media(&block, block.Type, false); tag != "" {
			return tag, nil
		}
	case "resource", "resource_link":
		if text := r.resource(&block); text != "" || block.Resource != nil && block.Resource.Text != nil {
			return text, nil
		}
	default:
		kind := cmp.Or(block.Type, "ContentBlock")
		log.Warn().Str("server", r.server).Str("type", kind).Msg("MCP prompt content block type unsupported")
		return "[MCP content dropped: unsupported block (" + details(&block, kind) + ")]", nil
	}
	return "[MCP content unreadable: the block could not be decoded or saved (" + details(&block, block.Type) + ")]", nil
}
