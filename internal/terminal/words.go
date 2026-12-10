package terminal

import (
	"bytes"
	"iter"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// space reports whether b is ASCII whitespace used as a token separator.
func space(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}

// Character classes matching Python's Unicode re behavior (including Turkish dotted/dotless I case folding).
const (
	blank    = `[` + strs.SpaceClass + `]`
	solid    = `[^` + strs.SpaceClass + `]`
	wordRune = `\p{L}\p{N}_`
	digit    = `\p{Nd}`
	dottedI  = `\x{130}\x{131}`
	letterI  = `[i` + dottedI + `]`
	// Optional directory prefix before an executable name.
	programDir = `(?:[A-Za-z0-9_./` + dottedI + `-]+/)?`
)

// Command wrappers that take only flags and numeric arguments and cannot execute arbitrary subcommands.
const valueOnlyWrappers = `(?:` + programDir + `(?:` +
	`t` + letterI + `meout(?:` + blank + `+(?:-[sk]` + blank + `*[` + wordRune + `.]+|--(?:s` + letterI + `gnal|k` + letterI + `ll-after)=[` +
	wordRune + `.]+|--?[a-z` + dottedI + `][-a-z` + dottedI + `]*))*` + blank + `+` + digit + `+(?:\.` + digit + `+)?[smhd]?` +
	`|n` + letterI + `ce(?:` + blank + `+-n` + blank + `*-?` + digit + `+|` + blank + `+-` + digit + `+)?` +
	`|nohup` +
	`|stdbuf(?:` + blank + `+-[ioe` + dottedI + `]` + blank + `*[0-9LKMG]+)*` +
	`|` + letterI + `on` + letterI + `ce(?:` + blank + `+-[cn]` + blank + `*` + digit + `+)*` +
	`)` + blank + `+)*`

// Simple command prefix: env assignments, optional env, value-only wrappers, and optional path.
const consumerPrefix = `(?i)^` + blank + `*(?:[A-Z_` + dottedI + `][A-Z0-9_` + dottedI + `]*=` + solid + `+` + blank + `+)*(?:env` + blank +
	`+)?` + valueOnlyWrappers + programDir

var (
	// Consumers with quoted heredocs ignored by keyword checks (python and osascript bodies may invoke shells, so only keyword checks skip them).
	inertConsumer = regexp.MustCompile(consumerPrefix + `(?:python(?:3(?:\.` + digit + `+)*)?|osascr` + letterI + `pt|cat)(?:` + blank + `|$)`)
	// Consumers with pure-data quoted heredocs (cat only).
	dataConsumer = regexp.MustCompile(consumerPrefix + `cat(?:` + blank + `|$)`)
	// Safe text-filter commands allowed in pipelines after a heredoc (bare names only, excluding commands that execute subcommands or write files).
	pipeFilter = regexp.MustCompile(`^` + blank + `*(?:grep|egrep|fgrep|head|tail|uniq|wc|cut|tr|column|jq|cat)(?:` + blank + `|$)`)
)

// Line tokens that keep all heredoc bodies on the line visible (substitutions, subshells, braces).
var openerMarkers = []string{"$(", "`", "<(", ">(", "(", ")", "{", "}"}

// StripInertHeredocs blanks quoted heredoc bodies and terminators for python, osascript, and cat while preserving line breaks.
func StripInertHeredocs(command string) string {
	return replaceRanges(command, inertRanges(command, inertConsumer), true)
}

// StripDataHeredocs is like StripInertHeredocs but blanks only cat heredocs.
func StripDataHeredocs(command string) string {
	return replaceRanges(command, inertRanges(command, dataConsumer), true)
}

// DropInertHeredocs removes quoted heredoc bodies (keeping terminators) for python, osascript, and cat.
func DropInertHeredocs(command string) string {
	return replaceRanges(command, bodiesOnly(command, inertRanges(command, inertConsumer)), false)
}

// DropDataHeredocs removes only quoted cat heredoc bodies while keeping terminators.
func DropDataHeredocs(command string) string {
	return replaceRanges(command, bodiesOnly(command, inertRanges(command, dataConsumer)), false)
}

// HeredocBodies returns byte spans [start, end) for all heredoc bodies (excluding terminators), or false if unparseable.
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

// HeredocWrites iterates over each logical command line and its joined heredoc bodies, stopping at the first unparseable opener or unterminated body.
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

// inertRanges returns byte spans of inert heredoc bodies and terminators matching consumer, or nil if any opener is unparseable.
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

// marked reports whether masked contains any shell grouping or substitution marker.
func marked(masked string) bool {
	for _, marker := range openerMarkers {
		if strings.Contains(masked, marker) {
			return true
		}
	}
	return false
}

// feedsInertOwner reports whether the heredoc's owner matches consumer and any trailing pipeline uses only safe text filters.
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

// bodiesOnly trims each span to exclude the heredoc terminator line so openers remain paired.
func bodiesOnly(command string, ranges [][2]int) [][2]int {
	for i, r := range ranges {
		ranges[i][1] = lastLine(command, r[0], r[1])
	}
	return ranges
}

// lastLine returns the start byte offset of the last line in command[start:end].
func lastLine(command string, start, end int) int {
	if end-1 <= start {
		return start
	}
	return start + strings.LastIndexByte(command[start:end-1], '\n') + 1
}

// replaceRanges removes sorted ranges from command, replacing them with matching newlines when keep is true.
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

// spanEnd returns the index past a backslash-aware quoted span starting at cursor.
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

// maskQuotes blanks inert quoted spans while preserving double-quoted spans with command substitutions.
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

// heredocSpec describes a parsed heredoc delimiter and its options.
type heredocSpec struct {
	delimiter string
	tabs      bool
	quoted    bool
	opener    int
}

// heredocOperator parses a heredoc operator at index, returning false for bare <<, invalid quoting, or $ in the delimiter.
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

// fdAmpersand reports whether & at index is part of a file descriptor redirection.
func fdAmpersand(command string, at int) bool {
	return at == 0 || command[at-1] == '<' || command[at-1] == '>' || at+1 < len(command) && command[at+1] == '>'
}

// heredocOp records an unquoted shell control operator and its offset.
type heredocOp struct {
	at int
	op string
}

// heredocUnit summarizes a logical command line and its heredoc openers.
type heredocUnit struct {
	end     int
	specs   []heredocSpec
	unknown bool
	ops     []heredocOp
	owner   int
}

// scanHeredocUnit scans a single logical command line up to an unquoted, uncommented newline.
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

// commentStarts reports whether # at cursor begins a shell comment.
func commentStarts(command string, start, cursor int) bool {
	if cursor == start {
		return true
	}
	previous, _ := utf8.DecodeLastRuneInString(command[:cursor])
	return strs.Space(previous) || strings.ContainsRune(";&|()", previous)
}

// heredocClose returns the byte index after the matching heredoc terminator line, or -1 if unterminated.
func heredocClose(command string, start int, delimiter string, tabs, joins bool) int {
	cursor := min(start, len(command))
	var line []byte
	// Count of trailing backslashes ending the current line.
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
