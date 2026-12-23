// Package shaping parses API error responses to learn per-model parameter constraints, builds picker rows from provider listings, and saves decoded images.
package shaping

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/speech/listing"
)

// Unstated is reported for reference counts when no listing or learned constraint specifies a limit.
const Unstated = generation.Uncapped

// Edits is the Refused key marking a model that rejects image edits.
const Edits = "edits"

// ImageBytes is the Extra key storing the maximum input image size in bytes learned from API errors.
const ImageBytes = "image_bytes"

// codeLine matches HTTP error prefixes returned by generation.OpenAI.
var codeLine = lazyRegexp(`(?s)^Error code (\d{3}): (.*)$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Refused parses an OpenAI-style API error into a listing.Refusal and field name, returning false for non-shaping errors.
func Refused(err error, sent map[string]any) (listing.Refusal, string, bool) {
	if err == nil {
		return listing.Refusal{}, "", false
	}
	if failed, ok := errors.AsType[*generation.APIError](err); ok {
		return Read(failed.Status, failed.Body, sent)
	}
	m := codeLine().FindStringSubmatch(strings.TrimSpace(err.Error()))
	if m == nil {
		return listing.Refusal{}, "", false
	}
	status, _ := strconv.Atoi(m[1])
	return Read(status, m[2], sent)
}

// Read parses an HTTP status and response body into a listing.Refusal and field name.
func Read(status int, body string, sent map[string]any) (listing.Refusal, string, bool) {
	if !Shaping(status) {
		return listing.Refusal{}, "", false
	}
	refusal := listing.Read(status, body)
	return refusal, Field(refusal, sent), true
}

// Shaping reports whether an HTTP status indicates a rejectable parameter or payload constraint.
func Shaping(status int) bool {
	switch status {
	case 400, 404, 413, 415, 422:
		return true
	}
	return false
}

// Field identifies the rejected request field from the refusal path, quoted values, or field name mentions.
func Field(refusal listing.Refusal, sent map[string]any) string {
	if field := Base(refusal.Field); field != "" {
		return field
	}
	// Match model last since errors for other fields often quote the model name.
	keys := slices.Sorted(maps.Keys(sent))
	if at := slices.Index(keys, "model"); at >= 0 {
		keys = append(slices.Delete(keys, at, at+1), "model")
	}
	for _, key := range keys {
		value, ok := sent[key].(string)
		if key == "prompt" || !ok || strings.TrimSpace(value) == "" {
			continue
		}
		for _, quote := range []string{"'", "\"", "`"} {
			if strings.Contains(refusal.Message, quote+value+quote) {
				return key
			}
		}
	}
	for _, key := range keys {
		if refusal.Names(key) {
			return key
		}
	}
	return ""
}

// Base extracts the leaf field name from a dotted or slashed error path, skipping array indices.
func Base(path string) string {
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '.' || r == '/' })
	for i := len(parts) - 1; i >= 0; i-- {
		part := parts[i]
		if at := strings.IndexByte(part, '['); at >= 0 {
			part = part[:at]
		}
		if part = strings.TrimSpace(part); part != "" {
			if _, err := strconv.Atoi(part); err != nil {
				return part
			}
		}
	}
	return ""
}

// counted lists unit nouns used in error messages for image or item count limits.
var counted = []string{"image", "images", "file", "files", "element", "elements", "item", "items", "reference", "references", "picture",
	"pictures", "input", "inputs"}

// Teach persists a constraint learned from refusal for field, returning true if new metadata was recorded.
func Teach(cfg *config.Config, service, model string, sent map[string]any, refusal listing.Refusal, field string) bool {
	if !Shaping(refusal.Status) || field == "model" {
		return false
	}
	learned := generation.Learned(cfg, service, model)
	learn := func(change func(*generation.Model)) bool {
		generation.Learn(cfg, service, model, change)
		return true
	}
	if size, ok := refusal.Bytes(); ok && size > 0 {
		if have, _ := learned.Extra[ImageBytes].(float64); int64(have) == size {
			return false
		}
		return learn(func(l *generation.Model) {
			if l.Extra == nil {
				l.Extra = map[string]any{}
			}
			l.Extra[ImageBytes] = float64(size)
		})
	}
	_, isList := sent[field].([]any)
	if (isList || field == "" || slices.Contains(counted, strings.ToLower(field))) && refusal.Ceiling >= 1 && slices.Contains(counted, refusal.Unit) {
		if most := int(refusal.Ceiling); most != learned.References {
			return learn(func(l *generation.Model) { l.References = most })
		}
		return false
	}
	switch field {
	case "":
		return false
	case "prompt":
		most, ok := refusal.Characters()
		if tokens, isTokens := refusal.Tokens(); isTokens {
			most, ok = tokens*4, true
		}
		if !ok || most == learned.Prompt {
			return false
		}
		return learn(func(l *generation.Model) { l.Prompt = most })
	case "duration", "seconds", "length":
		if seconds, ok := refusal.Seconds(); ok && int(seconds) != learned.MaxDuration {
			return learn(func(l *generation.Model) { l.MaxDuration = int(seconds) })
		}
		var durations []int
		for _, value := range refusal.Accepted {
			if n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(value), "s")); err == nil {
				durations = append(durations, n)
			}
		}
		if len(durations) > 0 && !slices.Equal(durations, learned.Durations) {
			return learn(func(l *generation.Model) { l.Durations = durations })
		}
	}
	if list := listOf(field); list != nil && len(refusal.Accepted) > 0 {
		if slices.Equal(*list(&learned), refusal.Accepted) {
			return false
		}
		return learn(func(l *generation.Model) { *list(l) = slices.Clone(refusal.Accepted) })
	}
	if _, wasSent := sent[field]; !wasSent {
		return false
	}
	remedy := ""
	switch {
	case len(refusal.Accepted) > 0:
		remedy = generation.Nearest(fmt.Sprint(sent[field]), refusal.Accepted)
	case refusal.Ceiling > 0 && numeric(sent[field]):
		remedy = strconv.FormatFloat(refusal.Ceiling, 'f', -1, 64)
	}
	if have, done := learned.Refused[field]; done && have == remedy {
		return false
	}
	generation.Refuse(cfg, service, model, field, remedy)
	return true
}

// listOf returns a pointer accessor to the slice storing accepted values for field, or nil.
func listOf(field string) func(*generation.Model) *[]string {
	switch strings.ToLower(field) {
	case "size", "sizes":
		return func(m *generation.Model) *[]string { return &m.Sizes }
	case "quality", "qualities":
		return func(m *generation.Model) *[]string { return &m.Qualities }
	case "aspect_ratio", "aspect", "aspect_ratios", "ratio":
		return func(m *generation.Model) *[]string { return &m.Aspects }
	case "resolution", "resolutions":
		return func(m *generation.Model) *[]string { return &m.Resolutions }
	}
	return nil
}

// Apply updates body using learned field fixes, substituting accepted values or removing unsupported fields.
func Apply(model generation.Model, body map[string]any) {
	for field, remedy := range model.Refused {
		if field == "model" || field == "prompt" {
			continue
		}
		if _, ok := body[field]; !ok {
			continue
		}
		if remedy == "" {
			delete(body, field)
			continue
		}
		if number, err := strconv.ParseFloat(remedy, 64); err == nil && numeric(body[field]) {
			if number == float64(int(number)) {
				body[field] = int(number)
			} else {
				body[field] = number
			}
			continue
		}
		body[field] = remedy
	}
}

// numeric reports whether value is an int, int64, or float64.
func numeric(value any) bool {
	switch value.(type) {
	case int, int64, float64:
		return true
	}
	return false
}

// Prompt truncates prompt to model.Prompt runes if set, returning whether truncation occurred.
func Prompt(model generation.Model, prompt string) (string, bool) {
	if model.Prompt <= 0 || len([]rune(prompt)) <= model.Prompt {
		return prompt, false
	}
	return string([]rune(prompt)[:model.Prompt]), true
}

// LargestImage returns the learned maximum input image size in bytes for model, or 0 if unknown.
func LargestImage(cfg *config.Config, service, model string) int64 {
	have, _ := generation.Learned(cfg, service, model).Extra[ImageBytes].(float64)
	return int64(have)
}

// References returns the model's reference image limit, or Unstated if unknown.
func References(model generation.Model) int {
	if model.References > 0 {
		return model.References
	}
	return Unstated
}

// Worked records a model's supported output kind and latency after a successful generation.
func Worked(cfg *config.Config, service, model string, kind generation.Kind, took time.Duration) {
	if model == "" {
		return
	}
	if generation.Learned(cfg, service, model).Kind != kind {
		generation.Learn(cfg, service, model, func(l *generation.Model) { l.Kind = kind })
	}
	generation.Timed(cfg, service, model, took)
}

// Rows converts a provider's model listing (or models.dev fallback) into generation.Model rows.
func Rows(ctx context.Context, m *models.Models, cfg *config.Config, route provider.Route) ([]generation.Model, error) {
	if m == nil {
		return nil, errors.New("no model listing is available")
	}
	listed, ok := m.Listing(ctx, cfg, route, false)
	registered := m.Registered(cfg, route, !models.IsOffline(ctx))
	if !ok {
		if len(registered) == 0 {
			return nil, errors.New("the model list could not be read")
		}
		listed = registered
	}
	stated := make(map[string]provider.Facts, len(registered))
	for _, row := range registered {
		stated[row.ID] = row
	}
	out := make([]generation.Model, 0, len(listed))
	for _, row := range listed {
		facts := row.Clone()
		if dev, ok := stated[row.ID]; ok {
			facts.Fill(dev)
		} else if dev, ok := stated[row.Canonical]; ok && row.Canonical != "" {
			facts.Fill(dev)
		}
		out = append(out, Model(facts))
	}
	return out, nil
}

// Model converts provider.Facts into a generation.Model row.
func Model(facts provider.Facts) generation.Model {
	m := generation.Model{ID: facts.ID, Title: facts.Title, Inputs: slices.Clone(facts.Inputs), Default: facts.Default,
		Deprecated: facts.Deprecated || facts.Hidden, Price: Price(facts.Price)}
	switch {
	case strings.EqualFold(facts.Kind, string(generation.Image)) || slices.Contains(facts.Outputs, "image"):
		m.Kind = generation.Image
	case strings.EqualFold(facts.Kind, string(generation.Video)) || slices.Contains(facts.Outputs, "video"):
		m.Kind = generation.Video
	case facts.Kind != "":
		m.Kind = generation.Kind(strings.ToLower(facts.Kind))
	case len(facts.Outputs) > 0:
		m.Kind = generation.Kind(strings.Join(facts.Outputs, "+"))
	}
	if len(facts.Extra) > 0 || len(facts.Outputs) > 0 {
		m.Extra = maps.Clone(facts.Extra)
		if m.Extra == nil {
			m.Extra = map[string]any{}
		}
		if len(facts.Outputs) > 0 {
			m.Extra["outputs"] = slices.Clone(facts.Outputs)
		}
	}
	return m
}

// Price formats token or per-request pricing for display, returning empty if unavailable.
func Price(price *provider.Price) string {
	if price == nil {
		return ""
	}
	var parts []string
	if price.Input != "" {
		parts = append(parts, "input $"+price.Input)
	}
	if price.Output != "" {
		parts = append(parts, "output $"+price.Output)
	}
	text := ""
	if len(parts) > 0 {
		text = strings.Join(parts, " and ") + " per million tokens"
	}
	if price.Request != "" {
		text = strings.TrimPrefix(text+", $"+price.Request+" a request", ", ")
	}
	if text == "" {
		return ""
	}
	return strings.ToUpper(text[:1]) + text[1:]
}

// Offered filters and orders model rows for kind, excluding rejected models and placing confirmed matches first.
func Offered(cfg *config.Config, service string, rows []generation.Model, kind generation.Kind) []generation.Model {
	var stated, unstated []generation.Model
	for _, row := range rows {
		learned := generation.Learned(cfg, service, row.ID)
		if _, refused := learned.Refused["model"]; refused {
			continue
		}
		switch {
		case row.Kind == kind || learned.Kind == kind:
			stated = append(stated, row)
		case row.Kind == "":
			unstated = append(unstated, row)
		}
	}
	return append(stated, unstated...)
}

// Fits returns a predicate matching non-rejected models known to produce kind.
func Fits(cfg *config.Config, service string, kind generation.Kind) func(generation.Model) bool {
	return func(row generation.Model) bool {
		learned := generation.Learned(cfg, service, row.ID)
		if _, refused := learned.Refused["model"]; refused {
			return false
		}
		return row.Kind == kind || learned.Kind == kind
	}
}

// Takes reports whether row accepts input, or has no declared input restrictions.
func Takes(row generation.Model, input string) bool {
	return len(row.Inputs) == 0 || slices.Contains(row.Inputs, input)
}

// Find looks up a model row by ID or listed alias.
func Find(rows []generation.Model, id string) (generation.Model, bool) {
	if row, ok := generation.FindModel(rows, id); ok {
		return row, true
	}
	for _, row := range rows {
		aliases, _ := row.Extra["aliases"].([]any)
		for _, alias := range aliases {
			if text, ok := alias.(string); ok && strings.EqualFold(strings.TrimSpace(text), id) {
				return row, true
			}
		}
		if texts, ok := row.Extra["aliases"].([]string); ok && slices.ContainsFunc(texts, func(alias string) bool { return strings.EqualFold(alias, id) }) {
			return row, true
		}
	}
	return generation.Model{}, false
}

// Options converts string values into config.Option items.
func Options(values []string) []config.Option {
	out := make([]config.Option, 0, len(values))
	for _, value := range values {
		out = append(out, config.Option{Value: value, Title: value})
	}
	return out
}

// Fill extracts generation capabilities, limits, and deprecation status from a raw listing item into m.
func Fill(item map[string]any, m *generation.Model) {
	if m.Extra == nil {
		m.Extra = map[string]any{}
	}
	for key, value := range item {
		m.Extra[key] = value
	}
	for _, key := range slices.Sorted(maps.Keys(item)) {
		value := item[key]
		name := strings.ToLower(key)
		texts := listing.Texts(value)
		number, isNumber := value.(float64)
		switch {
		case strings.Contains(name, "aspect") && len(texts) > 0:
			m.Aspects = first(m.Aspects, texts)
		case strings.Contains(name, "resolution") && len(texts) > 0:
			m.Resolutions = first(m.Resolutions, texts)
		case strings.Contains(name, "quality") || strings.Contains(name, "qualities"):
			if len(texts) > 0 {
				m.Qualities = first(m.Qualities, texts)
			}
		case (name == "sizes" || name == "size" || strings.HasPrefix(name, "supported_size")) && len(texts) > 0:
			m.Sizes = first(m.Sizes, texts)
		case strings.Contains(name, "duration"):
			switch {
			case isNumber && strings.Contains(name, "min"):
				m.MinDuration = cmp.Or(m.MinDuration, int(number))
			case isNumber && strings.Contains(name, "max"):
				m.MaxDuration = cmp.Or(m.MaxDuration, int(number))
			case len(numbers(value)) > 0 && len(m.Durations) == 0:
				m.Durations = numbers(value)
			}
		case strings.Contains(name, "prompt") && isNumber && (strings.Contains(name, "max") || strings.Contains(name, "length")):
			m.Prompt = cmp.Or(m.Prompt, int(number))
		case isNumber && strings.Contains(name, "max") && (strings.Contains(name, "reference") || strings.Contains(name, "input_image")):
			m.References = cmp.Or(m.References, int(number))
		case name == "deprecated" || name == "deprecation":
			m.Deprecated = m.Deprecated || (value != nil && !isFalse(value))
		}
	}
	if len(m.Durations) > 0 {
		m.MinDuration = cmp.Or(m.MinDuration, slices.Min(m.Durations))
		m.MaxDuration = cmp.Or(m.MaxDuration, slices.Max(m.Durations))
	}
}

// first returns set if non-empty, otherwise found.
func first(set, found []string) []string {
	if len(set) > 0 {
		return set
	}
	return found
}

// isFalse reports whether a JSON value represents false, zero, or blank text.
func isFalse(value any) bool {
	switch v := value.(type) {
	case bool:
		return !v
	case float64:
		return v == 0
	case string:
		return strings.TrimSpace(v) == ""
	}
	return false
}

// numbers parses integer values from a JSON slice of numbers or second-suffixed strings.
func numbers(value any) []int {
	list, _ := value.([]any)
	var out []int
	for _, item := range list {
		switch v := item.(type) {
		case float64:
			out = append(out, int(v))
		case string:
			if n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(v), "s")); err == nil {
				out = append(out, n)
			}
		}
	}
	return out
}

// Picture saves a base64-encoded image or downloads an image URL to the job cache.
func Picture(ctx context.Context, job *generation.Job, call generation.Call, b64, address, prefix, label, origin string) (string, *generation.Result) {
	if b64 == "" {
		return job.Picture(ctx, call, "", address, prefix, label, origin)
	}
	data, err := generation.Base64(b64)
	if err != nil {
		failure := call.Fail(fmt.Sprintf("Could not save image to cache: %v", err), "io_error")
		return "", &failure
	}
	kind := generation.Sniff(data)
	if kind == "" {
		failure := call.Fail(label+" returned invalid image data.", "invalid_response")
		return "", &failure
	}
	path, err := job.Save(generation.Image, data, prefix, Extension(kind))
	if err != nil {
		failure := call.Fail(fmt.Sprintf("Could not save image to cache: %v", err), "io_error")
		return "", &failure
	}
	return path, nil
}

// Extension maps an image MIME type to a file extension.
func Extension(kind string) string {
	_, sub, _ := strings.Cut(strings.ToLower(kind), "/")
	switch sub {
	case "jpeg":
		return "jpg"
	case "svg+xml":
		return "svg"
	case "":
		return "png"
	}
	return sub
}
