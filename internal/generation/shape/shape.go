// Package shape adapts media generation requests to model-published JSON schemas without model-specific hardcoding.
package shape

import (
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/generation"
	toolschema "github.com/nickheyer/icebath/v2/internal/tools/schema"
)

// Uncapped indicates a list property without an explicit maxItems limit.
const Uncapped = generation.Uncapped

// Resolved inlines schema references from document and merges top-level allOf schemas into a single object.
func Resolved(input, document map[string]any) map[string]any {
	if len(input) == 0 {
		return nil
	}
	root := maps.Clone(input)
	for _, key := range []string{"components", "$defs", "definitions"} {
		if part, ok := document[key]; ok {
			if _, own := root[key]; !own {
				root[key] = part
			}
		}
	}
	out := toolschema.Inlined(root)
	delete(out, "components")
	return merged(out)
}

// merged flattens a top-level allOf into properties and required fields.
func merged(s map[string]any) map[string]any {
	parts, ok := s["allOf"].([]any)
	if !ok {
		return s
	}
	out := maps.Clone(s)
	delete(out, "allOf")
	properties, _ := out["properties"].(map[string]any)
	properties = maps.Clone(properties)
	if properties == nil {
		properties = map[string]any{}
	}
	required := texts(out["required"])
	for _, raw := range parts {
		part, _ := raw.(map[string]any)
		part = merged(part)
		if own, ok := part["properties"].(map[string]any); ok {
			for name, property := range own {
				if _, set := properties[name]; !set {
					properties[name] = property
				}
			}
		}
		for _, name := range texts(part["required"]) {
			if !slices.Contains(required, name) {
				required = append(required, name)
			}
		}
	}
	out["type"], out["properties"] = "object", properties
	if len(required) > 0 {
		list := make([]any, len(required))
		for i, name := range required {
			list[i] = name
		}
		out["required"] = list
	}
	return out
}

// Input represents a parsed model input schema with ordered properties and requirements.
type Input struct {
	schema     map[string]any
	properties map[string]map[string]any
	names      []string
	required   []string
	// Property groups from top-level anyOf/oneOf required constraints.
	alternatives [][]string
}

// Read parses a schema map into an Input; nil or empty schemas are treated as unknown.
func Read(s map[string]any) Input {
	in := Input{schema: s, properties: map[string]map[string]any{}}
	properties, _ := s["properties"].(map[string]any)
	for name, raw := range properties {
		if property, ok := raw.(map[string]any); ok {
			in.properties[name] = property
		}
	}
	for key, value := range s {
		if strings.HasPrefix(key, "x-") && strings.HasSuffix(key, "order-properties") {
			for _, name := range texts(value) {
				if _, ok := in.properties[name]; ok && !slices.Contains(in.names, name) {
					in.names = append(in.names, name)
				}
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(in.properties)) {
		if !slices.Contains(in.names, name) {
			in.names = append(in.names, name)
		}
	}
	in.required = texts(s["required"])
	for _, key := range []string{"anyOf", "oneOf"} {
		list, _ := s[key].([]any)
		for _, raw := range list {
			branch, _ := raw.(map[string]any)
			if names := texts(branch["required"]); len(names) > 0 {
				in.alternatives = append(in.alternatives, names)
			}
		}
	}
	return in
}

// Known reports whether the schema states any property.
func (in Input) Known() bool { return len(in.properties) > 0 }

// Schema returns the input's source schema.
func (in Input) Schema() map[string]any { return in.schema }

// Has reports whether the schema states the property.
func (in Input) Has(name string) bool {
	_, ok := in.properties[name]
	return ok
}

// Property returns the property's schema, nil when the schema does not state it.
func (in Input) Property(name string) map[string]any { return in.properties[name] }

// Names returns the property names in the schema's order.
func (in Input) Names() []string { return in.names }

// Requires reports whether the schema requires the property in every request.
func (in Input) Requires(name string) bool { return slices.Contains(in.required, name) }

// Patterns matching standard request field roles across media generation schemas.
var (
	sourceName    = regexp.MustCompile(`^(start_|input_|init_|source_|first_)?image(_url)?s?$`)
	referenceName = regexp.MustCompile(`(?i)(refer|style|character|subject).*image|image.*(refer|style)`)
	videoName     = regexp.MustCompile(`^(start_|input_|source_)?video(_url)?$`)
	factorName    = regexp.MustCompile(`(?i)scal\w*_factor|^scale$|^upscale(_by)?$|scale_by`)
	mediaWord     = regexp.MustCompile(`(?i)video|audio|mask|element`)
)

// first returns the first property in the schema's order that fits.
func (in Input) first(fits func(name string, property map[string]any) bool) string {
	for _, name := range in.names {
		if fits(name, in.properties[name]) {
			return name
		}
	}
	return ""
}

// Prompt returns the prompt property. It is empty when the schema has no prompt property.
func (in Input) Prompt() string {
	return in.first(func(name string, p map[string]any) bool { return name == "prompt" && takes(p, "string") })
}

// Source returns the property name for source images (string or array), or "".
func (in Input) Source() string {
	return in.first(func(name string, p map[string]any) bool {
		return sourceName.MatchString(name) && (takes(p, "string") || takes(p, "array"))
	})
}

// References returns the array property name for reference images, or "".
func (in Input) References() string {
	return in.first(func(name string, p map[string]any) bool {
		return referenceName.MatchString(name) && !mediaWord.MatchString(name) && name != in.Source() && takes(p, "array")
	})
}

// Video returns the property name for a video input URL, or "".
func (in Input) Video() string {
	return in.first(func(name string, p map[string]any) bool { return videoName.MatchString(name) && takes(p, "string") })
}

// Aspect returns the property name for aspect ratio.
func (in Input) Aspect() string {
	return in.first(func(name string, p map[string]any) bool {
		return strings.Contains(name, "aspect") && takes(p, "string")
	})
}

// Resolution returns the property name for output resolution.
func (in Input) Resolution() string {
	return in.first(func(name string, p map[string]any) bool { return name == "resolution" && takes(p, "string") })
}

// Duration returns the property name for video duration in seconds.
func (in Input) Duration() string {
	if in.Has("duration") {
		return "duration"
	}
	return in.first(func(name string, p map[string]any) bool {
		return strings.Contains(name, "duration") && !strings.Contains(name, "frame") && !strings.HasSuffix(name, "_ms")
	})
}

// Audio returns the boolean property name for audio generation.
func (in Input) Audio() string {
	return in.first(func(name string, p map[string]any) bool {
		return strings.Contains(name, "audio") && takes(p, "boolean")
	})
}

// Negative returns the property name for negative prompts.
func (in Input) Negative() string {
	return in.first(func(name string, p map[string]any) bool {
		return strings.Contains(name, "negative") && takes(p, "string")
	})
}

// Seed returns the property name for random seeds.
func (in Input) Seed() string {
	return in.first(func(name string, p map[string]any) bool { return name == "seed" })
}

// Size returns the property name for image dimensions or size presets.
func (in Input) Size() string {
	return in.first(func(name string, p map[string]any) bool { return name == "image_size" || name == "size" })
}

// Factor returns the numeric property name for upscale factor.
func (in Input) Factor() string {
	return in.first(func(name string, p map[string]any) bool { return factorName.MatchString(name) && takes(p, "number") })
}

// Upscales reports whether the schema supports upscaling for kind.
func (in Input) Upscales(kind generation.Kind) bool {
	if kind == generation.Video {
		return in.Video() != "" && in.Fits(Ask{Video: "-"})
	}
	return in.Factor() != "" && in.Source() != ""
}

// Cap returns the maximum total input images accepted, 0 if none, or Uncapped if unbounded.
func (in Input) Cap() int {
	total := 0
	for _, name := range []string{in.Source(), in.References()} {
		if name == "" {
			continue
		}
		property := in.properties[name]
		if !takes(property, "array") {
			total++
			continue
		}
		most, ok := maxItems(property)
		if !ok {
			return Uncapped
		}
		total += most
	}
	return total
}

// ReferenceCap returns the reference array maxItems limit, 0 if absent, or Uncapped if unbounded.
func (in Input) ReferenceCap() int {
	name := in.References()
	if name == "" {
		return 0
	}
	if most, ok := maxItems(in.properties[name]); ok {
		return most
	}
	return Uncapped
}

// Edits reports whether the schema accepts input images.
func (in Input) Edits() bool { return in.Source() != "" || in.References() != "" }

// Style reports whether the schema accepts only style reference images without a source image.
func (in Input) Style() bool { return in.Source() == "" && in.References() != "" }

// Values returns enum/const values for name as strings in schema order.
func (in Input) Values(name string) []string {
	var out []string
	for _, value := range enumOf(in.properties[name]) {
		if text := Text(value); text != "" && !slices.Contains(out, text) {
			out = append(out, text)
		}
	}
	return out
}

// Seconds returns enumerated video durations and min/max bounds in seconds (0 means unspecified).
func (in Input) Seconds() (listed []int, least, most int) {
	name := in.Duration()
	if name == "" {
		return nil, 0, 0
	}
	property := in.properties[name]
	for _, value := range enumOf(property) {
		if n, ok := Number(value); ok && n > 0 && !slices.Contains(listed, int(n)) {
			listed = append(listed, int(n))
		}
	}
	if len(listed) > 0 {
		slices.Sort(listed)
		return listed, listed[0], listed[len(listed)-1]
	}
	lo, hi, hasLo, hasHi := bounds(property)
	if hasLo {
		least = int(math.Ceil(lo))
	}
	if hasHi {
		most = int(math.Floor(hi))
	}
	return nil, least, most
}

// Factors returns supported integer upscale factors (default first), bounded by most if positive.
func (in Input) Factors(most int) []int {
	name := in.Factor()
	if name == "" {
		return nil
	}
	property := in.properties[name]
	var out []int
	for _, value := range enumOf(property) {
		if n, ok := Number(value); ok && n >= 2 && n == math.Trunc(n) && !slices.Contains(out, int(n)) {
			out = append(out, int(n))
		}
	}
	if len(out) == 0 {
		lo, hi, hasLo, hasHi := bounds(property)
		from, to := 2, 8
		if hasLo {
			from = max(from, int(math.Ceil(lo)))
		}
		if hasHi {
			to = int(math.Floor(hi))
		}
		for n := from; n <= to && len(out) < 16; n++ {
			out = append(out, n)
		}
	}
	if most > 0 {
		out = slices.DeleteFunc(out, func(n int) bool { return n > most })
	}
	if value, ok := defaultOf(property); ok {
		if n, ok := Number(value); ok {
			if i := slices.Index(out, int(n)); i > 0 {
				out = append([]int{int(n)}, slices.Delete(out, i, i+1)...)
			}
		}
	}
	return out
}

// imageRoles returns property names populated from shared image tool arguments.
func (in Input) imageRoles() []string {
	return slices.DeleteFunc([]string{in.Prompt(), in.Source(), in.References(), in.Aspect(), in.Size(), in.Video(), dimension(in, "width"),
		dimension(in, "height")}, func(name string) bool { return name == "" })
}

// Controls returns supported shared creative control names in standard order.
func (in Input) Controls() []string {
	roles := in.imageRoles()
	return slices.DeleteFunc(slices.Clone(generation.Controls), func(name string) bool { return !in.Has(name) || slices.Contains(roles, name) })
}

// Arguments merges non-shared schema properties across inputs into an object schema, or returns nil if empty.
func Arguments(inputs ...Input) map[string]any {
	properties := map[string]any{}
	for _, in := range inputs {
		roles := in.imageRoles()
		for _, name := range in.names {
			if _, set := properties[name]; !set && !slices.Contains(roles, name) {
				properties[name] = in.properties[name]
			}
		}
	}
	if len(properties) == 0 {
		return nil
	}
	return map[string]any{"type": "object", "properties": properties}
}

// Fill populates model metadata fields from the input schema.
func (in Input) Fill(m *generation.Model) {
	if !in.Known() {
		return
	}
	m.Schema = in.schema
	if name := in.Aspect(); name != "" && len(m.Aspects) == 0 {
		m.Aspects = in.Values(name)
	}
	if name := in.Resolution(); name != "" && len(m.Resolutions) == 0 {
		m.Resolutions = in.Values(name)
	}
	if name := in.Size(); name != "" && len(m.Sizes) == 0 {
		m.Sizes = in.Values(name)
	}
	if in.Has("quality") && len(m.Qualities) == 0 {
		m.Qualities = in.Values("quality")
	}
	listed, least, most := in.Seconds()
	if len(m.Durations) == 0 {
		m.Durations = listed
	}
	if m.MinDuration == 0 && m.MaxDuration == 0 {
		m.MinDuration, m.MaxDuration = least, most
	}
	if m.References == 0 {
		if n := in.Cap(); n != Uncapped {
			m.References = n
		}
	}
	if name := in.Prompt(); name != "" && m.Prompt == 0 {
		if n, ok := in.properties[name]["maxLength"]; ok {
			if length, ok := Number(n); ok {
				m.Prompt = int(length)
			}
		}
	}
	for _, input := range []struct {
		has  bool
		kind string
	}{{in.Edits(), "image"}, {in.Video() != "", "video"}} {
		if input.has && !slices.Contains(m.Inputs, input.kind) {
			m.Inputs = append(m.Inputs, input.kind)
		}
	}
}

// takes reports whether p accepts the given JSON type (treating integer as number).
func takes(p map[string]any, kind string) bool {
	if p == nil {
		return false
	}
	found := types(p)
	if len(found) == 0 {
		for _, value := range enumOf(p) {
			switch value.(type) {
			case string:
				found = append(found, "string")
			case float64, int:
				found = append(found, "number")
			case bool:
				found = append(found, "boolean")
			}
		}
	}
	return slices.Contains(found, kind) || kind == "number" && slices.Contains(found, "integer")
}

// variants returns p and all non-null anyOf, oneOf, and allOf subschemas.
func variants(p map[string]any) []map[string]any {
	if p == nil {
		return nil
	}
	out := []map[string]any{p}
	for _, key := range []string{"anyOf", "oneOf", "allOf"} {
		list, _ := p[key].([]any)
		for _, raw := range list {
			if branch, ok := raw.(map[string]any); ok && branch["type"] != "null" {
				out = append(out, variants(branch)...)
			}
		}
	}
	return out
}

// types returns non-null JSON schema types declared on p.
func types(p map[string]any) []string {
	var out []string
	add := func(kind string) {
		if kind != "" && kind != "null" && !slices.Contains(out, kind) {
			out = append(out, kind)
		}
	}
	for _, variant := range variants(p) {
		switch kind := variant["type"].(type) {
		case string:
			add(kind)
		case []any:
			for _, item := range kind {
				text, _ := item.(string)
				add(text)
			}
		}
	}
	return out
}

// enumOf collects unique enum and const values across p and its schema branches.
func enumOf(p map[string]any) []any {
	var out []any
	seen := map[string]bool{}
	add := func(value any) {
		if value == nil {
			return
		}
		key := fmt.Sprintf("%T:%v", value, value)
		if !seen[key] {
			seen[key] = true
			out = append(out, value)
		}
	}
	for _, variant := range variants(p) {
		if list, ok := variant["enum"].([]any); ok {
			for _, value := range list {
				add(value)
			}
		}
		if value, ok := variant["const"]; ok {
			add(value)
		}
	}
	return out
}

// bounds returns the property's lower and upper number limits, and whether each is stated.
func bounds(p map[string]any) (lo, hi float64, hasLo, hasHi bool) {
	for _, variant := range variants(p) {
		for _, key := range []string{"minimum", "exclusiveMinimum"} {
			if n, ok := Number(variant[key]); ok && (!hasLo || n > lo) {
				lo, hasLo = n, true
			}
		}
		for _, key := range []string{"maximum", "exclusiveMaximum"} {
			if n, ok := Number(variant[key]); ok && (!hasHi || n < hi) {
				hi, hasHi = n, true
			}
		}
	}
	return lo, hi, hasLo, hasHi
}

// maxItems returns a list property's item limit, and whether the schema states it.
func maxItems(p map[string]any) (int, bool) {
	for _, variant := range variants(p) {
		if n, ok := Number(variant["maxItems"]); ok {
			return int(n), true
		}
	}
	return 0, false
}

// items returns the array item schema for p, or nil if unspecified.
func items(p map[string]any) map[string]any {
	for _, variant := range variants(p) {
		if item, ok := variant["items"].(map[string]any); ok {
			return item
		}
	}
	return nil
}

// defaultOf returns p's default value, or false if none is defined.
func defaultOf(p map[string]any) (any, bool) {
	for _, variant := range variants(p) {
		if value, ok := variant["default"]; ok && value != nil {
			return value, true
		}
	}
	return nil, false
}

// dimension returns name if it is a numeric schema property, or "".
func dimension(in Input, name string) string {
	if takes(in.properties[name], "number") {
		return name
	}
	return ""
}

// Number parses numeric values or leading numeric prefixes (e.g. "8s") into float64.
func Number(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case string:
		digits := numberStart.FindString(strings.TrimSpace(v))
		if digits == "" {
			return 0, false
		}
		n, err := strconv.ParseFloat(digits, 64)
		return n, err == nil
	}
	return 0, false
}

var numberStart = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?`)

// Text formats scalar values as trimmed strings, returning "" for nil, objects, or arrays.
func Text(value any) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		return strconv.Itoa(v)
	case bool:
		return strconv.FormatBool(v)
	}
	return ""
}

// texts extracts non-empty string elements from a slice.
func texts(value any) []string {
	list, _ := value.([]any)
	var out []string
	for _, item := range list {
		if text, ok := item.(string); ok && text != "" {
			out = append(out, text)
		}
	}
	return out
}
