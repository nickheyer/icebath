package sessions

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Searching manages rebuilding and recovery of full-text search indexes queried by Transcripts.Search.
//
// Queries are sanitized via Sanitize and support implicit AND, "quoted phrases", uppercase AND/OR/NOT operators, and prefix* wildcards.
// Word searches fall back to substring matching (for non-tool/non-cron/non-subagent queries with >=3-char terms) and then AnyTerm OR
// queries; CJK queries use trigram/bigram substring routes or plain-text term matching. Stale or recovering indexes fall back to
// plain-text scans so stored messages remain searchable during rebuilds.
//
// Filters omit rewound rows (unless include_inactive or compacted_in is set), hidden rows, and model-only rows. They support source,
// role, session start range, session ID scope, and profile filtering. Hits include surrounding visible context rows when SearchContext
// is enabled, projected to fields validated by SearchProjection.
type Searching interface {
	// RebuildSearch rebuilds all search indexes from stored messages (one commit per index) and returns the rebuilt count.
	// Skips if another process has the store open or lock acquisition times out, and fails with fault.ErrCorrupt or fault.ErrReplaced on
	// damaged or replaced store files.
	RebuildSearch(ctx context.Context) (int, error)
	// RetrySearchRecovery attempts a non-blocking recovery of deferred index rebuilds, returning true only if indexes are healthy.
	RetrySearchRecovery(ctx context.Context) bool
}

const (
	// MaxSearchQuery caps the query character length processed by Sanitize.
	MaxSearchQuery = 2048
	// ToolContentPrefix caps the tool result character prefix indexed in the word index.
	ToolContentPrefix = 8192
	// DefaultSearchLimit is the default hit count returned when SearchRequest.Limit is zero.
	DefaultSearchLimit = 20
	// NeighbourChars caps the text length of each context neighbor row on a search hit.
	NeighbourChars = 200
	// SnippetChars and SnippetLead control plain-text snippet length and leading context offset before the first match.
	SnippetChars = 120
	SnippetLead  = 40
)

// SearchRequest.Sort values. Empty selects store relevance ranking.
const (
	SearchRelevance = ""
	SearchNewest    = "newest"
	SearchOldest    = "oldest"
)

// hitFields lists valid field names for SearchRequest.Fields in projection order.
var hitFields = []string{"id", "session_id", "role", "snippet", "time", "tool_name", "source", "model", "session_started", "title",
	"context", "superseded"}

// HitFields returns a copy of valid SearchRequest.Fields names in projection order.
func HitFields() []string {
	return slices.Clone(hitFields)
}

// SearchProjection validates fields and returns them deduplicated in HitFields order (or nil if empty).
// Unknown field names fail with an invalid_params refusal listing the sorted invalid names.
func SearchProjection(fields []string) ([]string, error) {
	if len(fields) == 0 {
		return nil, nil
	}
	var unknown []string
	for _, field := range fields {
		if !slices.Contains(hitFields, field) && !slices.Contains(unknown, field) {
			unknown = append(unknown, field)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return nil, fault.Refuse(fault.ReasonInvalidParams, "fields", "unknown hit fields: "+strings.Join(unknown, ", "))
	}
	kept := make([]string, 0, len(fields))
	for _, field := range hitFields {
		if slices.Contains(fields, field) {
			kept = append(kept, field)
		}
	}
	return kept, nil
}

// SearchContext reports whether context neighbor rows should be loaded for request.
func SearchContext(request *sessionsv1.SearchRequest) bool {
	if fields := request.GetFields(); len(fields) > 0 {
		return slices.Contains(fields, "context")
	}
	return request.GetContext()
}

// SearchPage computes limit and offset for request (-1 means unlimited, negative offsets clamp to 0).
func SearchPage(request *sessionsv1.SearchRequest) (limit, offset int) {
	limit, offset = int(request.GetLimit()), max(int(request.GetOffset()), 0)
	switch {
	case request.GetUnlimited() || limit < 0:
		limit = -1
	case limit == 0:
		limit = DefaultSearchLimit
	}
	return limit, offset
}

// Neighbour constructs a hit context neighbor with text truncated to NeighbourChars.
func Neighbour(role sessionsv1.Role, text string) *sessionsv1.Neighbour {
	return &sessionsv1.Neighbour{Role: role, Text: strs.Head(text, NeighbourChars)}
}

// RebuildProgress builds an Indexing proto for a pending rebuild, or nil if total <= 0.
func RebuildProgress(indexed, total int64) *sessionsv1.Indexing {
	if total <= 0 {
		return nil
	}
	return &sessionsv1.Indexing{Indexed: indexed, Total: total, Percent: int32(min(100, indexed*100/total))}
}

// searchSpecial lists characters disallowed outside quoted phrases by the word index.
const searchSpecial = `+{}():"^@/#&|~[]<>,;!?$=\'`

var (
	// quotedPhrase matches balanced double-quoted phrases left-to-right.
	quotedPhrase = regexp.MustCompile(`"[^"]*"`)
	// starRun matches consecutive asterisks to collapse into a single '*'.
	starRun = regexp.MustCompile(`\*+`)
	// compoundTerm matches dot-, underscore-, or dash-joined identifiers to wrap in quotes as phrases.
	compoundTerm = regexp.MustCompile(`(^|[^\p{L}\p{N}_])([\p{L}\p{N}_]+(?:[._-][\p{L}\p{N}_]+)+)`)
)

// operators lists case-sensitive boolean search keywords.
var operators = []string{"AND", "OR", "NOT"}

// cjkRanges covers CJK unified ideographs, symbols, kana, and hangul syllables.
var cjkRanges = [][2]rune{{0x4E00, 0x9FFF}, {0x3400, 0x4DBF}, {0x20000, 0x2A6DF}, {0x3000, 0x303F}, {0x3040, 0x309F}, {0x30A0, 0x30FF},
	{0xAC00, 0xD7AF}}

// Sanitize normalizes query for full-text indexing: truncates to MaxSearchQuery, preserves balanced quoted phrases, replaces special
// characters (and '%' outside CJK queries) with spaces, normalizes prefix wildcards, strips dangling leading/trailing operators, and
// quotes compound identifiers.
func Sanitize(query string) string {
	query = strs.Head(query, MaxSearchQuery)
	var phrases []string
	text := quotedPhrase.ReplaceAllStringFunc(query, func(phrase string) string {
		phrases = append(phrases, phrase)
		return heldPhrase(len(phrases) - 1)
	})
	text = blankRunes(text, func(r rune) bool { return strings.ContainsRune(searchSpecial, r) })
	if strings.ContainsRune(text, '%') && !strings.ContainsFunc(text, IsCJK) {
		text = blankRunes(text, func(r rune) bool { return r == '%' })
	}
	text = dropWordStars(starRun.ReplaceAllString(text, "*"))
	text = dropLeadingOperator(strings.TrimFunc(text, spaced))
	text = dropTrailingOperator(strings.TrimFunc(text, spaced))
	text = compoundTerm.ReplaceAllString(text, `${1}"${2}"`)
	for i, phrase := range phrases {
		text = strings.ReplaceAll(text, heldPhrase(i), phrase)
	}
	return strings.TrimFunc(text, spaced)
}

// AnyTerm rewrites an implicit/explicit AND query with at least two units into an OR query.
// Returns false if fewer than two units exist or if OR/NOT is already present.
func AnyTerm(query string) (string, bool) {
	var units []string
	for _, token := range QueryTokens(Sanitize(query)) {
		switch strings.ToUpper(token) {
		case "OR", "NOT":
			return "", false
		case "AND":
			continue
		}
		units = append(units, token)
	}
	if len(units) < 2 {
		return "", false
	}
	return strings.Join(units, " OR "), true
}

// QueryTokens splits a sanitized query into non-empty quoted phrases and whitespace-delimited tokens.
func QueryTokens(query string) []string {
	var tokens []string
	for at := 0; at < len(query); {
		r, size := utf8.DecodeRuneInString(query[at:])
		if spaced(r) {
			at += size
			continue
		}
		if r == '"' {
			if closing := strings.IndexByte(query[at+1:], '"'); closing > 0 {
				tokens = append(tokens, query[at:at+closing+2])
				at += closing + 2
				continue
			}
		}
		end := at
		for end < len(query) {
			next, width := utf8.DecodeRuneInString(query[end:])
			if spaced(next) {
				break
			}
			end += width
		}
		tokens = append(tokens, query[at:end])
		at = end
	}
	return tokens
}

// QueryWords splits text into non-empty words on Unicode and ASCII separator whitespace.
func QueryWords(text string) []string {
	return strings.FieldsFunc(text, spaced)
}

// IsCJK reports whether r falls within CJK unified ideograph, symbol, kana, or hangul syllable ranges.
func IsCJK(r rune) bool {
	for _, span := range cjkRanges {
		if span[0] <= r && r <= span[1] {
			return true
		}
	}
	return false
}

// heldPhrase returns a placeholder token preserving quoted phrase index during sanitization.
func heldPhrase(index int) string {
	return "\x00Q" + strconv.Itoa(index) + "\x00"
}

// blankRunes replaces every rune matching blank with an ASCII space.
func blankRunes(text string, blank func(r rune) bool) string {
	var out strings.Builder
	start := 0
	for at, r := range text {
		if blank(r) {
			out.WriteString(text[start:at])
			out.WriteByte(' ')
			start = at + utf8.RuneLen(r)
		}
	}
	out.WriteString(text[start:])
	return out.String()
}

// dropWordStars removes '*' characters that appear at the start of text or immediately after whitespace.
func dropWordStars(text string) string {
	var out strings.Builder
	start := 0
	previous := rune(-1)
	for at, r := range text {
		if r == '*' && (previous < 0 || spaced(previous)) {
			out.WriteString(text[start:at])
			start = at + 1
		}
		previous = r
	}
	out.WriteString(text[start:])
	return out.String()
}

// dropLeadingOperator removes a leading boolean operator token if not followed by a word character.
func dropLeadingOperator(text string) string {
	for _, operator := range operators {
		if len(text) < len(operator) || !strings.EqualFold(text[:len(operator)], operator) {
			continue
		}
		rest := text[len(operator):]
		if next, _ := utf8.DecodeRuneInString(rest); rest != "" && wordRune(next) {
			continue
		}
		return strings.TrimLeftFunc(rest, spaced)
	}
	return text
}

// dropTrailingOperator removes a trailing boolean operator token preceded by whitespace.
func dropTrailingOperator(text string) string {
	for _, operator := range operators {
		if len(text) <= len(operator) || !strings.EqualFold(text[len(text)-len(operator):], operator) {
			continue
		}
		before := text[:len(text)-len(operator)]
		if last, _ := utf8.DecodeLastRuneInString(before); !spaced(last) {
			continue
		}
		return strings.TrimRightFunc(before, spaced)
	}
	return text
}

// spaced reports whether r is Unicode whitespace or an ASCII separator (0x1c-0x1f).
func spaced(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

// wordRune reports whether r is a letter, digit, or underscore.
func wordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r)
}
