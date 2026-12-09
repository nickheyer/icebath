package terminal

import (
	"bytes"
	"iter"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Whether b is ASCII whitespace, which the sudo and background rewrites split words on
func space(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}

// Pieces of the heredoc owner patterns. They read text the way Python's re reads a str pattern without re.ASCII: whitespace, word
// characters and digits are Unicode's, and re.IGNORECASE folds the dotted capital I (U+0130) and the dotless small i (U+0131) onto i,
// which Go's (?i) keeps apart
const (
	blank    = `[` + strs.SpaceClass + `]`
	solid    = `[^` + strs.SpaceClass + `]`
	wordRune = `\p{L}\p{N}_`
	digit    = `\p{Nd}`
	dottedI  = `\x{130}\x{131}`
	letterI  = `[i` + dottedI + `]`
	// An optional run of directories before a program's name
	programDir = `(?:[A-Za-z0-9_./` + dottedI + `-]+/)?`
)

// Wrappers that run the rest of their words and take only numbers and flags, so no option of theirs carries a command string the way
// env -S, su -c or sudo -s do: timeout with its duration, nice, nohup, stdbuf and ionice, each after an optional directory
const valueOnlyWrappers = `(?:` + programDir + `(?:` +
	`t` + letterI + `meout(?:` + blank + `+(?:-[sk]` + blank + `*[` + wordRune + `.]+|--(?:s` + letterI + `gnal|k` + letterI + `ll-after)=[` +
	wordRune + `.]+|--?[a-z` + dottedI + `][-a-z` + dottedI + `]*))*` + blank + `+` + digit + `+(?:\.` + digit + `+)?[smhd]?` +
	`|n` + letterI + `ce(?:` + blank + `+-n` + blank + `*-?` + digit + `+|` + blank + `+-` + digit + `+)?` +
	`|nohup` +
	`|stdbuf(?:` + blank + `+-[ioe` + dottedI + `]` + blank + `*[0-9LKMG]+)*` +
	`|` + letterI + `on` + letterI + `ce(?:` + blank + `+-[cn]` + blank + `*` + digit + `+)*` +
	`)` + blank + `+)*`

// The start of a simple command up to its program's name: variable assignments, a bare env, value-only wrappers and a directory, in
// that order
const consumerPrefix = `(?i)^` + blank + `*(?:[A-Z_` + dottedI + `][A-Z0-9_` + dottedI + `]*=` + solid + `+` + blank + `+)*(?:env` + blank +
	`+)?` + valueOnlyWrappers + programDir

var (
	// Owners whose quoted heredoc bodies the keyword checks may skip: python, osascript and cat. A python or osascript body is code
	// that can reach a shell (os.system, do shell script), so only checks for things such as a background & read this set
	inertConsumer = regexp.MustCompile(consumerPrefix + `(?:python(?:3(?:\.` + digit + `+)*)?|osascr` + letterI + `pt|cat)(?:` + blank + `|$)`)
	// Owners whose quoted heredoc bodies are data that is written out and never run: cat alone
	dataConsumer = regexp.MustCompile(consumerPrefix + `cat(?:` + blank + `|$)`)
	// Programs a heredoc's owner may pipe into while its body stays data: they print or count text, and no option of theirs runs a
	// command. Bare names only, as ./grep is whatever that file is. sort, rg, less, more, tee, xargs and the shells are left out for
	// --compress-program, --pre, the !cmd escapes, the files they write and the commands they run
	pipeFilter = regexp.MustCompile(`^` + blank + `*(?:grep|egrep|fgrep|head|tail|uniq|wc|cut|tr|column|jq|cat)(?:` + blank + `|$)`)
)

// Text on an opener's line that keeps every body of the line visible: substitutions, process substitutions, subshells, groups and
// function definitions such as python3() { bash; }
var openerMarkers = []string{"$(", "`", "<(", ">(", "(", ")", "{", "}"}

// Command with the bodies of heredocs that are provably data blanked, terminator lines too, their line breaks kept. A body python or
// osascript reads counts as data, which suits checks for keywords such as a background &
func StripInertHeredocs(command string) string {
	return replaceRanges(command, inertRanges(command, inertConsumer), true)
}

// StripInertHeredocs for a scanner looking for forbidden text: only a body cat writes out counts as data, python and osascript bodies stay
func StripDataHeredocs(command string) string {
	return replaceRanges(command, inertRanges(command, dataConsumer), true)
}

// Command with the bodies of provably inert heredocs taken out, each terminator line kept, for the approval scanners. python and osascript
// bodies count too, so this copy is only scanned beside the command itself. A body is removed rather than blanked, as long runs of
// whitespace slow the scanners' command-start patterns down
func DropInertHeredocs(command string) string {
	return replaceRanges(command, bodiesOnly(command, inertRanges(command, inertConsumer)), false)
}

// DropInertHeredocs taking out only bodies cat writes out, a copy that may stand for the command
func DropDataHeredocs(command string) string {
	return replaceRanges(command, bodiesOnly(command, inertRanges(command, dataConsumer)), false)
}

// Byte offsets [start, end) of every heredoc body, quoted or not, without its terminator line, an unquoted body's backslash line ends
// joined as bash joins them. false when an opener can't be parsed or a body never ends, so the command's words can't be told from bodies.
// An opener on the last line with an empty delimiter has an empty body at the end of the text
func HeredocBodies(command string) ([][2]int, bool) {
	var spans [][2]int
	if !strings.Contains(command, "<<") {
		return spans, true
	}
	for start := 0; start < len(command); {
		unit := scanHeredocUnit(command, start)
		if unit.unknown {
			return nil, false
		}
		cursor := min(unit.end+1, len(command))
		for _, spec := range unit.specs {
			end := heredocClose(command, cursor, spec.delimiter, spec.tabs, !spec.quoted)
			if end < 0 {
				return nil, false
			}
			spans = append(spans, [2]int{cursor, lastLine(command, cursor, end)})
			cursor = end
		}
		if len(unit.specs) == 0 {
			cursor = unit.end + 1
		}
		start = cursor
	}
	return spans, true
}

// Each command line that opens heredocs, quoted or not: the line from the simple command owning its first heredoc on, and its bodies
// joined without their terminator lines. It stops at the first opener it can't parse or body that never ends, so a caller reads it to
// scan more text, never less
func HeredocWrites(command string) iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		if !strings.Contains(command, "<<") {
			return
		}
		for start := 0; start < len(command); {
			unit := scanHeredocUnit(command, start)
			if unit.unknown {
				return
			}
			if len(unit.specs) == 0 {
				start = unit.end + 1
				continue
			}
			cursor := min(unit.end+1, len(command))
			var bodies strings.Builder
			for _, spec := range unit.specs {
				end := heredocClose(command, cursor, spec.delimiter, spec.tabs, false)
				if end < 0 {
					return
				}
				bodies.WriteString(command[cursor:lastLine(command, cursor, end)])
				cursor = end
			}
			if !yield(command[unit.owner:unit.end], bodies.String()) {
				return
			}
			start = cursor
		}
	}
}

// Ranges of the provably inert bodies, each with its terminator line, whose owner the consumer pattern accepts. None at all when any
// opener can't be parsed, has no body line or never ends, as nothing can be proven of the command then
func inertRanges(command string, consumer *regexp.Regexp) [][2]int {
	last := strings.LastIndex(command, "<<")
	if last < 0 {
		return nil
	}
	var ranges [][2]int
	for start := 0; start <= last; {
		unit := scanHeredocUnit(command, start)
		if unit.unknown {
			return nil
		}
		if len(unit.specs) == 0 {
			if unit.end >= len(command) {
				break
			}
			start = unit.end + 1
			continue
		}
		if unit.end >= len(command) {
			return nil
		}
		cursor := unit.end + 1
		bodies := make([][2]int, 0, len(unit.specs))
		quoted := true
		for _, spec := range unit.specs {
			end := heredocClose(command, cursor, spec.delimiter, spec.tabs, false)
			if end < 0 {
				return nil
			}
			bodies = append(bodies, [2]int{cursor, end})
			quoted = quoted && spec.quoted
			cursor = end
		}
		if quoted && !marked(maskQuotes(command[start:unit.end])) &&
			feedsInertOwner(command, start, unit.end, unit.specs[0].opener, unit.ops, consumer) {
			ranges = append(ranges, bodies...)
		}
		start = cursor
	}
	return ranges
}

// Whether quote-masked text holds an opener marker
func marked(masked string) bool {
	for _, marker := range openerMarkers {
		if strings.Contains(masked, marker) {
			return true
		}
	}
	return false
}

// Whether the simple command owning the line's first heredoc is one the consumer pattern accepts, and everything after the heredoc on
// the line is pipes into text filters. Any ;, &&, || or & after it keeps the body visible, as a later command may run what the first
// one wrote (cat > f; bash "$f")
func feedsInertOwner(command string, start, end, opener int, ops []heredocOp, consumer *regexp.Regexp) bool {
	owner := start
	var pipes []heredocOp
	for _, op := range ops {
		switch {
		case op.at < opener:
			owner = op.at + len(op.op)
		case op.op != "|" && op.op != "|&":
			return false
		default:
			pipes = append(pipes, op)
		}
	}
	bound := end
	if len(pipes) > 0 {
		bound = pipes[0].at
	}
	if !consumer.MatchString(maskQuotes(command[owner:bound])) {
		return false
	}
	for i, pipe := range pipes {
		next := end
		if i+1 < len(pipes) {
			next = pipes[i+1].at
		}
		if !pipeFilter.MatchString(maskQuotes(command[pipe.at+len(pipe.op) : next])) {
			return false
		}
	}
	return true
}

// Each range cut back to its body, the terminator line left in the text: an opener without its terminator would pair with a later
// heredoc's and hide the commands between them
func bodiesOnly(command string, ranges [][2]int) [][2]int {
	for i, r := range ranges {
		ranges[i][1] = lastLine(command, r[0], r[1])
	}
	return ranges
}

// Where the last line of command[start:end] begins, start when the text holds one line: the terminator line of a heredoc range
func lastLine(command string, start, end int) int {
	if end-1 <= start {
		return start
	}
	return start + strings.LastIndexByte(command[start:end-1], '\n') + 1
}

// Command with each of the sorted ranges replaced by its line breaks when keep holds, or by nothing
func replaceRanges(command string, ranges [][2]int, keep bool) string {
	if len(ranges) == 0 {
		return command
	}
	var out strings.Builder
	out.Grow(len(command))
	previous := 0
	for _, r := range ranges {
		out.WriteString(command[previous:r[0]])
		if keep {
			out.WriteString(strings.Repeat("\n", strings.Count(command[r[0]:r[1]], "\n")))
		}
		previous = r[1]
	}
	out.WriteString(command[previous:])
	return out.String()
}

// Index just past the backslash aware span opened at cursor
func spanEnd(command string, cursor int, closer byte) int {
	end := cursor + 1
	for end < len(command) {
		if command[end] == closer {
			return end + 1
		}
		if command[end] == '\\' && end+1 < len(command) {
			end += 2
		} else {
			end++
		}
	}
	return end
}

// Inert quoted spans blanked, double quoted spans holding a substitution kept visible
func maskQuotes(command string) string {
	var out strings.Builder
	for cursor := 0; cursor < len(command); {
		ch := command[cursor]
		switch ch {
		case '\'', '"':
			end := 0
			if ch == '\'' {
				if i := strings.IndexByte(command[cursor+1:], '\''); i >= 0 {
					end = cursor + i + 2
				}
			} else {
				end = spanEnd(command, cursor, '"')
			}
			segment := ""
			if end > cursor {
				segment = command[cursor:end]
			}
			if !strings.HasSuffix(segment, string(ch)) {
				out.WriteString(command[cursor:])
				return out.String()
			}
			if ch == '"' && (strings.Contains(segment, "$(") || strings.Contains(segment, "`")) {
				out.WriteString(segment)
			} else {
				out.WriteByte(ch)
				out.WriteByte(ch)
			}
			cursor = end
		case '`':
			end := spanEnd(command, cursor, '`')
			out.WriteString(command[cursor:end])
			cursor = end
		default:
			out.WriteByte(ch)
			cursor++
		}
	}
	return out.String()
}

// One heredoc an opener names: its delimiter, whether <<- strips the leading tabs of its lines, whether any part of the delimiter is
// quoted, and where its << stands
type heredocSpec struct {
	delimiter string
	tabs      bool
	quoted    bool
	opener    int
}

// Heredoc opener at index: where it ends and its heredoc. false for no opener, a bare <<, an unterminated quote, a backslash before a
// line break or the end, and any $ in the delimiter, as bash ends $'E' and $"E" bodies at E, not $E, and the delimiter is never guessed
func heredocOperator(command string, index int) (int, heredocSpec, bool) {
	if !strings.HasPrefix(command[index:], "<<") || strings.HasPrefix(command[index:], "<<<") {
		return 0, heredocSpec{}, false
	}
	tabs := strings.HasPrefix(command[index+2:], "-")
	cursor := index + 2
	if tabs {
		cursor++
	}
	for cursor < len(command) && (command[cursor] == ' ' || command[cursor] == '\t') {
		cursor++
	}
	if cursor >= len(command) || command[cursor] == '\r' || command[cursor] == '\n' {
		return 0, heredocSpec{}, false
	}
	var delimiter strings.Builder
	quoted := false
	for cursor < len(command) {
		r, size := utf8.DecodeRuneInString(command[cursor:])
		if strs.Space(r) || strings.ContainsRune(";&|<>()", r) {
			break
		}
		switch r {
		case '$':
			return 0, heredocSpec{}, false
		case '\\':
			if cursor+1 >= len(command) || command[cursor+1] == '\r' || command[cursor+1] == '\n' {
				return 0, heredocSpec{}, false
			}
			quoted = true
			_, next := utf8.DecodeRuneInString(command[cursor+1:])
			delimiter.WriteString(command[cursor+1 : cursor+1+next])
			cursor += 1 + next
		case '\'', '"':
			quoted = true
			cursor++
			for cursor < len(command) && rune(command[cursor]) != r {
				current := command[cursor]
				if current == '\r' || current == '\n' {
					return 0, heredocSpec{}, false
				}
				if r == '"' && current == '\\' {
					if cursor+1 >= len(command) {
						return 0, heredocSpec{}, false
					}
					if strings.IndexByte("$`\"\\\n", command[cursor+1]) >= 0 {
						cursor++
						current = command[cursor]
					}
				}
				delimiter.WriteByte(current)
				cursor++
			}
			if cursor >= len(command) {
				return 0, heredocSpec{}, false
			}
			cursor++
		default:
			delimiter.WriteString(command[cursor : cursor+size])
			cursor += size
		}
	}
	if delimiter.Len() == 0 && !quoted {
		return 0, heredocSpec{}, false
	}
	return cursor, heredocSpec{delimiter: delimiter.String(), tabs: tabs, quoted: quoted, opener: index}, true
}

// Whether the & at index belongs to a >&, <& or &> redirection. An & that starts the command counts as one, as upstream reads it
func fdAmpersand(command string, at int) bool {
	return at == 0 || command[at-1] == '<' || command[at-1] == '>' || at+1 < len(command) && command[at+1] == '>'
}

// One unquoted control operator of a command line and where it stands: ;, |, |&, ||, & or &&
type heredocOp struct {
	at int
	op string
}

// One logical command line read for heredoc openers: where it ends, its heredocs, whether a << could not be read, its control operators,
// and where the simple command owning its first heredoc begins
type heredocUnit struct {
	end     int
	specs   []heredocSpec
	unknown bool
	ops     []heredocOp
	owner   int
}

// The logical command line starting at start, up to its first line break outside quotes and comments. A backslash line break goes on
// with the line, and a << in a quote, a comment or a here-string opens nothing
func scanHeredocUnit(command string, start int) heredocUnit {
	unit := heredocUnit{owner: start}
	cursor := start
	var quote byte
	comment := false
	for cursor < len(command) {
		ch := command[cursor]
		if ch == '\n' && (comment || quote == 0) {
			break
		}
		escaped := ch == '\\' && quote != '\'' && !comment && cursor+1 < len(command)
		switch {
		case comment || quote != 0 || escaped:
			if ch == quote {
				quote = 0
			}
			if escaped {
				cursor += 2
			} else {
				cursor++
			}
		case ch == '\'' || ch == '"' || ch == '`':
			quote = ch
			cursor++
		case ch == '#' && commentStarts(command, start, cursor):
			comment = true
			cursor++
		case strings.HasPrefix(command[cursor:], "<<<"):
			cursor += 3
		case strings.HasPrefix(command[cursor:], "<<"):
			end, spec, ok := heredocOperator(command, cursor)
			if !ok {
				unit.unknown = true
				cursor += 2
				continue
			}
			unit.specs = append(unit.specs, spec)
			cursor = end
		case (ch == ';' || ch == '|' || ch == '&') && !(ch == '&' && fdAmpersand(command, cursor)):
			op := command[cursor : cursor+1]
			if pair := command[cursor:min(cursor+2, len(command))]; pair == "||" || pair == "|&" || pair == "&&" {
				op = pair
			}
			unit.ops = append(unit.ops, heredocOp{at: cursor, op: op})
			cursor += len(op)
			if len(unit.specs) == 0 {
				unit.owner = cursor
			}
		default:
			cursor++
		}
	}
	unit.end = cursor
	return unit
}

// Whether a # at cursor starts a comment: at the start of the line, or after whitespace or one of ;&|()
func commentStarts(command string, start, cursor int) bool {
	if cursor == start {
		return true
	}
	previous, _ := utf8.DecodeLastRuneInString(command[:cursor])
	return strs.Space(previous) || strings.ContainsRune(";&|()", previous)
}

// Index after the exact terminator line of a heredoc body read from start, -1 when the body never ends. Each line loses one trailing
// \n, then one trailing \r, and with tabs its leading tabs. With joins, for an unquoted delimiter, a line ending in an odd run of
// backslashes loses one and goes on with the next line, as bash joins them: x\ then EOF is the body line xEOF. A start past the
// end reads as an empty remainder
func heredocClose(command string, start int, delimiter string, tabs, joins bool) int {
	cursor := min(start, len(command))
	var line []byte
	// Backslashes that end line
	run := 0
	for {
		after := len(command)
		newline := strings.IndexByte(command[cursor:], '\n')
		if newline >= 0 {
			after = cursor + newline + 1
		}
		piece := strings.TrimSuffix(strings.TrimSuffix(command[cursor:after], "\n"), "\r")
		cursor = after
		line = append(line, piece...)
		if tail := len(piece) - len(strings.TrimRight(piece, `\`)); tail == len(piece) {
			run += tail
		} else {
			run = tail
		}
		if joins && newline >= 0 && run%2 == 1 {
			line = line[:len(line)-1]
			run--
			continue
		}
		candidate := line
		if tabs {
			candidate = bytes.TrimLeft(line, "\t")
		}
		if string(candidate) == delimiter {
			return after
		}
		if newline < 0 {
			return -1
		}
		line, run = line[:0], 0
	}
}
