// Package shaping reads refusals from OpenAI's images API and from the services that copy it, saves each refusal's lessons for the model,
// and shapes the next request with them. It also turns a chat provider's model listing into image and video picker rows, and saves
// returned pictures under the type that their bytes show.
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
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
)

// Unstated is the reference count that a service's ImageTakes and VideoTakes report while no listing and no refusal has stated how many
// pictures the model accepts: it takes reference pictures, and the first refusal that states a limit teaches it.
const Unstated = generation.Uncapped

// Edits is the Refused key that marks a model with refused edit requests.
const Edits = "edits"

// ImageBytes is the Extra key for the picture size limit in bytes that a refusal stated for the model.
const ImageBytes = "image_bytes"

// codeLine matches the error that generation.OpenAI returns for a failed status.
var codeLine = regexp.MustCompile(`(?s)^Error code (\d{3}): (.*)$`)

// Refused returns a failed OpenAI-style images request's refusal and the refused request field. It is false when the failure does not
// refuse the request's shape, such as a broken connection, a rate limit or a service failure.
func Refused(err error, sent map[string]any) (listing.Refusal, string, bool) {
	if err == nil {
		return listing.Refusal{}, "", false
	}
	if failed, ok := errors.AsType[*generation.APIError](err); ok {
		return Read(failed.Status, failed.Body, sent)
	}
	m := codeLine.FindStringSubmatch(strings.TrimSpace(err.Error()))
	if m == nil {
		return listing.Refusal{}, "", false
	}
	status, _ := strconv.Atoi(m[1])
	return Read(status, m[2], sent)
}

// Read returns the refusal in a status and body, and the refused request field. It is false when the status does not refuse the request's
// shape.
func Read(status int, body string, sent map[string]any) (listing.Refusal, string, bool) {
	if !Shaping(status) {
		return listing.Refusal{}, "", false
	}
	refusal := listing.Read(status, body)
	return refusal, Field(refusal, sent), true
}

// Shaping reports whether a failed status refuses the request's shape, so that what the refusal says can be learned.
func Shaping(status int) bool {
	switch status {
	case 400, 404, 413, 415, 422:
		return true
	}
	return false
}

// Field returns the refusal's request field: the field that the refusal gives, otherwise the sent field with a quoted value in the
// message, otherwise the sent field that the message mentions. It is empty when the refusal does not mention a sent field.
func Field(refusal listing.Refusal, sent map[string]any) string {
	if field := Base(refusal.Field); field != "" {
		return field
	}
	// The model is matched last because a refusal for another field often quotes the request's model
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

// Base returns the request field that a refusal's path names: its last part that is not a list index, without brackets.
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

// counted lists the words a refusal writes after a limit on how many pictures a request carries.
var counted = []string{"image", "images", "file", "files", "element", "elements", "item", "items", "reference", "references", "picture",
	"pictures", "input", "inputs"}

// Teach saves a refusal's lessons about the model's requests, so that they shape the next request, and reports whether a lesson is new.
// A new lesson makes the request worth sending again. The caller handles a refused model.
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

// listOf returns the model's list that stores a request field's accepted values. It is nil when the field does not have a list.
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

// Apply changes a request body the way the model's refusals said: a refused field is sent with the value the refusal accepted, or left
// out when it listed none. The model and the prompt are never changed.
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

// numeric reports whether a request field's value is a number.
func numeric(value any) bool {
	switch value.(type) {
	case int, int64, float64:
		return true
	}
	return false
}

// Prompt returns the prompt cut to the model's character limit, and whether it was cut.
func Prompt(model generation.Model, prompt string) (string, bool) {
	if model.Prompt <= 0 || len([]rune(prompt)) <= model.Prompt {
		return prompt, false
	}
	return string([]rune(prompt)[:model.Prompt]), true
}

// LargestImage returns the largest picture in bytes that a refusal stated for the model, 0 when none did.
func LargestImage(cfg *config.Config, service, model string) int64 {
	have, _ := generation.Learned(cfg, service, model).Extra[ImageBytes].(float64)
	return int64(have)
}

// References returns the model's picture count for its takes: the number that a listing or a refusal stated, otherwise Unstated.
func References(model generation.Model) int {
	if model.References > 0 {
		return model.References
	}
	return Unstated
}

// Worked records the model's successful request for the kind: the kind that it makes, and the job's duration, which the pickers show
// for its speed.
func Worked(cfg *config.Config, service, model string, kind generation.Kind, took time.Duration) {
	if model == "" {
		return
	}
	if generation.Learned(cfg, service, model).Kind != kind {
		generation.Learn(cfg, service, model, func(l *generation.Model) { l.Kind = kind })
	}
	generation.Timed(cfg, service, model, took)
}

// Rows returns the models in a chat provider's listing for the route, each with the facts that the listing and the models.dev registry
// state. Without a listing they are the registry's models for the route's kind.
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

// Model returns a picker row with a model's facts: its output kind, inputs, price and rank. The kind is empty while the model's output
// is unstated.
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

// Price returns a token price for a picker. It is empty when the price is unknown.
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

// Offered returns the picker rows for the kind: rows stated to make the kind first, then rows with an unstated output, which the
// service's refusal validates. Rows with a refused model are left out.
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

// Fits returns the test for a default model: a listing, the registry or a past job states that it makes the kind, and the service did
// not refuse it.
func Fits(cfg *config.Config, service string, kind generation.Kind) func(generation.Model) bool {
	return func(row generation.Model) bool {
		learned := generation.Learned(cfg, service, row.ID)
		if _, refused := learned.Refused["model"]; refused {
			return false
		}
		return row.Kind == kind || learned.Kind == kind
	}
}

// Takes reports whether the row's model accepts the input, such as image: a source states it, or no source states its inputs.
func Takes(row generation.Model, input string) bool {
	return len(row.Inputs) == 0 || slices.Contains(row.Inputs, input)
}

// Find returns the row with the id, as its own id or as a listed alias.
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

// Options returns listed or learned values for one request field, for a free text setting to offer.
func Options(values []string) []config.Option {
	out := make([]config.Option, 0, len(values))
	for _, value := range values {
		out = append(out, config.Option{Value: value, Title: value})
	}
	return out
}

// Fill reads a generator's facts from one listing item in any shape: the listed aspect ratios, resolutions, sizes, qualities and lengths,
// the prompt and reference limits, and deprecation. Every key is matched by the words in its name, and the full item is saved in Extra.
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

// first returns the list that is already set, otherwise the new one.
func first(set, found []string) []string {
	if len(set) > 0 {
		return set
	}
	return found
}

// isFalse reports whether a JSON value says no: false, zero or an empty text.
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

// numbers returns the whole numbers of a JSON list.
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

// Picture keeps a picture that an images API returned: base64 decoded and saved under the type its bytes show, a URL downloaded, the URL
// itself when the download fails. The failure is the call's when the reply carried neither or the data is not a picture.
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
		failure := call.Fail(label+" returned data that is not a picture.", "invalid_response")
		return "", &failure
	}
	path, err := job.Save(generation.Image, data, prefix, Extension(kind))
	if err != nil {
		failure := call.Fail(fmt.Sprintf("Could not save image to cache: %v", err), "io_error")
		return "", &failure
	}
	return path, nil
}

// Extension returns a picture media type's file extension.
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
