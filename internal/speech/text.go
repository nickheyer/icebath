package speech

import (
	"html"
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"
)

// Sentinel character marking headings until whitespace normalization folds them into the following line.
const headingMark = "\x00"

// pattern returns an accessor that compiles expr on first use and returns the same regexp2 pattern on every call.
func pattern(expr string) func() *regexp2.Regexp {
	return sync.OnceValue(func() *regexp2.Regexp { return regexp2.MustCompile(expr, regexp2.None) })
}

// compiled returns an accessor that compiles expr with package regexp on first use and returns the same regexp on every call.
func compiled(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// whole returns an accessor that compiles expr, anchored to match the whole text, on first use and returns the same pattern on
// every call.
func whole(expr string) func() *regexp2.Regexp {
	return sync.OnceValue(func() *regexp2.Regexp { return regexp2.MustCompile(`^(?:`+expr+`)\z`, regexp2.None) })
}

// Inner span pattern for emphasis delimiters, bounded to a single paragraph.
const span = `((?:(?!\n[ \t]*\n).)+?)`

// HTML tag names stripped from spoken text.
const htmlNames = `a|abbr|b|big|blockquote|br|center|cite|code|dd|del|details|div|dl|dt|em|font|h[1-6]|hr|i|img|ins|kbd|li|mark|ol|p|pre|q|s|` +
	`samp|small|span|strike|strong|sub|summary|sup|table|tbody|td|tfoot|th|thead|tr|tt|u|ul|var`

var (
	codeBlock = pattern("```[\\s\\S]*?```")
	// Unclosed trailing code fence (stripped so streamed code prefixes are not spoken).
	openFence   = pattern("```[\\s\\S]*\\z")
	mdLink      = pattern(`\[([^\]]+)\]\((?:[^()]|\([^)]*\))*\)`)
	mdImage     = pattern(`!\[([^\]]*)\]\((?:[^()]|\([^)]*\))*\)`)
	linkAddress = pattern(`\]\([^\s)]*\)?`)
	inlineCode  = pattern("`((?:(?!\\n[ \\t]*\\n)[^`])+)`")
	bold        = pattern(`(?s)\*\*` + span + `\*\*`)
	// Single-delimiter emphasis excludes underscores inside words (such as snake_case).
	underscoreBold   = pattern(`(?s)__` + span + `__`)
	italic           = pattern(`(?s)(?<!\*)\*(?![\s*])` + span + `(?<![\s*])\*(?!\*)`)
	underscoreItalic = pattern(`(?s)(?<![\w_])_(?![\s_])` + span + `(?<![\s_])_(?![\w_])`)
	strike           = pattern(`(?s)~~` + span + `~~`)
	// Treat * or × between digits or spaced between identifiers as multiplication ("times"); strip all other asterisks.
	arithmetic = pattern(`(?<=\d)[ \t]*[*\u00d7][ \t]*(?=\d)|(?<=[\w)])[ \t]+[*\u00d7][ \t]+(?=[\w(])`)
	// Footnote citations and definitions.
	footnote    = pattern(`\[\^[^\]\s]+\]:?`)
	headingLine = pattern(`(?m)^[ \t]{0,3}#{1,6}[ \t]+(.+?)[ \t]*#*[ \t]*$`)
	blockquote  = pattern(`(?m)^[ \t]*(?:>[ \t]?)+`)
	listItem    = pattern(`(?m)^[ \t]*(?:[-*+]|\d+[.)])[ \t]+`)
	rule        = pattern(`(?m)^[ \t]*(?:[-*_][ \t]*){3,}$`)
	tableRule   = pattern(`(?m)^[ \t]*\|?[ \t]*:?-{3,}:?[ \t]*(?:\|[ \t]*:?-{3,}:?[ \t]*)*\|?[ \t]*$`)
	// Outer and inner Markdown table pipes.
	tableEdge = pattern(`(?m)^[ \t]*\|[ \t]*|[ \t]*\|[ \t]*$`)
	tablePipe = pattern(`[ \t]*\|[ \t]*`)
	// HTML tags and unclosed trailing tag attributes.
	htmlTag = pattern(`(?i)</?(?:` + htmlNames + `)(?:\s[^<>]*)?/?>`)
	openTag = pattern(`(?i)<(?:` + htmlNames + `)\s[^<>]*\z`)
	// Unmatched formatting delimiters remaining after span extraction.
	strayMark = pattern("\\*+|~~|`+|(?<![A-Za-z0-9])_+|_+(?![A-Za-z0-9])")
	// Unmatched link/image brackets.
	brackets = pattern(`!?\[|\]`)
	// Formatting characters stripped after HTML entity decoding.
	entityMarks = strings.NewReplacer("*", " ", "`", " ")
	urlText     = pattern(`https?://\S+`)
	mediaPath   = pattern(`MEDIA:\S+?(?=[.,;:!?)\]]*(?:\s|$))`)
	emoji       = pattern("[\U0001F1E6-\U0001F1FF\U0001F300-\U0001F5FF\U0001F600-\U0001F64F\U0001F680-\U0001F6FF\U0001F700-\U0001F77F\U0001F780-\U0001F7FF" +
		"\U0001F800-\U0001F8FF\U0001F900-\U0001F9FF\U0001FA00-\U0001FAFF\u2600-\u27bf]+")
	lineBreaks         = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\u2028", "\n", "\u2029", "\n")
	spaceVariants      = strings.NewReplacer("\u00a0", " ", "\u2007", " ", "\u202f", " ")
	bulletGlyphs       = strings.NewReplacer("\u2022", " ", "\u25e6", " ", "\u25aa", " ", "\u25ab", " ")
	variationSelectors = strings.NewReplacer("\ufe0e", "", "\ufe0f", "")
	rate               = pattern(`(?<=\d)\s*/\s*(?=[A-Za-z])`)
	percent            = pattern(`(?<=\d)\s*%`)
	bareDegreeNumber   = pattern(`(?<!\w)([-+]?\d+(?:\.\d+)?)\s*°`)
	fileExtension      = pattern(`(?i)[\w.-]{0,60}\.(?:wav|ogg|mp3|flac|m4a|aac|py|pyc|ts|tsx|js|jsx|mjs|cjs|json|yaml|yml|toml|md|mdx|txt|csv|xlsx|xls|pdf|png|` +
		`jpg|jpeg|gif|webp|svg|log|sql|sh|bash|zsh|rs|go|java|rb|php|html|css|lock|tar|gz|zip|db|sqlite|sqlite3|onnx|pt|bin|env|ini|conf|cfg|xml)\b`)
	uuidText        = pattern(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	hashPrefixHex   = pattern(`(?i)\b(?:sha(?:-?256|-?512|-?1|3)?|blake2[ab]?|md5|crc32?)[:\s]+[0-9a-fA-F]{7,64}`)
	hexRun          = whole(`(?<![0-9a-fA-F])[0-9a-fA-F]{7,64}(?![0-9a-fA-F])`)
	identifierToken = pattern(`[A-Za-z0-9_./~@-]+`)
	dateToken       = whole(`\d{4}[-/]\d{1,2}(?:[-/]\d{1,2})?`)
	digit           = pattern(`\d`)
	// Closed and unclosed reasoning blocks, named by transport.ThinkTags.
	thinkBlock = sync.OnceValue(func() *regexp2.Regexp {
		return regexp2.MustCompile(`<(`+thinkNames()+`)[\s>].*?</\1>`, regexp2.Singleline|regexp2.IgnoreCase)
	})
	thinkOpen = sync.OnceValue(func() *regexp2.Regexp {
		return regexp2.MustCompile(`<(?:`+thinkNames()+`)(?=[\s>]|$).*\z`, regexp2.Singleline|regexp2.IgnoreCase)
	})
	verifierFooter  = pattern("(?m)^\\s*\u26a0\ufe0f?\\s*File-mutation verifier:.*(?:\\n[ \\t]+\u2022.*)*")
	trailingColon   = pattern(`([^0-9])(?:[:;]\s*)+$`)
	blankRun        = pattern(`\n{3,}`)
	spaceRun        = pattern(`[ \t]{2,}`)
	spaceBeforeMark = pattern(`\s+([,.;:!?])`)
	markGap         = pattern(`(?<![A-Za-z0-9])[,.;:!?](?=[A-Za-z])`)
	ellipsisRun     = pattern(`\.{4,}`)
	paragraphBreak  = pattern(`\n{2,}`)
	punctNewline    = pattern(`(?<=[.!?;:,])\n`)
	newline         = pattern(`\n`)
	doubleStop      = pattern(`\.\s*\.`)
	degreeUnits     = [][2]string{{"C", "Celsius"}, {"F", "Fahrenheit"}}
	degreeRanges    = unitPatterns(`(?i)(?<!\w)([-+−]?\d+(?:\.\d+)?)\s*[–—-]\s*([-+−]?\d+(?:\.\d+)?)\s*°\s*%s\b`)
	degreeNumbers   = unitPatterns(`(?i)(?<!\w)([-+]?\d+(?:\.\d+)?)\s*°\s*%s\b`)
	degreeBareUnits = unitPatterns(`(?i)°\s*%s\b`)
	unitWords       = []spoken{{pattern(`(?i)(?<=\d)\s*km\s*/\s*h\b`), "kilometres per hour"}, {pattern(`(?i)(?<=\d)\s*km/h\b`), "kilometres per hour"},
		{pattern(`(?i)(?<=\d)\s*mm\b`), "millimetres"}, {pattern(`(?i)(?<=\d)\s*cm\b`), "centimetres"}, {pattern(`(?i)(?<=\d)\s*m\b`), "metres"}}
	currencyWords = []spoken{{pattern(`(?i)NZ\$\s*([\d,]*\d(?:\.\d+)?)`), "New Zealand dollars"}, {pattern(`(?i)A\$\s*([\d,]*\d(?:\.\d+)?)`), "Australian dollars"},
		{pattern(`(?i)US\$\s*([\d,]*\d(?:\.\d+)?)`), "US dollars"}, {pattern(`€\s*([\d,]*\d(?:\.\d+)?)`), "euros"},
		{pattern(`£\s*([\d,]*\d(?:\.\d+)?)`), "pounds"}, {pattern(`\$\s*([\d,]*\d(?:\.\d+)?)`), "dollars"}}
)

// spoken pairs a regex pattern with its spoken replacement text.
type spoken struct {
	re   func() *regexp2.Regexp
	word string
}

// unitPatterns returns an accessor that compiles template for each unit in degreeUnits on first use and returns the same patterns, in
// the order of degreeUnits, on every call.
func unitPatterns(template string) func() []*regexp2.Regexp {
	return sync.OnceValue(func() []*regexp2.Regexp {
		out := make([]*regexp2.Regexp, len(degreeUnits))
		for i, unit := range degreeUnits {
			out[i] = regexp2.MustCompile(strings.Replace(template, "%s", unit[0], 1), regexp2.None)
		}
		return out
	})
}

func sub(re *regexp2.Regexp, text string, replace func(m regexp2.Match) string) string {
	out, err := re.ReplaceFunc(text, replace, -1, -1)
	if err != nil {
		return text
	}
	return out
}

func subText(re *regexp2.Regexp, text, replacement string) string {
	return sub(re, text, func(regexp2.Match) string { return replacement })
}

func group(m regexp2.Match, n int) string { return m.GroupByNumber(n).String() }

func matches(re *regexp2.Regexp, text string) bool {
	ok, err := re.MatchString(text)
	return err == nil && ok
}

// Spoken converts an assistant reply into clean spoken text by removing reasoning blocks, markdown, dense identifiers, and visual formatting.
func Spoken(text string) string {
	for _, step := range []func(string) string{nonspoken, unmarked, symbols, identifiers, smoothed, flattened} {
		text = step(text)
	}
	return text
}

// nonspoken strips reasoning blocks and file-mutation verifier footers.
func nonspoken(text string) string {
	for _, re := range []*regexp2.Regexp{thinkBlock(), thinkOpen(), verifierFooter()} {
		text = subText(re, text, " ")
	}
	return text
}

// unmarked strips markdown, HTML tags, URLs, and formatting delimiters while keeping readable prose and marking headings.
func unmarked(text string) string {
	if text == "" {
		return ""
	}
	text = subText(codeBlock(), text, " ")
	text = subText(openFence(), text, " ")
	text = subText(htmlTag(), text, " ")
	text = subText(openTag(), text, " ")
	text = subText(footnote(), text, "")
	text = sub(mdImage(), text, func(m regexp2.Match) string {
		if alt := group(m, 1); alt != "" {
			return " " + alt + " "
		}
		return " "
	})
	text = sub(mdLink(), text, func(m regexp2.Match) string { return group(m, 1) })
	text = subText(linkAddress(), text, "")
	text = subText(urlText(), text, "")
	text = subText(mediaPath(), text, " ")
	text = sub(inlineCode(), text, func(m regexp2.Match) string { return group(m, 1) })
	text = sub(headingLine(), text, func(m regexp2.Match) string {
		return strings.TrimRightFunc(group(m, 1), unicode.IsSpace) + headingMark
	})
	for _, re := range []*regexp2.Regexp{rule(), tableRule(), blockquote(), listItem(), tableEdge()} {
		text = subText(re, text, "")
	}
	text = subText(arithmetic(), text, " times ")
	for _, re := range []*regexp2.Regexp{bold(), underscoreBold(), italic(), underscoreItalic(), strike()} {
		text = sub(re, text, func(m regexp2.Match) string { return group(m, 1) })
	}
	text = subText(strayMark(), text, " ")
	text = subText(brackets(), text, " ")
	text = entityMarks.Replace(html.UnescapeString(text))
	return subText(tablePipe(), text, ", ")
}

// symbols expands degree units, measurement units, currencies, percentages, and common symbols into spoken words, stripping emoji.
func symbols(text string) string {
	if text == "" {
		return ""
	}
	text = spaceVariants.Replace(text)
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\u2212", "-"), "\u2026", "...")
	ranges, numbers, bare := degreeRanges(), degreeNumbers(), degreeBareUnits()
	for i, unit := range degreeUnits {
		word := unit[1]
		text = sub(ranges[i], text, func(m regexp2.Match) string {
			return strings.ReplaceAll(group(m, 1), "\u2212", "-") + " to " + strings.ReplaceAll(group(m, 2), "\u2212", "-") + " degrees " + word
		})
	}
	for i, unit := range degreeUnits {
		word := unit[1]
		text = sub(numbers[i], text, func(m regexp2.Match) string { return group(m, 1) + " degrees " + word })
	}
	for i, unit := range degreeUnits {
		text = subText(bare[i], text, "degrees "+unit[1])
	}
	text = sub(bareDegreeNumber(), text, func(m regexp2.Match) string { return group(m, 1) + " degrees" })
	text = strings.ReplaceAll(text, "°", " degrees")
	for _, unit := range unitWords {
		text = subText(unit.re(), text, " "+unit.word)
	}
	text = subText(rate(), text, " per ")
	for _, currency := range currencyWords {
		word := currency.word
		text = sub(currency.re(), text, func(m regexp2.Match) string { return group(m, 1) + " " + word })
	}
	text = subText(percent(), text, " percent")
	text = bulletGlyphs.Replace(strings.ReplaceAll(text, "&", " and "))
	for _, pair := range [][2]string{{"\u2192", " to "}, {"\u21d2", " to "}, {"\u2248", " about "}, {"~", " about "}} {
		text = strings.ReplaceAll(text, pair[0], pair[1])
	}
	return subText(emoji(), variationSelectors.Replace(text), "")
}

// dense reports whether token is a machine identifier (path, extension, UUID, hex hash) that should be omitted from speech.
func dense(token string) bool {
	if strings.Contains(token, "@") || matches(dateToken(), token) {
		return false
	}
	for _, prefix := range []string{"~/", "./", "../", "/"} {
		if strings.HasPrefix(token, prefix) {
			return true
		}
	}
	digits := strings.IndexFunc(token, unicode.IsDigit) >= 0
	if strings.Contains(token, "/") && (matches(fileExtension(), token) || digits) {
		return true
	}
	if matches(fileExtension(), token) || matches(uuidText(), token) || matches(hexRun(), token) && matches(digit(), token) {
		return true
	}
	if !digits {
		return false
	}
	separators := 0
	for _, c := range []string{"_", ".", "/"} {
		if strings.Contains(token, c) {
			separators++
		}
	}
	hyphens := strings.Count(token, "-")
	if separators >= 2 || hyphens >= 2 {
		return true
	}
	return strings.Contains(token, "/") || hyphens >= 1 && separators >= 1
}

// identifiers strips dense machine tokens while preserving ordinary words, emails, and dates.
func identifiers(text string) string {
	if text == "" {
		return ""
	}
	text = subText(hashPrefixHex(), text, " ")
	return sub(identifierToken(), text, func(m regexp2.Match) string {
		if token := m.String(); !dense(token) {
			return token
		}
		return " "
	})
}

func endsIn(s, set string) bool {
	r, _ := utf8.DecodeLastRuneInString(s)
	return strings.ContainsRune(set, r)
}

// smoothed folds marked headings into the following line and normalizes punctuation and spacing.
func smoothed(text string) string {
	if text == "" {
		return ""
	}
	raw := strings.Split(lineBreaks.Replace(text), "\n")
	content := 0
	for _, line := range raw {
		if strings.TrimSpace(strings.ReplaceAll(line, headingMark, "")) != "" {
			content++
		}
	}
	pauses := content > 1
	var lines []string
	var pending *string
	flush := func() {
		if pending != nil {
			lines = append(lines, strings.TrimRight(*pending, ".:;,")+".")
			pending = nil
		}
	}
	for _, line := range raw {
		heading := strings.HasSuffix(strings.TrimRightFunc(line, unicode.IsSpace), headingMark)
		line = strings.TrimSpace(strings.ReplaceAll(line, headingMark, ""))
		if line == "" {
			if pending == nil && len(lines) > 0 && lines[len(lines)-1] != "" {
				lines = append(lines, "")
			}
			continue
		}
		if heading {
			flush()
			lead := strings.TrimRight(line, ".:;,")
			pending = &lead
			continue
		}
		if pending != nil {
			line = strings.TrimRight(*pending, ".:;,") + ", " + line
			pending = nil
		}
		if pauses {
			if endsIn(line, ":;") {
				line = strings.TrimRightFunc(strings.TrimRight(line, ":;"), unicode.IsSpace) + "."
			} else if !endsIn(line, ".!?") {
				line += "."
			}
		}
		lines = append(lines, line)
	}
	flush()
	text = strings.Join(lines, "\n")
	text = subText(blankRun(), text, "\n\n")
	text = subText(spaceRun(), text, " ")
	text = sub(spaceBeforeMark(), text, func(m regexp2.Match) string { return group(m, 1) })
	text = sub(markGap(), text, func(m regexp2.Match) string { return m.String() + " " })
	text = subText(ellipsisRun(), text, "...")
	return strings.TrimSpace(closeColon(text))
}

// closeColon replaces trailing colons or semicolons with a period unless preceded by a digit.
func closeColon(text string) string {
	return sub(trailingColon(), text, func(m regexp2.Match) string { return group(m, 1) + "." })
}

// flattened converts newlines into sentence breaks for TTS engines that stop at line breaks.
func flattened(text string) string {
	if text == "" {
		return ""
	}
	text = subText(paragraphBreak(), text, ". ")
	text = subText(punctNewline(), text, " ")
	text = subText(newline(), text, ". ")
	text = subText(doubleStop(), text, ".")
	text = subText(spaceRun(), text, " ")
	return strings.TrimSpace(closeColon(text))
}
