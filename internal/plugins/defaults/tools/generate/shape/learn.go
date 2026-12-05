package shape

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
)

var (
	// unwanted matches a refusal for a field that the model does not accept at all.
	unwanted = regexp.MustCompile(`(?i)not permitted|extra (input|field)|unexpected|unknown|unrecognized|not supported|unsupported|not allowed|additional propert`)
	// missing matches a refusal for a request without a required field.
	missing = regexp.MustCompile(`(?i)field required|is required|missing`)
)

// Learn reads the model's refusal for the sent request and saves the lesson, so the next request is shaped right: a field's accepted
// values, a stated limit, a field to leave out or a field to rename. It reports whether the lesson changes the next request, which is then
// sent once more.
func Learn(cfg *config.Config, service, model string, in Input, sent map[string]any, refusal listing.Refusal) bool {
	field := fieldOf(refusal, sent)
	if field == "" {
		return false
	}
	learned := false
	generation.Learn(cfg, service, model, func(m *generation.Model) {
		refuse := func(key, remedy string) {
			if m.Refused == nil {
				m.Refused = map[string]string{}
			}
			if old, ok := m.Refused[key]; !ok || old != remedy {
				m.Refused[key], learned = remedy, true
			}
		}
		_, wasSent := sent[field]
		switch {
		case len(refusal.Accepted) > 0 && wasSent:
			learned = accepted(m, in, field, sent[field], refusal.Accepted, refuse)
		case refusal.Ceiling > 0 && wasSent:
			learned = ceiling(m, in, field, sent, refusal, refuse)
		case !wasSent && missing.MatchString(refusal.Message):
			if key := pictureKey(in, sent); key != "" && sourceName.MatchString(field) {
				refuse(key, Renamed(field))
			}
		case wasSent && unwanted.MatchString(refusal.Message) && !in.Requires(field):
			refuse(field, "")
		}
	})
	return learned
}

// fieldOf returns the refused request field: the refusal's field, its last part for a path, otherwise the longest sent field that the
// message mentions.
func fieldOf(refusal listing.Refusal, sent map[string]any) string {
	field := strings.TrimSpace(refusal.Field)
	if i := strings.LastIndexAny(field, "./"); i >= 0 {
		field = field[i+1:]
	}
	field = strings.Trim(field, "[]")
	if _, err := strconv.Atoi(field); err == nil {
		field = ""
	}
	if field != "" && field != "body" {
		return field
	}
	best := ""
	for name := range sent {
		if refusal.Names(name) && len(name) > len(best) {
			best = name
		}
	}
	return best
}

// accepted saves a refused field's accepted values in the model's list for that field, or the nearest accepted value for sending
// instead.
func accepted(m *generation.Model, in Input, field string, value any, values []string, refuse func(key, remedy string)) bool {
	switch field {
	case in.Aspect():
		m.Aspects = values
	case in.Resolution():
		m.Resolutions = values
	case in.Size():
		m.Sizes = values
	case "quality":
		m.Qualities = values
	case in.Duration():
		var lengths []int
		for _, text := range values {
			if n, ok := Number(text); ok && n > 0 && !slices.Contains(lengths, int(n)) {
				lengths = append(lengths, int(n))
			}
		}
		if len(lengths) == 0 {
			return false
		}
		slices.Sort(lengths)
		m.Durations = lengths
	default:
		refuse(field, nearestValue(value, values))
		return true
	}
	return true
}

// ceiling saves a field limit from a refusal: the video length limit, per sent resolution when the request had a resolution, the picture
// limit, the prompt limit, the factor limit, or a number's upper bound.
func ceiling(m *generation.Model, in Input, field string, sent map[string]any, refusal listing.Refusal, refuse func(key, remedy string)) bool {
	n := int(math.Floor(refusal.Ceiling))
	if n <= 0 {
		return false
	}
	switch field {
	case in.Duration():
		if resolution := Text(sent[in.Resolution()]); resolution != "" {
			refuse(field+"@"+resolution, strconv.Itoa(n))
			return true
		}
		m.MaxDuration = n
	case in.Source(), in.References():
		m.References = n
	case in.Prompt():
		characters, ok := refusal.Characters()
		if !ok {
			characters = n
		}
		m.Prompt = characters
	case in.Factor():
		refuse(field+"@max", strconv.Itoa(n))
	default:
		if _, isNumber := Number(sent[field]); !isNumber {
			return false
		}
		refuse(field, strconv.Itoa(n))
	}
	return true
}

// nearestValue returns the accepted value nearest the one sent: a ratio nearest a ratio, a number nearest a number, otherwise the first.
func nearestValue(sent any, values []string) string {
	if n, ok := Number(sent); ok {
		best, gap := "", math.Inf(1)
		for _, value := range values {
			if m, ok := Number(value); ok && math.Abs(m-n) < gap {
				best, gap = value, math.Abs(m-n)
			}
		}
		if best != "" {
			return best
		}
	}
	return generation.Nearest(Text(sent), values)
}

// pictureKey returns the sent field that holds pictures, empty when none does.
func pictureKey(in Input, sent map[string]any) string {
	for _, name := range []string{in.Source(), in.References(), "image_url", "image_urls"} {
		if _, ok := sent[name]; ok && name != "" {
			return name
		}
	}
	return ""
}

// FactorCap returns the upscaler's factor limit taught by a refusal. It is 0 when a refusal did not teach a limit.
func FactorCap(in Input, facts generation.Model) int {
	if name := in.Factor(); name != "" {
		if n, ok := Number(facts.Refused[name+"@max"]); ok {
			return int(n)
		}
	}
	return 0
}
