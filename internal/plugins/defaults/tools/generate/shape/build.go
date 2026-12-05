package shape

import (
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/generation"
)

// Ask is one request as icebath's tools give it, before it is shaped for a model.
type Ask struct {
	Prompt, Negative string
	// Shape is a picture's shape: landscape, square or portrait. Empty for a video.
	Shape string
	// Ratio and Resolution are for a video, such as 16:9 and 720p.
	Ratio, Resolution      string
	Duration, Seed, Factor *int
	Audio                  *bool
	// Images are the pictures to edit, animate or upscale, the main one first. Those the schema's picture field does not take go with the
	// references. References are pictures that guide the look only. Video is the URL for a video to upscale.
	Images     []string
	References []string
	Video      string
	// Extra holds values for the schema's own properties, sent as given when the schema states the property.
	Extra map[string]any
}

// renamed starts a learned remedy that sends a refused field's value under another field.
const renamed = "field:"

// Renamed returns the remedy that sends a refused field's value under the field given.
func Renamed(field string) string { return renamed + field }

// ratios are the aspect ratios a picture's shape asks for.
var ratios = map[string]string{"landscape": "16:9", "square": "1:1", "portrait": "9:16"}

// Build returns the request body for the ask, shaped by the schema and by the lessons from the model's refusals, which facts contains. An
// unknown schema gives the plain request: the prompt, the pictures and the asked values under the common field names.
func (in Input) Build(ask Ask, facts generation.Model) map[string]any {
	var out map[string]any
	if in.Known() {
		out = in.shaped(ask, facts)
	} else {
		out = plain(ask, facts)
	}
	for _, field := range slices.Sorted(maps.Keys(facts.Refused)) {
		remedy := facts.Refused[field]
		value, set := out[field]
		if strings.Contains(field, "@") || !set {
			continue
		}
		switch {
		case remedy == "":
			if !in.Requires(field) {
				delete(out, field)
			}
		case strings.HasPrefix(remedy, renamed):
			delete(out, field)
			out[strings.TrimPrefix(remedy, renamed)] = value
		default:
			out[field] = Decoded(remedy)
		}
	}
	return out
}

// shaped builds the request from the schema.
func (in Input) shaped(ask Ask, facts generation.Model) map[string]any {
	out := map[string]any{}
	if name := in.Prompt(); name != "" && strings.TrimSpace(ask.Prompt) != "" {
		out[name] = cut(strings.TrimSpace(ask.Prompt), facts.Prompt)
	}
	in.pictures(out, ask.Images, ask.References, facts.References)
	if name := in.Video(); name != "" && ask.Video != "" {
		out[name] = ask.Video
	}
	if ask.Shape != "" {
		in.size(out, ask.Shape, facts)
	}
	if name := in.Aspect(); name != "" && ask.Ratio != "" {
		values := cmpList(facts.Aspects, in.Values(name))
		out[name] = ask.Ratio
		if len(values) > 0 {
			out[name] = generation.Nearest(ask.Ratio, values)
		}
	}
	if ask.Ratio != "" && in.Requires("width") && in.Requires("height") {
		if target, ok := ratio(ask.Ratio); ok {
			out["width"], out["height"] = dims(target, in.properties["width"], in.properties["height"])
		}
	}
	if name := in.Resolution(); name != "" && ask.Resolution != "" {
		values := cmpList(facts.Resolutions, in.Values(name))
		if len(values) == 0 {
			out[name] = ask.Resolution
		} else if picked := nearestResolution(ask.Resolution, values); picked != "" {
			out[name] = picked
		}
	}
	if ask.Duration != nil {
		in.duration(out, *ask.Duration, facts)
	}
	if name := in.Audio(); name != "" && ask.Audio != nil {
		out[name] = *ask.Audio
	}
	if name := in.Negative(); name != "" && ask.Negative != "" {
		out[name] = ask.Negative
	}
	if name := in.Seed(); name != "" && ask.Seed != nil {
		out[name] = *ask.Seed
	}
	if name := in.Factor(); name != "" && ask.Factor != nil {
		out[name] = *ask.Factor
	}
	for name, value := range ask.Extra {
		if in.Has(name) {
			out[name] = value
		}
	}
	for _, name := range in.required {
		in.settle(out, name)
	}
	in.alternative(out)
	return out
}

// plain builds the request for a model with an unknown schema.
func plain(ask Ask, facts generation.Model) map[string]any {
	out := map[string]any{}
	if prompt := strings.TrimSpace(ask.Prompt); prompt != "" {
		out["prompt"] = cut(prompt, facts.Prompt)
	}
	switch pictures := append(slices.Clone(ask.Images), ask.References...); len(pictures) {
	case 0:
	case 1:
		out["image_url"] = pictures[0]
	default:
		out["image_urls"] = anyList(pictures)
	}
	if ask.Video != "" {
		out["video_url"] = ask.Video
	}
	if ask.Shape != "" {
		out["aspect_ratio"] = ratios[ask.Shape]
	}
	if ask.Ratio != "" {
		out["aspect_ratio"] = ask.Ratio
	}
	if ask.Resolution != "" {
		out["resolution"] = ask.Resolution
	}
	if ask.Duration != nil {
		out["duration"] = *ask.Duration
	}
	if ask.Audio != nil {
		out["generate_audio"] = *ask.Audio
	}
	if ask.Negative != "" {
		out["negative_prompt"] = ask.Negative
	}
	if ask.Seed != nil {
		out["seed"] = *ask.Seed
	}
	if ask.Factor != nil {
		out["upscale_factor"] = *ask.Factor
	}
	maps.Copy(out, ask.Extra)
	return out
}

// Fits reports whether a request for the ask can be built: the schema takes the pictures or the video the ask gives, and every property it
// requires is filled. An unknown schema fits every ask.
func (in Input) Fits(ask Ask) bool {
	if !in.Known() {
		return true
	}
	if len(ask.Images)+len(ask.References) > 0 && !in.Edits() || ask.Video != "" && in.Video() == "" {
		return false
	}
	out := in.Build(ask, generation.Model{})
	for _, name := range in.required {
		if _, ok := out[name]; !ok {
			return false
		}
	}
	if len(in.alternatives) == 0 {
		return true
	}
	for _, names := range in.alternatives {
		if all(out, names) {
			return true
		}
	}
	return false
}

// pictures puts the pictures under the schema's picture fields: the main one, or as many as its list takes, then the rest and the
// references under its reference list. most, when above zero, is the total picture limit taught by a refusal.
func (in Input) pictures(out map[string]any, images, references []string, most int) {
	if len(images)+len(references) == 0 {
		return
	}
	rest := slices.Clone(images)
	if name := in.Source(); name != "" && len(rest) > 0 {
		property := in.properties[name]
		if takes(property, "array") {
			n := len(rest)
			if limit, ok := maxItems(property); ok {
				n = min(n, limit)
			}
			if most > 0 {
				n = min(n, most)
			}
			out[name], rest = listOf(rest[:n], items(property)), rest[n:]
		} else {
			out[name], rest = rest[0], rest[1:]
		}
		if most > 0 {
			most = max(most-len(images)+len(rest), 0)
			if most == 0 {
				return
			}
		}
	}
	rest = append(rest, references...)
	if name := in.References(); name != "" && len(rest) > 0 {
		property := in.properties[name]
		n := len(rest)
		if limit, ok := maxItems(property); ok {
			n = min(n, limit)
		}
		if most > 0 {
			n = min(n, most)
		}
		if n > 0 {
			out[name] = listOf(rest[:n], items(property))
		}
	}
}

// listOf returns the addresses as a list's items: the addresses themselves, or objects with the address under url when the items are
// objects. Each object also gets the defaults for its other required fields.
func listOf(addresses []string, item map[string]any) []any {
	out := make([]any, len(addresses))
	properties, _ := item["properties"].(map[string]any)
	if _, ok := properties["url"]; !ok {
		for i, address := range addresses {
			out[i] = address
		}
		return out
	}
	for i, address := range addresses {
		entry := map[string]any{"url": address}
		for _, name := range texts(item["required"]) {
			property, _ := properties[name].(map[string]any)
			if value, ok := defaultOf(property); ok && entry[name] == nil {
				entry[name] = value
			}
		}
		out[i] = entry
	}
	return out
}

// size puts a picture's shape under the schema's aspect ratio, size, or width and height fields.
func (in Input) size(out map[string]any, shape string, facts generation.Model) {
	text, ok := ratios[shape]
	if !ok {
		text = ratios["landscape"]
	}
	target, _ := ratio(text)
	if name := in.Aspect(); name != "" {
		values := cmpList(facts.Aspects, in.Values(name))
		out[name] = text
		if len(values) > 0 {
			out[name] = generation.Nearest(text, values)
		}
		return
	}
	if name := in.Size(); name != "" {
		property := in.properties[name]
		values := cmpList(facts.Sizes, in.Values(name))
		var literal []string
		for _, value := range values {
			if _, _, ok := widthHeight(value); ok {
				literal = append(literal, value)
			}
		}
		switch object := objectWith(property, "width", "height"); {
		case len(literal) > 0:
			out[name] = generation.Size(shape, literal)
		case nearestPreset(values, target) != "":
			out[name] = nearestPreset(values, target)
		case object != nil:
			fields, _ := object["properties"].(map[string]any)
			width, _ := fields["width"].(map[string]any)
			height, _ := fields["height"].(map[string]any)
			w, h := dims(target, width, height)
			out[name] = map[string]any{"width": w, "height": h}
		case takes(property, "string"):
			out[name] = generation.Size(shape, nil)
		}
		return
	}
	if width, height := dimension(in, "width"), dimension(in, "height"); width != "" && height != "" {
		out[width], out[height] = dims(target, in.properties[width], in.properties[height])
	}
}

// duration sets the accepted length nearest the asked length, in the schema's own format.
func (in Input) duration(out map[string]any, asked int, facts generation.Model) {
	name := in.Duration()
	if name == "" {
		return
	}
	property := in.properties[name]
	listed, least, most := in.Seconds()
	if len(facts.Durations) > 0 {
		listed = facts.Durations
	}
	least, most = cmpInt(facts.MinDuration, least), cmpInt(facts.MaxDuration, most)
	ceiling := 0
	if resolution := Text(out[in.Resolution()]); resolution != "" {
		if n, ok := Number(facts.Refused[name+"@"+resolution]); ok {
			ceiling = int(n)
		}
	}
	picked := asked
	if len(listed) > 0 {
		allowed := slices.DeleteFunc(slices.Clone(listed), func(n int) bool { return ceiling > 0 && n > ceiling })
		if len(allowed) == 0 {
			allowed = listed
		}
		picked = allowed[0]
		for _, n := range allowed[1:] {
			if abs(n-asked) < abs(picked-asked) {
				picked = n
			}
		}
	} else {
		if least > 0 {
			picked = max(picked, least)
		}
		if most > 0 {
			picked = min(picked, most)
		}
		if ceiling > 0 {
			picked = min(picked, ceiling)
		}
	}
	for _, value := range enumOf(property) {
		if n, ok := Number(value); ok && int(n) == picked {
			out[name] = value
			return
		}
	}
	if takes(property, "number") || !takes(property, "string") {
		out[name] = picked
		return
	}
	out[name] = strconv.Itoa(picked)
}

// settle fills a required property the request lacks with its default, otherwise with the first value it lists. False when it can't.
func (in Input) settle(out map[string]any, name string) bool {
	if _, set := out[name]; set {
		return true
	}
	property := in.properties[name]
	if value, ok := defaultOf(property); ok {
		out[name] = value
		return true
	}
	if values := enumOf(property); len(values) > 0 {
		out[name] = values[0]
		return true
	}
	return false
}

// alternative fills the first set of properties that a top level anyOf or oneOf requires and that can be filled, unless one set is filled.
func (in Input) alternative(out map[string]any) {
	for _, names := range in.alternatives {
		if all(out, names) {
			return
		}
	}
	for _, names := range in.alternatives {
		trial := maps.Clone(out)
		filled := true
		for _, name := range names {
			if !in.settle(trial, name) {
				filled = false
				break
			}
		}
		if filled {
			maps.Copy(out, trial)
			return
		}
	}
}

// all reports whether the request has every property.
func all(out map[string]any, names []string) bool {
	for _, name := range names {
		if _, ok := out[name]; !ok {
			return false
		}
	}
	return true
}

// objectWith returns the branch of a property that is an object with the fields, nil when there is none.
func objectWith(p map[string]any, fields ...string) map[string]any {
	for _, variant := range variants(p) {
		properties, _ := variant["properties"].(map[string]any)
		if properties == nil {
			continue
		}
		ok := true
		for _, field := range fields {
			if _, has := properties[field]; !has {
				ok = false
			}
		}
		if ok {
			return variant
		}
	}
	return nil
}

// dims returns a width and height of the ratio at about a megapixel, in steps of 64, kept within the bounds the fields state.
func dims(target float64, width, height map[string]any) (int, int) {
	if target <= 0 {
		target = 1
	}
	const area = 1024 * 1024
	w, h := math.Sqrt(area*target), math.Sqrt(area/target)
	round := func(n float64) float64 { return math.Max(64, math.Round(n/64)*64) }
	w, h = round(w), round(h)
	for _, bound := range []struct {
		value *float64
		other *float64
		field map[string]any
	}{{&w, &h, width}, {&h, &w, height}} {
		lo, hi, hasLo, hasHi := bounds(bound.field)
		if hasHi && hi > 0 && *bound.value > hi {
			scale := hi / *bound.value
			*bound.value, *bound.other = math.Floor(hi), math.Floor(*bound.other*scale)
		}
		if hasLo && *bound.value < lo {
			scale := lo / *bound.value
			*bound.value, *bound.other = math.Ceil(lo), math.Ceil(*bound.other*scale)
		}
	}
	return int(w), int(h)
}

// ratio reads an aspect ratio such as 16:9 or 2.35:1.
func ratio(text string) (float64, bool) {
	a, b, ok := strings.Cut(strings.TrimSpace(text), ":")
	x, err1 := strconv.ParseFloat(a, 64)
	y, err2 := strconv.ParseFloat(b, 64)
	return x / y, ok && err1 == nil && err2 == nil && x > 0 && y > 0
}

var (
	presetRatio = regexp.MustCompile(`(\d+(?:\.\d+)?)[_:x](\d+(?:\.\d+)?)`)
	pixelsText  = regexp.MustCompile(`(?i)^(\d+(?:\.\d+)?)\s*([pk])$`)
)

// widthHeight reads a WxH size.
func widthHeight(text string) (int, int, bool) {
	w, h, ok := strings.Cut(strings.ToLower(strings.TrimSpace(text)), "x")
	width, err1 := strconv.Atoi(w)
	height, err2 := strconv.Atoi(h)
	return width, height, ok && err1 == nil && err2 == nil && width > 0 && height > 0
}

// nearestPreset returns the named size with the ratio nearest the target: the ratio written in its name, such as landscape_16_9, or 1 for
// a square size. It is empty when the names have no ratios.
func nearestPreset(values []string, target float64) string {
	best, gap := "", math.Inf(1)
	for _, value := range values {
		lower := strings.ToLower(value)
		r := 0.0
		if m := presetRatio.FindStringSubmatch(lower); m != nil {
			a, _ := strconv.ParseFloat(m[1], 64)
			b, _ := strconv.ParseFloat(m[2], 64)
			if a > 0 && b > 0 {
				r = a / b
			}
			if strings.Contains(lower, "portrait") && r > 1 || strings.Contains(lower, "landscape") && r < 1 {
				r = 1 / r
			}
		} else if strings.Contains(lower, "square") {
			r = 1
		}
		if r <= 0 {
			continue
		}
		if d := math.Abs(math.Log(r / target)); d < gap {
			best, gap = value, d
		}
	}
	return best
}

// nearestResolution returns the listed resolution that matches the asked resolution, otherwise the listed resolution nearest in height,
// such as 768p for 720p. It is empty when the listed values have no heights.
func nearestResolution(asked string, values []string) string {
	for _, value := range values {
		if strings.EqualFold(value, asked) {
			return value
		}
	}
	want, ok := pixels(asked)
	if !ok {
		return ""
	}
	best, gap := "", math.Inf(1)
	for _, value := range values {
		if height, ok := pixels(value); ok {
			if d := math.Abs(math.Log(height / want)); d < gap {
				best, gap = value, d
			}
		}
	}
	return best
}

// pixels returns the height a resolution such as 720p or 4k stands for.
func pixels(text string) (float64, bool) {
	m := pixelsText.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	if strings.EqualFold(m[2], "k") {
		n *= 540
	}
	return n, true
}

// cut returns the text cut to the limit in characters, the whole text when the limit is 0.
func cut(text string, limit int) string {
	if limit <= 0 {
		return text
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit])
}

// Decoded returns a learned value in its JSON form: a number or a boolean, otherwise the text itself.
func Decoded(text string) any {
	if n, err := strconv.ParseFloat(text, 64); err == nil {
		return n
	}
	switch text {
	case "true":
		return true
	case "false":
		return false
	}
	return text
}

func cmpList(first, second []string) []string {
	if len(first) > 0 {
		return first
	}
	return second
}

func cmpInt(first, second int) int {
	if first != 0 {
		return first
	}
	return second
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func anyList(values []string) []any {
	out := make([]any, len(values))
	for i, value := range values {
		out[i] = value
	}
	return out
}

// Media returns the addresses in a reply's value, in order: a text with an address, an object's url, or the addresses in a list or in an
// object's values.
func Media(value any) []string {
	var out []string
	var walk func(value any, depth int)
	walk = func(value any, depth int) {
		if depth > 4 {
			return
		}
		switch v := value.(type) {
		case string:
			text := strings.TrimSpace(v)
			lower := strings.ToLower(text)
			if (strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "data:")) && !slices.Contains(out, text) {
				out = append(out, text)
			}
		case []any:
			for _, item := range v {
				walk(item, depth+1)
			}
		case map[string]any:
			if address, ok := v["url"]; ok {
				walk(address, depth+1)
				return
			}
			for _, key := range slices.Sorted(maps.Keys(v)) {
				walk(v[key], depth+1)
			}
		}
	}
	walk(value, 0)
	return out
}
