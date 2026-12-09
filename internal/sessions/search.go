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

// Searching rebuilds and recovers the search indexes that Transcripts.Search reads. Transcripts.Search answers a query and
// Transcripts.Indexing reports a pending rebuild, in the shape RebuildProgress gives.
//
// The query is the text a user typed, in the search syntax: words that must all match, "quoted phrases", the operators AND, OR and NOT
// in capitals (adjacent words bind tightest, then NOT, AND and OR) and prefix*. Every route reads the query as Sanitize cleans it. Blank
// text, text that Sanitize leaves empty, and text that the cleaned syntax still rejects (a OR NOT b, -quick, quick., a NUL) match
// nothing, with no retry.
//
// Routes. A word matches whole words of a message's text, tool name or tool call JSON, without regard to case or Latin accents, and an
// underscore splits words. A tool result counts only up to its first ToolContentPrefix characters. When that finds nothing, and the
// query has no CJK text and no tool role filter, a query whose words all have three characters or more is tried again with each word as
// a part of a word, over rows that are not tool rows and not in cron or subagent sessions, and then an implicit AND query of two units or
// more is tried again as AnyTerm gives it. Each retry keeps the filters, the order, the limit and the offset, so an offset past the end of
// a smaller result reaches the next retry. A tool role filter scans the stored rows as plain text: the words of one OR group must all
// appear, AND is ignored, NOT leaves out rows with the next word, quotes and stars are taken off each word, and the match ignores ASCII
// case over the text, the tool name and the tool call JSON. CJK text whose CJK words all have three CJK characters or more, with no filter
// that reaches rows the substring index leaves out (the tool role, the cron and subagent sources), matches parts of words combined by the
// operators. A store that indexes pairs of CJK characters also matches a query whose words are all runs of two CJK letters or more by
// their pairs, combined by the operators, when that finds anything. Other CJK text matches when any one word appears as
// plain text, with operators ignored and a trailing star dropped. While an index is stale or damaged the store answers from the stored
// rows as plain text and retries AnyTerm on a miss of text without CJK, and while a rebuild is pending it adds plain text hits from the
// rows the rebuild has not reached, so no stored message goes missing during upkeep.
//
// Filters, on every route. Rewound rows (neither active nor folded by compaction) are left out unless the request sets include_inactive.
// A row hidden from the user, and a row only the model reads, never matches. Sources keeps the sessions of those sources when it lists
// any, and source_scope, when the request sets it, keeps the sessions of its names, so a set scope with no names matches nothing.
// Exclude_sources drops sessions of those sources, roles keeps rows of those roles when it lists any, after (inclusive) and before
// (exclusive) bound the start of the owning session, and the sessions scope, when set, keeps rows of its ids, so a set scope with no ids
// matches nothing. Compacted_in keeps only the rows of that session that left its live transcript, in place of the rewound filter: rows
// folded by compaction, and a superseded original (a rewound row with an active or folded copy of the same message uid that holds other
// text), where a tool result cut at compaction keeps its only full text. Profile keeps the sessions of that profile.
//
// Order. SearchNewest and SearchOldest order by message time. Equal times go by relevance on the word and substring routes, by message
// id in the same direction on the tool role route, and in no set order on the CJK any word route. SearchRelevance is the store's own
// rank, the tool role route orders newest first for it, and the CJK any word route always orders newest first. SearchPage gives the
// limit and offset, which apply after ordering.
//
// Hits. A hit carries the row id, the session id, the role, the snippet, the time, the tool name, the source, model and start of its
// session, the session title, whether it is a superseded original, and its context when SearchContext says the request reads it: the
// row its session shows at the next lower place, the row itself, and the row shown at the next higher place, where a place is a display
// slot and the row shown at it is the one the shown-row rule picks, so a row taken back or one only the model reads is never a neighbour.
// Each is as Neighbour gives it, and a row with media and no text reads [multimodal content]. A word or substring snippet is an excerpt
// of the matched field with each match between >>> and <<< and ... where text was cut. An any word or tool role snippet is SnippetChars
// characters of the text, starting SnippetLead characters before the first case sensitive occurrence of the first matching word, or at the
// start when it does not occur, without markers. SearchProjection checks the fields a request names, and the hit keeps only those.
type Searching interface {
	// RebuildSearch rebuilds every search index of the store from the stored messages, each index in its own commit, and returns how
	// many it rebuilt. Two processes never rebuild one store at once: a call that does not get the rebuild lock within a bounded wait
	// returns 0 without touching the indexes, and so does a call while another process holds the store open. An index that fails to
	// rebuild is logged and not counted, so a read-only store returns 0. A pending rebuild stays pending. Indexes the store set aside after
	// damage are made again whole, attached and filled, and count as rebuilt. A damaged store file fails with fault.ErrCorrupt, and a store
	// file that another file replaced fails with fault.ErrReplaced
	RebuildSearch(ctx context.Context) (int, error)
	// RetrySearchRecovery makes one attempt, which never waits, to finish the index recovery that the store put off when it opened. It
	// reports true only when the indexes were rebuilt and serve searches again. It reports false when nothing was put off, inside the
	// backoff window, which starts over when the set of other processes that hold the store changes, when another process holds the
	// rebuild lock, on a read-only or quarantined store, and when the attempt fails. It never fails
	RetrySearchRecovery(ctx context.Context) bool
}

const (
	// MaxSearchQuery is the most characters of query text a search reads. Sanitize cuts the rest before it cleans the text
	MaxSearchQuery = 2048
	// ToolContentPrefix is how many characters of a tool result the word index covers. Only a scan finds the rest of a long result
	ToolContentPrefix = 8192
	// DefaultSearchLimit is how many hits a search returns when the request sets no limit
	DefaultSearchLimit = 20
	// NeighbourChars is how many characters of its text each row of a hit's context keeps
	NeighbourChars = 200
	// SnippetChars and SnippetLead shape the snippet of an any word or tool role hit: that many characters of the text, starting that
	// many characters before the first occurrence of the first matching word
	SnippetChars = 120
	SnippetLead  = 40
)

// SearchRequest.Sort holds one of these orders. SearchRelevance, the empty value, is the store's own rank.
const (
	SearchRelevance = ""
	SearchNewest    = "newest"
	SearchOldest    = "oldest"
)

// hitFields lists the hit fields a search request may name in fields, in the order a projection keeps them
var hitFields = []string{"id", "session_id", "role", "snippet", "time", "tool_name", "source", "model", "session_started", "title",
	"context", "superseded"}

// HitFields returns the names of the hit fields a search request may name in fields, in the order a projection keeps them.
func HitFields() []string {
	return slices.Clone(hitFields)
}

// SearchProjection checks the fields a search request names and returns them in HitFields order, each once. A request that names none
// gives nil, which keeps every field. A name that is not a hit field refuses the request with the reason invalid_params, before the store
// reads the query, and the detail lists the unknown names in sorted order.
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

// SearchContext reports whether a search reads the context of its hits: when the request names fields, only when they include context,
// and otherwise when the request sets context.
func SearchContext(request *sessionsv1.SearchRequest) bool {
	if fields := request.GetFields(); len(fields) > 0 {
		return slices.Contains(fields, "context")
	}
	return request.GetContext()
}

// SearchPage returns the limit and the offset a search applies after ordering. A request that sets unlimited or a negative limit gets
// every hit, which the limit -1 gives, and a request that sets no limit gets DefaultSearchLimit hits. A negative offset is zero.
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

// Neighbour returns one row of a hit's context: its role, and its text cut to NeighbourChars characters.
func Neighbour(role sessionsv1.Role, text string) *sessionsv1.Neighbour {
	return &sessionsv1.Neighbour{Role: role, Text: strs.Head(text, NeighbourChars)}
}

// RebuildProgress returns the progress of a pending index rebuild that covers total rows: indexed as the stored progress reads, which is
// not held within the total, and the percent done, truncated and 100 at most. A total of zero or less means that no rebuild is pending
// and gives nil.
func RebuildProgress(indexed, total int64) *sessionsv1.Indexing {
	if total <= 0 {
		return nil
	}
	return &sessionsv1.Indexing{Indexed: indexed, Total: total, Percent: int32(min(100, indexed*100/total))}
}

// searchSpecial lists the characters the word index refuses outside a quoted phrase, which Sanitize makes spaces
const searchSpecial = `+{}():"^@/#&|~[]<>,;!?$=\'`

var (
	// quotedPhrase is a balanced quoted phrase. Matches pair quotes from the left and never overlap
	quotedPhrase = regexp.MustCompile(`"[^"]*"`)
	// starRun is a run of stars, which Sanitize collapses into one
	starRun = regexp.MustCompile(`\*+`)
	// compoundTerm is a word joined to more words by dots, underscores or dashes, with the character before it. A word character is a
	// letter or a digit in any script or an underscore, so a match starts where a word starts and runs to where the last word ends
	compoundTerm = regexp.MustCompile(`(^|[^\p{L}\p{N}_])([\p{L}\p{N}_]+(?:[._-][\p{L}\p{N}_]+)+)`)
)

// operators are the words the search syntax reads as operators when they are written in capitals
var operators = []string{"AND", "OR", "NOT"}

// cjkRanges are the unified ideographs, extensions A and B, the CJK symbols, hiragana, katakana and the hangul syllables
var cjkRanges = [][2]rune{{0x4E00, 0x9FFF}, {0x3400, 0x4DBF}, {0x20000, 0x2A6DF}, {0x3000, 0x303F}, {0x3040, 0x309F}, {0x30A0, 0x30FF},
	{0xAC00, 0xD7AF}}

// Sanitize returns a query as the word index takes it, the text every search route reads. It keeps the first MaxSearchQuery characters.
// It keeps each balanced quoted phrase as written and makes a stray quote a space. It makes each character the index refuses a space,
// and % too unless the text outside the phrases has CJK characters. It collapses a run of stars into one and drops a star that starts the
// text or follows whitespace, since a prefix needs a character before its star. It drops one operator word of any case that starts the
// text, when no word character follows it, and one that ends the text after whitespace. It quotes each word joined to more words by dots,
// underscores or dashes (chat-send, P2.2, my-app.config.ts), so the index matches it as a phrase. Whitespace and word characters are those
// of Unicode, the way upstream reads them: a Unicode space or an ASCII separator from 0x1c to 0x1f, and a letter, a digit or an underscore.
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

// AnyTerm returns a query as its any term retry: the query as Sanitize cleans it, with its units joined by OR, where a unit is a token
// QueryTokens gives and AND is dropped. It reports false when the retry does not apply: the query has fewer than two units, or an OR or
// NOT of any case, since the user then asked for exact terms. A quoted phrase stays one unit, so "docker networking" tls becomes
// "docker networking" OR tls. It reads no rows.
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

// QueryTokens splits a cleaned query into the units its retries and scans read, from the left: a quoted phrase with at least one
// character between its quotes, and otherwise each run of characters up to whitespace, quotes included.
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

// QueryWords splits text at its runs of whitespace into words, the way upstream splits a query into words, and drops empty words.
func QueryWords(text string) []string {
	return strings.FieldsFunc(text, spaced)
}

// IsCJK reports whether r is a Chinese, Japanese or Korean character, which the word index splits badly and which takes the CJK routes.
func IsCJK(r rune) bool {
	for _, span := range cjkRanges {
		if span[0] <= r && r <= span[1] {
			return true
		}
	}
	return false
}

// heldPhrase is the marker that holds the quoted phrase with the index while Sanitize cleans the text around it
func heldPhrase(index int) string {
	return "\x00Q" + strconv.Itoa(index) + "\x00"
}

// blankRunes returns text with a space in place of every character that blank picks, and every other byte as it was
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

// dropWordStars returns text without each star that starts the text or follows whitespace. After starRun no star follows a star, so the
// character before a dropped star is never a dropped star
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

// dropLeadingOperator returns text without an operator word of any case at its start, when no word character follows the word, and
// without the whitespace after it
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

// dropTrailingOperator returns text without an operator word of any case at its end that whitespace comes before, and without that
// whitespace. Text with no trailing whitespace is what it reads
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

// spaced reports whether r is whitespace the way upstream reads it: a Unicode space or one of the four ASCII separators from 0x1c to 0x1f
func spaced(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

// wordRune reports whether r is a word character the way upstream reads it: a letter or a digit in any script, or an underscore
func wordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r)
}
