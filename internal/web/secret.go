package web

import (
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"golang.org/x/text/cases"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// urlHead matches the scheme, authority (group 1), and path of a URL.
var urlHead = lazyRegexp(`^[A-Za-z][A-Za-z0-9+.\-]*://([^/?#]*)[^?#]*`)

var (
	// wordChunk matches a lowercase word (2-20 letters) or short number (2-4 digits) in a slug.
	wordChunk = lazyRegexp(`^(?:[a-z]{2,20}|[0-9]{2,4})$`)
	// extension matches a trailing file extension on a word slug.
	extension = lazyRegexp(`^[a-z0-9]{1,5}$`)
)

// separators strips slug and secret delimiters before substring comparison.
var separators = sync.OnceValue(func() *strings.Replacer { return strings.NewReplacer("-", "", "_", "", ".", "") })

const (
	// heldLeast is the minimum folded length for matching a stored secret.
	heldLeast = 8
	// heldWindow is the sliding-window length used to match substrings of longer stored secrets.
	heldWindow = 12
)

// CarriesSecret reports whether url (raw or percent-decoded) contains an API key or token. Generic sk- lowercase word slugs in
// a single path segment are allowed unless they overlap a strict pattern or match a stored profile secret.
func CarriesSecret(cfg *config.Config, url string) bool {
	h := &held{cfg: cfg}
	if carries(url, h) {
		return true
	}
	// Skip re-checking if decoding yields the same string.
	decoded := unquote(url)
	return decoded != url && carries(decoded, h)
}

// carries reports whether a single URL form contains an unexcused secret match.
func carries(form string, h *held) bool {
	matches := redact.Prefixed(form)
	if len(matches) == 0 {
		return false
	}
	head := urlHead().FindStringSubmatchIndex(form)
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
	// Scan all strict patterns once and track prefix max-ends to detect overlaps in O(log n).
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
	// Load stored profile secrets last so they are checked only when every match looks like a word slug.
	for _, m := range matches {
		if h.in(form[m[0]:m[1]]) {
			return true
		}
	}
	return false
}

// slug reports whether token is a lowercase word slug confined to one path segment (optionally with one file extension).
func slug(token, after string) bool {
	dot := strings.LastIndexByte(token, '.')
	if dot < 0 {
		return wordy(token)
	}
	base := token[:dot]
	return !strings.Contains(base, ".") && (after == "" || after == "/" || after == "?" || after == "#") &&
		extension().MatchString(token[dot+1:]) && wordy(base)
}

// wordy reports whether the body after "sk-" consists of at least two lowercase-word or short-number segments.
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
	chunkPattern := wordChunk()
	for _, chunk := range chunks {
		if !chunkPattern.MatchString(chunk) {
			return false
		}
		word = word || len(chunk) >= 3 && 'a' <= chunk[0] && chunk[0] <= 'z'
	}
	return word
}

// fold removes delimiters and applies Unicode case folding for secret comparison.
func fold(text string) string {
	return cases.Fold().String(separators().Replace(text))
}

// held indexes folded profile secrets (vault fills, secret sources, and env vars) on first use.
type held struct {
	cfg   *config.Config
	built bool
	// Values shorter than heldWindow, matched in full
	short []string
	// heldWindow-character substrings of longer secret values
	windows map[string]bool
}

// in reports whether token contains a stored profile secret or a heldWindow-length slice of one.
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

// build collects and indexes secrets from the vault, secret stores, and environment layers.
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

// envItems returns each profile environment layer separately so shadowed secrets remain protected.
func envItems(cfg *config.Config) []map[string]string {
	over, fill := cfg.Layers()
	return []map[string]string{config.Process(), cfg.Dotenv(), over, fill, cfg.ManagedEnv(), cfg.Environ()}
}

// unquote percent-decodes ASCII runs like Python's urllib.parse.unquote, leaving "+" and non-ASCII bytes unchanged.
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

// unescape percent-decodes an ASCII run and normalizes invalid UTF-8 sequences.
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

// hexDigit returns the numeric value of a hexadecimal ASCII byte.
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

// subpart returns the byte length of the invalid UTF-8 prefix replaced by a single U+FFFD.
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
