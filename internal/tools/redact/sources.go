package redact

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Secret-source registration: tracks exact secret values from password managers or commands per profile,
// scrubbing them from all profile outputs regardless of redaction toggle.
// Each publisher owns its own origin key. Republishing replaces it and an empty map removes it.
const (
	// Marker replacing secret-source values.
	SourceMark = "«redacted:secret-source»"
	// Default origin key for profile secret sources. Other publishers (e.g., sudo passwords) use separate keys.
	SourcesOrigin = "secret-sources"
	// Minimum length for published values to avoid masking common short words or numbers.
	Least = 8
	// Minimum length allowed for publishers that guarantee values are credentials (e.g., sudo passwords).
	KnownLeast = 4
)

// Value pairs a secret text with its replacement marker.
type Value struct{ Text, Mark string }

// Exact forms of published values keyed by [profile, origin], sorted longest first.
// Sequence numbers ensure only the latest publish lands and preserve registration order across publishers.
// Publish makes the three maps together on its first write.
var published struct {
	mu     sync.Mutex
	values map[[2]string][]string
	newest map[[2]string]uint64
	placed map[[2]string]uint64
	count  uint64
}

var (
	// Plain word or lowercase hostname, treated as non-secret config under secret-named keys (e.g., AUTH_MODE=password).
	plainWord = compiled(`^(?:[A-Za-z][a-z]*|[a-z0-9-]+(?:\.[a-z0-9-]+)+)$`)
	// PEM key body line (>=16 base64 characters).
	secretLine = compiled(`^[A-Za-z0-9+/=]{16,}$`)
)

// PEM header prefix triggering line-by-line key body extraction.
const pemArmor = "-----BEGIN "

// Publish replaces the secret set registered by origin for profile. An empty map removes it.
// Values meeting Worth(..., max(KnownLeast, least)) are expanded into printed variants (JSON, joined lines, PEM body lines).
func Publish(profile, origin string, values map[string]string, least int) {
	key := [2]string{profile, origin}
	published.mu.Lock()
	published.count++
	mine := published.count
	if len(values) == 0 {
		delete(published.values, key)
		delete(published.newest, key)
		delete(published.placed, key)
		published.mu.Unlock()
		return
	}
	if published.values == nil {
		published.values, published.newest, published.placed = map[[2]string][]string{}, map[[2]string]uint64{}, map[[2]string]uint64{}
	}
	published.newest[key] = mine
	published.mu.Unlock()
	forms := exactForms(values, max(KnownLeast, least))
	published.mu.Lock()
	defer published.mu.Unlock()
	if published.newest[key] != mine {
		return
	}
	delete(published.newest, key)
	if len(forms) == 0 {
		delete(published.values, key)
		delete(published.placed, key)
		return
	}
	if _, held := published.values[key]; !held {
		published.placed[key] = mine
	}
	published.values[key] = forms
}

// Sources returns all registered exact forms for profile, sorted longest first with registration-order ties preserved.
func Sources(profile string) []string {
	published.mu.Lock()
	var keys [][2]string
	for key := range published.values {
		if key[0] == profile {
			keys = append(keys, key)
		}
	}
	slices.SortFunc(keys, inPlace)
	var out []string
	for _, key := range keys {
		out = append(out, published.values[key]...)
	}
	published.mu.Unlock()
	if len(keys) > 1 {
		longestFirst(out)
	}
	return out
}

// inPlace orders two [profile, origin] keys by initial registration time. Caller must lock published.mu.
func inPlace(a, b [2]string) int {
	return cmp.Compare(published.placed[a], published.placed[b])
}

// sourcesAny returns all registered exact forms across all profiles, sorted longest first.
func sourcesAny() []string {
	published.mu.Lock()
	keys := slices.Collect(maps.Keys(published.values))
	slices.SortFunc(keys, inPlace)
	var out []string
	for _, key := range keys {
		out = append(out, published.values[key]...)
	}
	published.mu.Unlock()
	longestFirst(out)
	return out
}

// Held returns vault-filled and secret-source values for profile with their markers, merged longest first.
func Held(profile string) []Value {
	vault, sources := FilledOf(profile), Sources(profile)
	out := make([]Value, 0, len(vault)+len(sources))
	for _, v := range vault {
		out = append(out, Value{Text: v, Mark: filledMark})
	}
	for _, v := range sources {
		out = append(out, Value{Text: v, Mark: SourceMark})
	}
	if len(vault) > 0 && len(sources) > 0 {
		slices.SortStableFunc(out, func(a, b Value) int {
			return utf8.RuneCountInString(b.Text) - utf8.RuneCountInString(a.Text)
		})
	}
	return out
}

// Worth reports whether value under name is worth global scrubbing (>= least trimmed runes, and multiline,
// credential-shaped, password-named, or secret-named with a non-word/non-host value).
func Worth(name, value string, least int) bool {
	stripped := strings.TrimFunc(value, strs.Space)
	if utf8.RuneCountInString(stripped) < least {
		return false
	}
	if strings.Contains(stripped, "\n") || Shapes(stripped, Mode{Force: true}) != stripped {
		return true
	}
	if passwordKey(name) || gluedEnv(name) {
		return true
	}
	return SecretKey(name) && !plainWord().MatchString(stripped)
}

// exactForms expands worthy values into exact, trimmed, JSON-escaped/unescaped, joined-line, and PEM body-line variants.
func exactForms(values map[string]string, least int) []string {
	names := slices.Sorted(maps.Keys(values))
	seen := map[string]bool{}
	var out []string
	add := func(form string) {
		if form != "" && !seen[form] {
			seen[form] = true
			out = append(out, form)
		}
	}
	for _, name := range names {
		value := values[name]
		if !Worth(name, value, least) {
			continue
		}
		add(value)
		add(strings.TrimFunc(value, strs.Space))
		add(jsonText(value, true))
		add(jsonText(value, false))
		for _, fragment := range fragments(value) {
			add(fragment)
		}
	}
	longestFirst(out)
	return out
}

// fragments extracts newline-joined variants (if >= 2*Least runes) and PEM base64 body lines from value.
func fragments(value string) []string {
	var out []string
	if strings.ContainsAny(value, "\r\n") {
		if joined := strings.NewReplacer("\r", "", "\n", "").Replace(value); utf8.RuneCountInString(joined) >= Least*2 {
			out = append(out, joined)
		}
	}
	for _, text := range pemTexts(value) {
		for _, line := range strings.FieldsFunc(text, lineBreak) {
			if line = strings.TrimFunc(line, strs.Space); secretLine().MatchString(line) {
				out = append(out, line)
			}
		}
	}
	return out
}

// lineBreak reports whether r terminates a line per Python str.splitlines.
func lineBreak(r rune) bool {
	switch r {
	case '\n', '\r', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
		return true
	}
	return false
}

// pemTexts returns value and any decoded JSON string fields containing PEM headers (expanding literal "\n" escapes).
func pemTexts(value string) []string {
	if !strings.Contains(value, pemArmor) {
		return nil
	}
	texts := []string{value}
	if !strings.Contains(value, `\n`) {
		return texts
	}
	var stack []any
	if decoded, ok := pyJSON(value); ok {
		stack = append(stack, decoded)
	} else {
		stack = append(stack, strings.ReplaceAll(value, `\n`, "\n"))
	}
	for len(stack) > 0 {
		item := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		switch v := item.(type) {
		case map[string]any:
			for _, name := range slices.Sorted(maps.Keys(v)) {
				stack = append(stack, v[name])
			}
		case []any:
			stack = append(stack, v...)
		case string:
			if !strings.Contains(v, pemArmor) {
				continue
			}
			texts = append(texts, v)
			if strings.Contains(v, `\n`) {
				texts = append(texts, strings.ReplaceAll(strings.ReplaceAll(v, `\r\n`, "\n"), `\n`, "\n"))
			}
		}
	}
	return texts
}

// pyJSON decodes a single JSON value using Python json.loads semantics (supporting arbitrary-size numbers and bare NaN/Infinity/-Infinity).
func pyJSON(text string) (any, bool) {
	text = pyConstants(text)
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var decoded any
	if decoder.Decode(&decoded) != nil || strings.Trim(text[decoder.InputOffset():], " \t\n\r") != "" {
		return nil, false
	}
	return decoded, true
}

// pyConstants replaces unquoted NaN, Infinity, and -Infinity tokens with null while preserving JSON strings intact.
func pyConstants(text string) string {
	if !strings.Contains(text, "NaN") && !strings.Contains(text, "Infinity") {
		return text
	}
	var b strings.Builder
	quoted := false
	for i := 0; i < len(text); i++ {
		c := text[i]
		if quoted {
			b.WriteByte(c)
			if c == '\\' && i+1 < len(text) {
				i++
				b.WriteByte(text[i])
			} else if c == '"' {
				quoted = false
			}
			continue
		}
		word := ""
		for _, constant := range []string{"-Infinity", "Infinity", "NaN"} {
			if strings.HasPrefix(text[i:], constant) {
				word = constant
				break
			}
		}
		if word == "" {
			quoted = c == '"'
			b.WriteByte(c)
			continue
		}
		b.WriteString("null")
		i += len(word) - 1
	}
	return b.String()
}

// longestFirst stably sorts values by descending rune count.
func longestFirst(values []string) {
	slices.SortStableFunc(values, func(a, b string) int { return utf8.RuneCountInString(b) - utf8.RuneCountInString(a) })
}

// forgetSources removes all secret sets registered for profile.
func forgetSources(profile string) {
	published.mu.Lock()
	defer published.mu.Unlock()
	for key := range published.values {
		if key[0] == profile {
			delete(published.values, key)
			delete(published.placed, key)
		}
	}
	for key := range published.newest {
		if key[0] == profile {
			delete(published.newest, key)
		}
	}
}

// renameSources moves all secret sets from old to renamed, merging duplicates if renamed already has entries.
func renameSources(old, renamed string) {
	if old == renamed {
		return
	}
	published.mu.Lock()
	defer published.mu.Unlock()
	for key, values := range published.values {
		if key[0] != old {
			continue
		}
		moved := [2]string{renamed, key[1]}
		joined := slices.Clone(published.values[moved])
		if _, held := published.values[moved]; !held {
			published.placed[moved] = published.placed[key]
		}
		for _, v := range values {
			if !slices.Contains(joined, v) {
				joined = append(joined, v)
			}
		}
		longestFirst(joined)
		published.values[moved] = joined
		delete(published.values, key)
		delete(published.placed, key)
	}
	for key := range published.newest {
		if key[0] == old {
			delete(published.newest, key)
		}
	}
}
