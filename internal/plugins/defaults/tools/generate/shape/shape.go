// Package shape reads the request schema that an image or video service publishes for a model, and shapes each request from it: the
// property names, the values each one accepts and the limits it states. Nothing in it is written for a particular model.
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

// Uncapped is the picture count for a schema with a list of pictures and an unstated limit.
const Uncapped = generation.Uncapped

// Resolved returns the request schema with its component references put in place, and a top level allOf merged into one object. The
// document is the schema's OpenAPI source document. It is nil when the schema stands alone.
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

// merged folds the parts of a top level allOf into the object's own properties and required list.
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

// Input is a model's request schema as read: its properties by name, in the order the schema gives them, and the ones it requires.
type Input struct {
	schema     map[string]any
	properties map[string]map[string]any
	names      []string
	required   []string
	// alternatives are the sets of properties a top level anyOf or oneOf requires, one of which must be sent.
	alternatives [][]string
}

// Read returns the schema as read. A nil or empty schema reads as unknown, and every request built from it is the plain one.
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

// Patterns for the request field names that services use. Each pattern matches a field's content, never a model.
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

// Source returns the property for the picture to edit or animate: a single address, or a list of addresses. It is empty when the
// schema has no such property.
func (in Input) Source() string {
	return in.first(func(name string, p map[string]any) bool {
		return sourceName.MatchString(name) && (takes(p, "string") || takes(p, "array"))
	})
}

// References returns the list property for reference pictures. It is empty when the schema has no such property.
func (in Input) References() string {
	return in.first(func(name string, p map[string]any) bool {
		return referenceName.MatchString(name) && !mediaWord.MatchString(name) && name != in.Source() && takes(p, "array")
	})
}

// Video returns the property for a video input. It is empty when the schema has no such property.
func (in Input) Video() string {
	return in.first(func(name string, p map[string]any) bool { return videoName.MatchString(name) && takes(p, "string") })
}

// Aspect returns the property the aspect ratio goes under.
func (in Input) Aspect() string {
	return in.first(func(name string, p map[string]any) bool {
		return strings.Contains(name, "aspect") && takes(p, "string")
	})
}

// Resolution returns the property the resolution goes under.
func (in Input) Resolution() string {
	return in.first(func(name string, p map[string]any) bool { return name == "resolution" && takes(p, "string") })
}

// Duration returns the property a video's length in seconds goes under.
func (in Input) Duration() string {
	if in.Has("duration") {
		return "duration"
	}
	return in.first(func(name string, p map[string]any) bool {
		return strings.Contains(name, "duration") && !strings.Contains(name, "frame") && !strings.HasSuffix(name, "_ms")
	})
}

// Audio returns the switch that makes a video with sound.
func (in Input) Audio() string {
	return in.first(func(name string, p map[string]any) bool {
		return strings.Contains(name, "audio") && takes(p, "boolean")
	})
}

// Negative returns the property a negative prompt goes under.
func (in Input) Negative() string {
	return in.first(func(name string, p map[string]any) bool {
		return strings.Contains(name, "negative") && takes(p, "string")
	})
}

// Seed returns the property a seed goes under.
func (in Input) Seed() string {
	return in.first(func(name string, p map[string]any) bool { return name == "seed" })
}

// Size returns the property for a picture's size: a named size, a WxH text or an object with width and height.
func (in Input) Size() string {
	return in.first(func(name string, p map[string]any) bool { return name == "image_size" || name == "size" })
}

// Factor returns the number property an upscaler's factor goes under.
func (in Input) Factor() string {
	return in.first(func(name string, p map[string]any) bool { return factorName.MatchString(name) && takes(p, "number") })
}

// Upscales reports whether the schema belongs to an upscaler. A picture upscaler takes a picture and a factor, which image_upscale offers. A
// video upscaler takes a video and requires nothing else that can't be filled.
func (in Input) Upscales(kind generation.Kind) bool {
	if kind == generation.Video {
		return in.Video() != "" && in.Fits(Ask{Video: "-"})
	}
	return in.Factor() != "" && in.Source() != ""
}

// Cap returns the picture limit for one request. It is 0 when the schema does not accept pictures, and Uncapped when a list does not
// state its limit.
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

// ReferenceCap returns the reference list's limit. It is 0 when the schema does not have a reference list, and Uncapped when the list
// does not state its limit.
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

// Edits reports whether the schema takes pictures besides the prompt.
func (in Input) Edits() bool { return in.Source() != "" || in.References() != "" }

// Style reports whether the schema's pictures give the look only: it has a reference list and does not accept a picture to edit.
func (in Input) Style() bool { return in.Source() == "" && in.References() != "" }

// Values returns the accepted values for a property as texts, in the schema's order. It is nil when the property has no list of values.
func (in Input) Values(name string) []string {
	var out []string
	for _, value := range enumOf(in.properties[name]) {
		if text := Text(value); text != "" && !slices.Contains(out, text) {
			out = append(out, text)
		}
	}
	return out
}

// Seconds returns the video lengths a request accepts: the listed lengths, and the bounds, stated or taken from the list. A zero bound is
// unknown.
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

// Factors returns the whole factors an upscaler accepts, the schema's default first: the listed factors, otherwise every whole number from
// 2 to its stated maximum, otherwise 2 to 8 when the maximum is unstated. It is nil when the schema does not have a factor. most, when
// above zero, is a maximum taught by a refusal.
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

// imageRoles returns the properties a picture request fills from the call's shared arguments.
func (in Input) imageRoles() []string {
	return slices.DeleteFunc([]string{in.Prompt(), in.Source(), in.References(), in.Aspect(), in.Size(), in.Video(), dimension(in, "width"),
		dimension(in, "height")}, func(name string) bool { return name == "" })
}

// Controls returns the names of icebath's creative controls that the schema states, in the order image_generate lists them.
func (in Input) Controls() []string {
	roles := in.imageRoles()
	return slices.DeleteFunc(slices.Clone(generation.Controls), func(name string) bool { return !in.Has(name) || slices.Contains(roles, name) })
}

// Arguments returns a JSON schema for an object with the properties that the call's shared arguments do not fill. The first input that
// states a property wins. The creative controls are among them, so image_generate reads their schemas there. It is nil when there are
// no such properties.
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

// Fill puts what the schema states into the model's facts: the values each field accepts, the lengths, the pictures and the prompt limit.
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

// takes reports whether the property takes values of the JSON type, an integer counted as a number.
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

// variants returns the property and each branch of its anyOf, oneOf and allOf, null branches left out.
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

// types returns the JSON types the property takes, null left out.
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

// enumOf returns the values the property lists: its enum and its consts, branches included.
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

// items returns the item schema for a list property. It is nil when the schema does not state it.
func items(p map[string]any) map[string]any {
	for _, variant := range variants(p) {
		if item, ok := variant["items"].(map[string]any); ok {
			return item
		}
	}
	return nil
}

// defaultOf returns the property's default, and whether it states one.
func defaultOf(p map[string]any) (any, bool) {
	for _, variant := range variants(p) {
		if value, ok := variant["default"]; ok && value != nil {
			return value, true
		}
	}
	return nil, false
}

// dimension returns the width or height property. It is empty when the schema has no such number property.
func dimension(in Input, name string) string {
	if takes(in.properties[name], "number") {
		return name
	}
	return ""
}

// Number returns a value as a number: a JSON number, or a text that starts with one, such as 8s. False for anything else.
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

// Text returns a value as text, a whole number without a decimal point. Empty for an object, a list or nil.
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

// texts returns a list's texts.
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
