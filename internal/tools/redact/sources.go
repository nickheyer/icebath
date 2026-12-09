package redact

import (
	"cmp"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Values a secret source applied for a profile, such as a field of a password manager or the output of a command, have no shape the
// patterns know, so each publisher hands them over and every text of that profile is scrubbed of them by exact value, whatever the
// profile's redaction switch says. A publisher owns its own set: publishing again replaces it, and an empty map takes it away
const (
	// What a value a secret source applied shows as where it stands in a text
	SourceMark = "«redacted:secret-source»"
	// Publisher the secret sources of a profile publish under; another publisher, such as the terminal handing a password to sudo, names
	// its own so a fresh pull of the sources never takes its values away
	SourcesOrigin = "secret-sources"
	// Fewest characters a published value needs before it is scrubbed: a shorter one is too often a word or a number of ordinary text
	Least = 8
	// Fewest characters a publisher that knows its values are credentials, such as a password typed for sudo, may lower that to
	KnownLeast = 4
)

// A value held for a profile and the mark it is replaced with in a text
type Value struct{ Text, Mark string }

// Exact forms of the published values, by profile and publisher, each set longest first. Only the newest publish of a set lands: a
// publish takes a number when it starts, and its forms replace the set only while that number is still the newest of the set. A set
// keeps the number of the publish that first registered it while it stays registered, so the sets of a profile are read in the order
// they came, as values of one length from two publishers are replaced in that order
var published = struct {
	mu     sync.Mutex
	values map[[2]string][]string
	newest map[[2]string]uint64
	placed map[[2]string]uint64
	count  uint64
}{values: map[[2]string][]string{}, newest: map[[2]string]uint64{}, placed: map[[2]string]uint64{}}

var (
	// A single word or a lowercase host name, which under a secret name is a setting about credentials rather than one: AUTH_MODE=password,
	// AUTH_HOST=auth-server-01.example.com
	plainWord = regexp.MustCompile(`^(?:[A-Za-z][a-z]*|[a-z0-9-]+(?:\.[a-z0-9-]+)+)$`)
	// A line of a key body: base64 material only, sixteen characters or more
	secretLine = regexp.MustCompile(`^[A-Za-z0-9+/=]{16,}$`)
)

// What opens the armor of a PEM block, whose body lines a value registers one by one
const pemArmor = "-----BEGIN "

// Replaces the values the publisher applied for the profile, by the name each was applied under; an empty map takes them away, as when a
// source is revoked or no longer supplies them. A value registers when it is worth scrubbing everywhere (see Worth), with the forms a
// tool may print it in; least is the fewest characters one needs, raised to KnownLeast when it is lower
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

// Every exact form registered for the profile by every publisher, longest first, values of one length in the order their sets came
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

// Orders two registered sets by when each was first registered. Called under the lock of published
func inPlace(a, b [2]string) int {
	return cmp.Compare(published.placed[a], published.placed[b])
}

// Every exact form registered for any profile, longest first, for a text that belongs to no profile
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

// Every value held for the profile with the mark it is replaced with: the values the vault filled, then those secret sources applied,
// merged longest first so no value is cut by a shorter one it holds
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

// Whether a value applied under the name is worth scrubbing from every later text of its profile: at least least characters once its
// blanks are trimmed, and then multi-line (keys, certificates, service account files), shaped like a credential the patterns mask, named
// as a password, or named as a secret and holding more than a plain word or host name. A bulk source also supplies ordinary settings,
// such as a region or a folder, which must never become a scrub of every text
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
	return SecretKey(name) && !plainWord.MatchString(stripped)
}

// Exact forms of the values worth registering, longest first: each value as given and trimmed, as JSON writes it with and without its
// non-ASCII characters escaped, joined across its line breaks, and each body line of a key it holds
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

// Pieces of a multi-line value a tool may print apart from the rest: the value with its line breaks taken out, as a text input or tr -d
// leaves it, when that is long enough not to be a word, and each line of key material of every PEM block it holds
func fragments(value string) []string {
	var out []string
	if strings.ContainsAny(value, "\r\n") {
		if joined := strings.NewReplacer("\r", "", "\n", "").Replace(value); utf8.RuneCountInString(joined) >= Least*2 {
			out = append(out, joined)
		}
	}
	for _, text := range pemTexts(value) {
		for _, line := range strings.FieldsFunc(text, lineBreak) {
			if line = strings.TrimFunc(line, strs.Space); secretLine.MatchString(line) {
				out = append(out, line)
			}
		}
	}
	return out
}

// Whether a character ends a line as Python's splitlines reads lines
func lineBreak(r rune) bool {
	switch r {
	case '\n', '\r', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
		return true
	}
	return false
}

// Every text of the value that holds a PEM block: the value itself, and when it is JSON with escaped line breaks, such as a service
// account file, each string inside it that holds one, also with those escapes read as line breaks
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

// What the text reads as when Python's json.loads reads it: one JSON value between JSON blanks, a number of any size and the bare NaN,
// Infinity and -Infinity it takes as numbers included, those read as null since only the texts of the value are looked at; false when it
// reads as none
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

// The text with each NaN, Infinity and -Infinity outside its JSON strings written as null, the strings kept byte for byte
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

// Sorts values longest first by characters, keeping the order of those of one length, so no value is cut by a shorter one it holds
func longestFirst(values []string) {
	slices.SortStableFunc(values, func(a, b string) int { return utf8.RuneCountInString(b) - utf8.RuneCountInString(a) })
}

// Drops every set of values the profile's publishers registered, as the profile is deleted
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

// Moves every set of values the profile's publishers registered to its new name, joining a set the new name already has, as the profile is
// renamed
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
