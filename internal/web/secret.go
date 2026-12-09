package web

import (
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/cases"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// Scheme and authority of an address, then its path: the authority (group 1) ends at a /, ? or #, a backslash staying in it as a URL
// parser reads it, and the path ends at a ? or #. An address of another shape has no path a word slug is excused in
var urlHead = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.\-]*://([^/?#]*)[^?#]*`)

var (
	// One chunk of a word slug: a lowercase word of 2 to 20 letters or a number of 2 to 4 digits
	wordChunk = regexp.MustCompile(`^(?:[a-z]{2,20}|[0-9]{2,4})$`)
	// The file extension a word slug may end its path segment with
	extension = regexp.MustCompile(`^[a-z0-9]{1,5}$`)
)

// The separators of a slug and of a held value, which neither is compared with
var separators = strings.NewReplacer("-", "", "_", "", ".", "")

const (
	// A held value shorter than this once folded is too common a string to match on
	heldLeast = 8
	// A longer held value matches on any run of this many of its characters, so a slug carrying only part of a key still refuses
	heldWindow = 12
)

// Whether the URL, as written or percent decoded, carries what looks like an API key or token. Every token shape the redaction knows, built
// in or registered, refuses it wherever it matches, scheme, host, query and fragment included. The one match excused is one of the generic
// sk- shape that is a slug of lowercase words inside one path segment, such as /sk-hynix-to-build-new-fab of a news article, overlaps no
// match of another shape, glued ones included, and holds no secret the profile has
func CarriesSecret(cfg *config.Config, url string) bool {
	h := &held{cfg: cfg}
	if carries(url, h) {
		return true
	}
	// A form that decodes to itself gets the same answer
	decoded := unquote(url)
	return decoded != url && carries(decoded, h)
}

// Whether one form of an address carries a secret: some token shape matches in it and that match is no excused word slug
func carries(form string, h *held) bool {
	matches := redact.Prefixed(form)
	if len(matches) == 0 {
		return false
	}
	head := urlHead.FindStringSubmatchIndex(form)
	if head == nil {
		return true
	}
	lo, hi := head[3], head[1]
	for _, m := range matches {
		token := form[m[0]:m[1]]
		if m[0] < lo || m[1] > hi || !slug(token, form[m[1]:min(m[1]+1, len(form))]) || !redact.Generic(token) {
			return true
		}
	}
	// Every other shape in one scan of the whole form, so a match sees the text around it, and the furthest end among the first i+1 of
	// them, so one search tells whether any overlaps a slug however long a glued match before it is
	starts, ends := redact.Strict(form)
	reach := make([]int, len(ends))
	for i, end := range ends {
		reach[i] = end
		if i > 0 {
			reach[i] = max(end, reach[i-1])
		}
	}
	for _, m := range matches {
		if before := sort.SearchInts(starts, m[1]); before > 0 && reach[before-1] > m[0] {
			return true
		}
	}
	// Read last, so the profile's secrets are only gathered for an address whose every match is a real slug
	for _, m := range matches {
		if h.in(form[m[0]:m[1]]) {
			return true
		}
	}
	return false
}

// Whether the token is a word slug confined to one path segment: without a dot, or with one file extension of 1 to 5 lowercase letters or
// digits that ends the segment, which after, the character past the token, tells
func slug(token, after string) bool {
	dot := strings.LastIndexByte(token, '.')
	if dot < 0 {
		return wordy(token)
	}
	base := token[:dot]
	return !strings.Contains(base, ".") && (after == "" || after == "/" || after == "?" || after == "#") &&
		extension.MatchString(token[dot+1:]) && wordy(base)
}

// Whether the body past the first three characters, sk-, reads as words: two or more chunks between the separators - _ and ., each a
// lowercase word or a short number, one of them a word of 3 or more letters, such as hynix-earnings-2026-12-04. A run without separators, a
// chunk mixing letters and digits or holding a capital, a body of numbers only and chunks of one character are key material. A key someone
// chose to spell as words reads as a slug too, which the secrets the profile holds refuse
func wordy(token string) bool {
	runes := []rune(token)
	if len(runes) <= 3 {
		return false
	}
	chunks := strings.FieldsFunc(string(runes[3:]), func(r rune) bool { return r == '-' || r == '_' || r == '.' })
	if len(chunks) < 2 {
		return false
	}
	word := false
	for _, chunk := range chunks {
		if !wordChunk.MatchString(chunk) {
			return false
		}
		word = word || len(chunk) >= 3 && 'a' <= chunk[0] && chunk[0] <= 'z'
	}
	return word
}

// Text without the separators - _ and ., its case folded the way Unicode folds it, the form a held value and a slug are compared in
func fold(text string) string {
	return cases.Fold().String(separators.Replace(text))
}

// The secret values the profile holds, folded: those the vault filled, those its secret stores applied, and each variable of the profile the
// redaction would register as a secret. Gathered the first time a slug is checked, once for both forms of an address
type held struct {
	cfg   *config.Config
	built bool
	// Values shorter than heldWindow, each matched whole
	short []string
	// Every run of heldWindow characters of the longer values
	windows map[string]bool
}

// Whether the token carries a held value, or a run of heldWindow characters of a longer one
func (h *held) in(token string) bool {
	if !h.built {
		h.build()
	}
	text := fold(token)
	for _, value := range h.short {
		if strings.Contains(text, value) {
			return true
		}
	}
	if len(h.windows) == 0 {
		return false
	}
	runes := []rune(text)
	for i := 0; i+heldWindow <= len(runes); i++ {
		if h.windows[string(runes[i:i+heldWindow])] {
			return true
		}
	}
	return false
}

// Gathers the held values: the vault's fills of the profile, the values its secret stores applied, then every variable of every place the
// profile reads them that the redaction would register
func (h *held) build() {
	h.built = true
	profile := h.cfg.Profile()
	values := slices.Concat(redact.FilledOf(profile), redact.Sources(profile))
	for _, items := range envItems(h.cfg) {
		for name, value := range items {
			if redact.Worth(name, value, redact.Least) {
				values = append(values, value)
			}
		}
	}
	h.windows = map[string]bool{}
	seen := map[string]bool{}
	for _, value := range values {
		folded := fold(value)
		runes := []rune(folded)
		if len(runes) < heldLeast || seen[folded] {
			continue
		}
		seen[folded] = true
		if len(runes) < heldWindow {
			h.short = append(h.short, folded)
			continue
		}
		for i := 0; i+heldWindow <= len(runes); i++ {
			h.windows[string(runes[i:i+heldWindow])] = true
		}
	}
}

// Variables of the profile, one map for each place it reads them and never merged by name: this process's, its .env, the files beside it,
// the administrator's .env, and all of them as its secret stores leave them. A value one place shadows under a name another sets stays held,
// since a tool may read either
func envItems(cfg *config.Config) []map[string]string {
	over, fill := cfg.Layers()
	return []map[string]string{config.Process(), cfg.Dotenv(), over, fill, cfg.ManagedEnv(), cfg.Environ()}
}

// Text with its percent escapes decoded as Python's urllib.parse.unquote decodes them: in each run of ASCII characters the valid escapes
// become bytes, read as UTF-8 with one replacement character for each piece that is no character. A malformed escape, a + and text outside
// ASCII stay as written
func unquote(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		ascii := s[i] < utf8.RuneSelf
		j := i + 1
		for j < len(s) && (s[j] < utf8.RuneSelf) == ascii {
			j++
		}
		if ascii {
			unescape(&b, s[i:j])
		} else {
			b.WriteString(s[i:j])
		}
		i = j
	}
	return b.String()
}

// Writes a run of ASCII text with each valid percent escape decoded to its byte, the bytes read as UTF-8
func unescape(b *strings.Builder, run string) {
	raw := make([]byte, 0, len(run))
	for i := 0; i < len(run); i++ {
		if run[i] == '%' && i+2 < len(run) {
			high, okHigh := hexDigit(run[i+1])
			low, okLow := hexDigit(run[i+2])
			if okHigh && okLow {
				raw = append(raw, high<<4|low)
				i += 2
				continue
			}
		}
		raw = append(raw, run[i])
	}
	for len(raw) > 0 {
		r, size := utf8.DecodeRune(raw)
		if r == utf8.RuneError && size <= 1 {
			b.WriteRune(utf8.RuneError)
			raw = raw[subpart(raw):]
			continue
		}
		b.Write(raw[:size])
		raw = raw[size:]
	}
}

// Value of a hexadecimal digit, false for another byte
func hexDigit(c byte) (byte, bool) {
	switch {
	case '0' <= c && c <= '9':
		return c - '0', true
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10, true
	case 'A' <= c && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// Bytes at the start of p that one replacement character stands for, p starting with no UTF-8 character: the longest start of a well formed
// sequence there, at least one byte, as Python's decoder replaces them
func subpart(p []byte) int {
	lo, hi := byte(0x80), byte(0xbf)
	need := 0
	switch c := p[0]; {
	case 0xc2 <= c && c <= 0xdf:
		need = 1
	case c == 0xe0:
		need, lo = 2, 0xa0
	case 0xe1 <= c && c <= 0xec, c == 0xee, c == 0xef:
		need = 2
	case c == 0xed:
		need, hi = 2, 0x9f
	case c == 0xf0:
		need, lo = 3, 0x90
	case 0xf1 <= c && c <= 0xf3:
		need = 3
	case c == 0xf4:
		need, hi = 3, 0x8f
	}
	n := 1
	for n <= need && n < len(p) && lo <= p[n] && p[n] <= hi {
		n, lo, hi = n+1, 0x80, 0xbf
	}
	return n
}
