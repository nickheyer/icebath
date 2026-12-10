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
	// Matches error messages indicating a field is rejected by the model.
	unwanted = regexp.MustCompile(`(?i)not permitted|extra (input|field)|unexpected|unknown|unrecognized|not supported|unsupported|not allowed|additional propert`)
	// Matches error messages indicating a required field is missing.
	missing = regexp.MustCompile(`(?i)field required|is required|missing`)
)

// Learn updates model metadata from a provider refusal (allowed enums, limits, renamed or unsupported fields) and reports whether retrying may succeed.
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

// fieldOf identifies the rejected field from refusal.Field or by matching sent field names mentioned in refusal.Message.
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

// accepted records allowed enum values for field or maps it to the nearest accepted value.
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

// ceiling records numeric or length limits reported in a refusal.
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

// nearestValue selects the accepted value closest to sent numerically or by aspect ratio.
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

// pictureKey returns the image field name present in sent, or "" if absent.
func pictureKey(in Input, sent map[string]any) string {
	for _, name := range []string{in.Source(), in.References(), "image_url", "image_urls"} {
		if _, ok := sent[name]; ok && name != "" {
			return name
		}
	}
	return ""
}

// FactorCap returns the learned maximum upscale factor for the schema, or 0 if unset.
func FactorCap(in Input, facts generation.Model) int {
	if name := in.Factor(); name != "" {
		if n, ok := Number(facts.Refused[name+"@max"]); ok {
			return int(n)
		}
	}
	return 0
}
