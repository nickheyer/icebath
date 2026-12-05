package listing

import (
	"cmp"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Refusal is what a service's refusal of a request says: its message, the request field it refused, the values it accepts for that field
// when it lists them, and a number it states as a limit with the unit written after it.
type Refusal struct {
	Status  int
	Message string
	// Field is the request field the refusal names, empty when it names none.
	Field string
	// Accepted lists the values the refusal says the field accepts, in the order it gives them.
	Accepted []string
	// Ceiling is the limit the refusal states, 0 when it states none. Unit is the word written after it, such as characters, seconds or MB.
	Ceiling float64
	Unit    string
}

// Read returns what a refusal with the status and body says. The body may be JSON in any of the shapes services send (an error object
// with message and param, a message, a validation detail list, a status message) or plain text.
func Read(status int, body string) Refusal {
	r := Refusal{Status: status}
	var parsed any
	if json.Unmarshal([]byte(body), &parsed) == nil {
		r.fromJSON(parsed)
	}
	if r.Message == "" {
		r.Message = strings.TrimSpace(body)
	}
	if r.Field == "" {
		r.Field = fieldIn(r.Message)
	}
	if len(r.Accepted) == 0 {
		r.Accepted = acceptedIn(r.Message)
	}
	r.Ceiling, r.Unit = ceilingIn(r.Message)
	return r
}

// Names reports whether the refusal is about the field: it names it as its field, or its message mentions it.
func (r Refusal) Names(field string) bool {
	if field == "" {
		return false
	}
	if strings.EqualFold(r.Field, field) {
		return true
	}
	return regexp.MustCompile(`(?i)(^|[^\w])` + regexp.QuoteMeta(field) + `([^\w]|$)`).MatchString(r.Message)
}

// fromJSON reads the shapes of a JSON refusal.
func (r *Refusal) fromJSON(parsed any) {
	object, _ := parsed.(map[string]any)
	if object == nil {
		if list, ok := parsed.([]any); ok && len(list) > 0 {
			r.fromJSON(list[0])
		}
		return
	}
	if inner, ok := object["error"].(map[string]any); ok {
		r.fromJSON(inner)
		if r.Message != "" {
			return
		}
	}
	if param, ok := object["param"].(string); ok && param != "" {
		r.Field = param
	}
	if field, ok := object["field"].(string); ok && field != "" && r.Field == "" {
		r.Field = field
	}
	switch detail := object["detail"].(type) {
	case string:
		r.Message = cmp.Or(r.Message, detail)
	case []any:
		var messages []string
		for _, raw := range detail {
			item, _ := raw.(map[string]any)
			if item == nil {
				continue
			}
			message, _ := item["msg"].(string)
			if loc, ok := item["loc"].([]any); ok && len(loc) > 0 && r.Field == "" {
				r.Field = fmt.Sprint(loc[len(loc)-1])
			}
			if context, ok := item["ctx"].(map[string]any); ok && len(r.Accepted) == 0 {
				for _, key := range []string{"expected", "enum_values", "permitted", "allowed_values", "choices"} {
					if values := valuesOf(context[key]); len(values) > 0 {
						r.Accepted = values
						break
					}
				}
			}
			if message != "" {
				messages = append(messages, message)
			}
		}
		r.Message = cmp.Or(r.Message, strings.Join(messages, "; "))
	case map[string]any:
		r.fromJSON(detail)
	}
	for _, key := range []string{"message", "msg", "error", "error_message", "status_msg", "description"} {
		if message, ok := object[key].(string); ok && strings.TrimSpace(message) != "" {
			r.Message = cmp.Or(r.Message, strings.TrimSpace(message))
		}
	}
	if base, ok := object["base_resp"].(map[string]any); ok {
		if message, ok := base["status_msg"].(string); ok {
			r.Message = cmp.Or(r.Message, message)
		}
	}
	for _, key := range []string{"allowed_values", "accepted_values", "valid_values", "supported_values", "choices", "enum", "options"} {
		if values := valuesOf(object[key]); len(values) > 0 && len(r.Accepted) == 0 {
			r.Accepted = values
		}
	}
}

// valuesOf returns the values of a list, or of a text that lists values.
func valuesOf(value any) []string {
	switch v := value.(type) {
	case []any:
		var out []string
		for _, item := range v {
			if text := strings.TrimSpace(fmt.Sprint(item)); text != "" {
				out = append(out, text)
			}
		}
		return out
	case string:
		if quoted := quotedIn(v); len(quoted) > 0 {
			return quoted
		}
		return listIn(v)
	}
	return nil
}

var (
	// fieldNamed finds the request field a message names: parameter 'x', the x field, 'x' is invalid, invalid x.
	fieldNamed = []*regexp.Regexp{
		regexp.MustCompile("(?i)(?:parameter|param|field|argument|property|key)\\s*[:=]?\\s*[`'\"]([\\w.\\[\\]-]+)[`'\"]"),
		regexp.MustCompile("(?i)[`'\"]([\\w.\\[\\]-]+)[`'\"]\\s*(?:parameter|param|field|argument|property)"),
		regexp.MustCompile("(?i)(?:invalid|unsupported|unknown|unrecognized)\\s+(?:value\\s+for\\s+)?[`'\"]?([a-z_][\\w.\\[\\]-]*)[`'\"]?\\s*(?:parameter|param|field|value)?"),
	}
	// acceptedAfter finds where a message starts to list the accepted values.
	acceptedAfter = regexp.MustCompile(`(?i)(one of|supported values?(?: are| is)?|valid values?(?: are| is)?|allowed values?(?: are| is)?|` +
		`accepted values?(?: are| is)?|possible values?(?: are| is)?|available [\w ]{0,20}?(?: are| is)?|expected|must be|should be|` +
		`options are|choose from|choices are|supported [\w ]{0,20}?(?: are| is)|use)\s*[:=]?\s*`)
	quotedValue = regexp.MustCompile("[`'\"“‘]([^`'\"”’\\s,][^`'\"”’]{0,120}?)[`'\"”’]")
	bracketed   = regexp.MustCompile(`^[\[{(]([^\]})]*)[\]})]`)
	ceilingAt   = regexp.MustCompile(`(?i)(?:maximum(?: of| is| allowed)?|max(?:imum)?\.?|at most|up to|limit(?: of| is)?|no more than|` +
		`less than|fewer than|cannot exceed|must not exceed|exceeds?(?: the)?(?: limit| maximum)?(?: of)?|longer than|larger than|greater than)` +
		`\s*[:=]?\s*\(?\s*([0-9][0-9,_]*(?:\.[0-9]+)?)\s*([a-zA-Z]+)?`)
)

// fieldIn returns the request field a message names, empty when it names none.
func fieldIn(message string) string {
	for _, pattern := range fieldNamed {
		if m := pattern.FindStringSubmatch(message); m != nil {
			field := strings.Trim(m[1], ".")
			if field != "" && !slices.Contains([]string{"the", "a", "an", "request", "value", "input"}, strings.ToLower(field)) {
				return field
			}
		}
	}
	return ""
}

// acceptedIn returns the values a message says are accepted: a bracketed list, quoted values, or a list of single words after the phrase
// that introduces them. Nil when the message lists none.
func acceptedIn(message string) []string {
	for _, at := range acceptedAfter.FindAllStringSubmatchIndex(message, -1) {
		rest := message[at[1]:]
		if m := bracketed.FindStringSubmatch(rest); m != nil {
			if quoted := quotedIn(m[1]); len(quoted) > 0 {
				return quoted
			}
			if listed := listIn(m[1]); len(listed) > 0 {
				return listed
			}
		}
		if quoted := quotedRun(rest); len(quoted) > 0 {
			return quoted
		}
		if listed := listIn(sentence(rest)); len(listed) >= 2 {
			return listed
		}
	}
	return nil
}

// quotedIn returns every quoted value in a text.
func quotedIn(text string) []string {
	var out []string
	for _, m := range quotedValue.FindAllStringSubmatch(text, -1) {
		if value := strings.TrimSpace(m[1]); value != "" && !slices.Contains(out, value) {
			out = append(out, value)
		}
	}
	return out
}

// quotedRun returns the quoted values at the start of a text, separated by commas, or, and slashes, stopping at the first other word.
func quotedRun(text string) []string {
	var out []string
	rest := strings.TrimSpace(text)
	for {
		loc := quotedValue.FindStringSubmatchIndex(rest)
		if loc == nil || loc[0] != 0 {
			return out
		}
		if value := strings.TrimSpace(rest[loc[2]:loc[3]]); !slices.Contains(out, value) {
			out = append(out, value)
		}
		rest = strings.TrimSpace(rest[loc[1]:])
		trimmed := strings.TrimLeft(rest, ",;/| ")
		for _, joiner := range []string{"or ", "and "} {
			trimmed = strings.TrimPrefix(trimmed, joiner)
		}
		if trimmed == rest && !strings.HasPrefix(rest, "'") && !strings.HasPrefix(rest, "\"") && !strings.HasPrefix(rest, "`") {
			return out
		}
		rest = strings.TrimSpace(trimmed)
	}
}

// sentence returns a text up to the end of its first sentence: a period, question or exclamation mark followed by a space or the end.
func sentence(text string) string {
	for i, r := range text {
		if (r == '.' || r == '!' || r == '?' || r == '\n') && (i+1 == len(text) || text[i+1] == ' ' || text[i+1] == '\n') {
			return text[:i]
		}
	}
	return text
}

// listIn returns the words of a list separated by commas, or, and slashes. Nil when an entry is not one word.
func listIn(text string) []string {
	parts := regexp.MustCompile(`\s*(?:,|;|\||/|\bor\b|\band\b)\s*`).Split(strings.TrimSpace(text), -1)
	var out []string
	for _, part := range parts {
		part = strings.Trim(strings.TrimSpace(part), "`'\"“”‘’()[]{}")
		if part == "" {
			continue
		}
		if strings.ContainsAny(part, " \t") {
			return nil
		}
		if !slices.Contains(out, part) {
			out = append(out, part)
		}
	}
	return out
}

// ceilingIn returns the first limit a message states and the word after it.
func ceilingIn(message string) (float64, string) {
	m := ceilingAt.FindStringSubmatch(message)
	if m == nil {
		return 0, ""
	}
	n, err := strconv.ParseFloat(strings.NewReplacer(",", "", "_", "").Replace(m[1]), 64)
	if err != nil {
		return 0, ""
	}
	return n, strings.ToLower(m[2])
}

// Bytes returns a limit as bytes, from the unit written after it, and whether the unit is one of size.
func (r Refusal) Bytes() (int64, bool) {
	scale := map[string]float64{"b": 1, "byte": 1, "bytes": 1, "kb": 1 << 10, "kib": 1 << 10, "mb": 1 << 20, "mib": 1 << 20, "gb": 1 << 30,
		"gib": 1 << 30, "megabytes": 1 << 20, "gigabytes": 1 << 30, "kilobytes": 1 << 10}
	factor, ok := scale[r.Unit]
	if !ok || r.Ceiling <= 0 {
		return 0, false
	}
	return int64(r.Ceiling * factor), true
}

// Seconds returns a limit as seconds, from the unit written after it, and whether the unit is one of time.
func (r Refusal) Seconds() (float64, bool) {
	scale := map[string]float64{"s": 1, "sec": 1, "secs": 1, "second": 1, "seconds": 1, "m": 60, "min": 60, "mins": 60, "minute": 60, "minutes": 60,
		"h": 3600, "hour": 3600, "hours": 3600}
	factor, ok := scale[r.Unit]
	if !ok || r.Ceiling <= 0 {
		return 0, false
	}
	return r.Ceiling * factor, true
}

// Characters returns a limit on text length, and whether the unit is characters.
func (r Refusal) Characters() (int, bool) {
	switch r.Unit {
	case "characters", "character", "chars", "char":
		return int(r.Ceiling), r.Ceiling > 0
	}
	return 0, false
}

// Tokens returns a limit in tokens, and whether the unit is tokens.
func (r Refusal) Tokens() (int, bool) {
	switch r.Unit {
	case "tokens", "token":
		return int(r.Ceiling), r.Ceiling > 0
	}
	return 0, false
}
