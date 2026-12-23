package generation

import (
	"maps"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Aspects lists valid image aspect names, defaulting to DefaultAspect.
var Aspects = []string{"landscape", "square", "portrait"}

const DefaultAspect = "landscape"

// VideoAspects and VideoResolutions list default video generation aspect ratios and resolutions.
var (
	VideoAspects     = []string{"16:9", "9:16", "1:1", "4:3", "3:4", "3:2", "2:3", "21:9"}
	VideoResolutions = []string{"480p", "540p", "720p", "768p", "1080p"}
)

const (
	DefaultVideoAspect     = "16:9"
	DefaultVideoResolution = "720p"
)

// Whole converts a numeric or integer-string value to *int, or returns nil.
func Whole(value any) *int {
	var n int
	switch v := value.(type) {
	case float64:
		n = int(v)
	case int:
		n = v
	case int64:
		n = int(v)
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return nil
		}
		n = parsed
	default:
		return nil
	}
	return &n
}

// Aspect normalizes text to a valid image aspect, defaulting to DefaultAspect.
func Aspect(text string) string {
	text = strings.ToLower(strings.TrimSpace(text))
	for _, aspect := range Aspects {
		if text == aspect {
			return aspect
		}
	}
	return DefaultAspect
}

// Result represents the outcome of a generation call.
type Result struct {
	OK bool
	// Media is the local cached file path or remote media URL.
	Media string
	// Copy is the local cache path when Media is a remote URL.
	Copy     string
	Model    string
	Prompt   string
	Aspect   string
	Provider string
	// Modality is the generation mode (e.g., text, image, or reference).
	Modality string
	// Duration is the video length in seconds.
	Duration int
	// Error and Type describe failure details (e.g., auth_required).
	Error string
	Type  string
	// Extra contains provider-specific response fields.
	Extra map[string]any
}

// Call contains common metadata for building a Result.
type Call struct {
	Provider, Model, Prompt, Aspect string
}

// Fail returns an error Result for the call.
func (c Call) Fail(text, kind string) Result {
	if kind == "" {
		kind = "provider_error"
	}
	return Result{Error: text, Type: kind, Provider: c.Provider, Model: c.Model, Prompt: c.Prompt, Aspect: c.Aspect}
}

// Made returns a successful Result, defaulting modality to "text".
func (c Call) Made(media, modality string, extra map[string]any) Result {
	if modality == "" {
		modality = "text"
	}
	return Result{OK: true, Media: media, Provider: c.Provider, Model: c.Model, Prompt: c.Prompt, Aspect: c.Aspect, Modality: modality, Extra: extra}
}

// Envelope formats Result as the tool output map returned to the model.
func (r Result) Envelope(kind Kind) map[string]any {
	out := maps.Clone(r.Extra)
	if out == nil {
		out = map[string]any{}
	}
	field := string(kind)
	out["success"], out["model"], out["prompt"], out["provider"], out["aspect_ratio"] = r.OK, r.Model, r.Prompt, r.Provider, r.Aspect
	if kind == Image && r.Aspect == "" {
		out["aspect_ratio"] = DefaultAspect
	}
	if !r.OK {
		out[field], out["error"], out["error_type"] = nil, r.Error, r.Type
		return out
	}
	out[field], out["modality"] = r.Media, r.Modality
	if r.Copy != "" {
		out["cached_"+field] = r.Copy
	}
	if kind == Video {
		out["duration"] = r.Duration
	}
	return out
}

// Returned is the shape of a successful generation result of field ("image" or "video"), as Result.Envelope writes it.
func Returned(field string) map[string]any {
	text := func(description string) map[string]any {
		return map[string]any{"type": "string", "description": description}
	}
	whole := func(description string) map[string]any {
		return map[string]any{"type": "integer", "description": description}
	}
	properties := map[string]any{
		"success": map[string]any{"type": "boolean", "description": "True when the service made the " + field + "."},
		field:     text("The " + field + " as the service returned it: a file on the server's computer, or an address."),
		"cached_" + field: text("File on the server's computer holding a copy of the " + field + " the service returned as an " +
			"address."),
		"file": tools.SavedFile("File on the server's computer holding the " + field + ", which a client reads in full with " +
			"ToolService.Saved. Absent when the " + field + " is only an address."),
		"mime_type":              text("MIME type of file, read from its first bytes."),
		"bytes":                  whole("Size of file in bytes."),
		"width":                  whole("Width of the " + field + " in pixels, upright, when file says it."),
		"height":                 whole("Height of the " + field + " in pixels, upright, when file says it."),
		"model":                  text("Model the service made it with."),
		"provider":               text("Service that made it."),
		"prompt":                 text("Description it was made from."),
		"aspect_ratio":           text("Shape it was made in."),
		"modality":               text("How it was made: from text, from an image, or from reference images."),
		"host_" + field:          text("Path of file on the server's computer, when the session's sandbox sees it at another path."),
		"agent_visible_" + field: text("Path at which the session's sandbox sees file."),
	}
	if field == "video" {
		properties["duration"] = whole("Length of the video in seconds.")
	}
	return tools.Returned("What a successful "+field+" generation returns.", []string{"success", field, "model", "provider"}, properties)
}

// Token count JSON paths ordered by precedence.
var (
	promptCounts     = [][]string{{"prompt_tokens"}, {"input_tokens"}}
	outputCounts     = [][]string{{"completion_tokens"}, {"output_tokens"}}
	cacheReadCounts  = [][]string{{"prompt_tokens_details", "cached_tokens"}, {"input_tokens_details", "cached_tokens"}, {"cache_read_input_tokens"}}
	cacheWriteCounts = [][]string{{"prompt_tokens_details", "cache_write_tokens"}, {"cache_creation_input_tokens"}}
	reasoningCounts  = [][]string{{"completion_tokens_details", "reasoning_tokens"}, {"output_tokens_details", "reasoning_tokens"}}
)

// Usage extracts non-cached input and output token counts from report.
func Usage(report any) (provider.Usage, bool) {
	fields, _ := report.(map[string]any)
	if len(fields) == 0 {
		return provider.Usage{}, false
	}
	count := func(paths [][]string) int64 {
		for _, path := range paths {
			var value any = fields
			for _, key := range path {
				object, _ := value.(map[string]any)
				value = object[key]
			}
			if n, ok := value.(float64); ok && n != 0 {
				return int64(n)
			}
		}
		return 0
	}
	u := provider.Usage{Output: count(outputCounts), CacheRead: count(cacheReadCounts), CacheWrite: count(cacheWriteCounts), Reasoning: count(reasoningCounts)}
	u.Input = max(count(promptCounts)-u.CacheRead-u.CacheWrite, 0)
	return u, u != provider.Usage{}
}
