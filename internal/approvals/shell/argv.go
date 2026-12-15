package shell

import (
	"strings"
	"unsafe"
)

// Word represents one word in a simple command: its byte span in text, raw text, and unquoted value. For redirections, Op stores the
// operator as written (2>, <<, &>) and the word holds its target or heredoc delimiter.
type Word struct {
	Start, End int
	Raw, Value string
	Op         string
}

// Heredoc reports whether the word is a heredoc or here-string delimiter.
func (w Word) Heredoc() bool {
	return strings.Contains(w.Op, "<<")
}

// redirectOperator returns the offset past a redirection operator at pos (optional fd digits, then >, >>, >|, >&, <, <>, <&, <<, <<- or
// <<<, or &> or &>> without digits), or -1. A '<' or '>' starting a process substitution is not a redirection.
func redirectOperator(text string, pos int) int {
	k := pos
	for k < len(text) && text[k] >= '0' && text[k] <= '9' {
		k++
	}
	rest := text[k:]
	if k == pos && strings.HasPrefix(rest, "&>") {
		if strings.HasPrefix(rest, "&>>") {
			return k + 3
		}
		return k + 2
	}
	for _, op := range []string{"<<<", "<<-", ">>", "<<", "<>", ">&", "<&", ">|"} {
		if strings.HasPrefix(rest, op) {
			return k + len(op)
		}
	}
	if strings.HasPrefix(rest, "<(") || strings.HasPrefix(rest, ">(") {
		return -1
	}
	if strings.HasPrefix(rest, "<") || strings.HasPrefix(rest, ">") {
		return k + 1
	}
	return -1
}

// Words parses the simple command starting at start up to an unquoted separator, newline, or comment. Unquoted redirection operators are
// paired with their target or heredoc delimiter as a single Word with Op set so sh -c >/dev/null 'x' parses as sh -c 'x'. Quoted '>' is
// treated as an ordinary word, and process substitutions <(...) or >(...) stay single words. ok is false on an unclosed quote or trailing
// backslash. Results are memoized per (text, start) within a detection call and must not be mutated by callers.
func (l Lexer) Words(text string, start int) ([]Word, bool) {
	if l.b == nil {
		return l.words(text, start)
	}
	key := wordsAt{textID{unsafe.StringData(text), len(text)}, start}
	if read, ok := l.b.words[key]; ok {
		l.spend(1)
		return read.words, read.ok
	}
	words, ok := l.words(text, start)
	l.b.words[key] = wordsRead{words, ok}
	return words, ok
}

// words parses the simple command at start on behalf of Words.
func (l Lexer) words(text string, start int) ([]Word, bool) {
	var out []Word
	pos := start
	for {
		at := skipSpace(text, pos)
		if at >= len(text) || strings.Contains(text[pos:at], "\n") && (len(out) > 0 || pos > start) || CommentAt(text, at) {
			break
		}
		if end := redirectOperator(text, at); end >= 0 {
			redirect := Word{Start: at, End: end, Raw: text[at:end], Op: text[at:end]}
			pos = end
			// A process substitution is a redirection's target as a whole (sh < <(echo x)).
			if target := skipSpace(text, end); (strings.HasPrefix(text[target:], "<(") || strings.HasPrefix(text[target:], ">(")) &&
				!strings.Contains(text[end:target], "\n") {
				if stop := l.parenEnd(text, target); stop >= 0 {
					redirect.End, redirect.Raw, redirect.Value, pos = stop, text[at:stop], text[target:stop], stop
					out = append(out, redirect)
					continue
				}
			}
			if ws, we, raw := l.ReadWord(text, end); ws < we && !strings.Contains(text[end:ws], "\n") {
				value, ok := unquote(raw)
				if !ok {
					return out, false
				}
				redirect.End, redirect.Raw, redirect.Value, pos = we, text[at:we], value, we
			}
			out = append(out, redirect)
			continue
		}
		if strings.HasPrefix(text[at:], "<(") || strings.HasPrefix(text[at:], ">(") {
			end := l.parenEnd(text, at)
			if end < 0 {
				return out, false
			}
			out = append(out, Word{Start: at, End: end, Raw: text[at:end], Value: text[at:end]})
			pos = end
			continue
		}
		ws, we, raw := l.ReadWord(text, at)
		if ws == we {
			break
		}
		value, ok := unquote(raw)
		if !ok {
			return out, false
		}
		out = append(out, Word{Start: ws, End: we, Raw: raw, Value: value})
		pos = we
	}
	return out, true
}

// unquote strips quotes and backslash escapes from a single shell word like SplitPunct without splitting it.
func unquote(raw string) (string, bool) {
	parts, err := SplitPunct(raw, "", false)
	if err != nil {
		return "", false
	}
	return strings.Join(parts, " "), true
}

// Argv returns the unquoted words from the simple command starting at start with redirections removed (see Words). ok is false on an
// unclosed quote or trailing backslash.
func (l Lexer) Argv(segment string, start int) ([]string, bool) {
	words, ok := l.Words(segment, start)
	if !ok {
		return nil, false
	}
	return Values(words), true
}

// Values extracts the unquoted argument vector from non-redirection words.
func Values(words []Word) []string {
	out := make([]string, 0, len(words))
	for _, w := range words {
		if w.Op == "" {
			out = append(out, w.Value)
		}
	}
	return out
}

// Arguments returns all non-redirection words.
func Arguments(words []Word) []Word {
	out := make([]Word, 0, len(words))
	for _, w := range words {
		if w.Op == "" {
			out = append(out, w)
		}
	}
	return out
}

// SplitCommands splits s into POSIX shell words the way SplitPunct(s, ";&|()", comments) does, keeping runs of ; & | ( ) as separate
// tokens, but drops every unquoted redirection operator with its target or heredoc delimiter (attached or separate), and never splits
// at the & of a redirection (2>&1, >&2, &>file).
func SplitCommands(s string, comments bool) ([]string, error) {
	var words []string
	var cur strings.Builder
	in, quoted, drop := false, false, false
	flush := func() {
		if in {
			if !drop {
				words = append(words, cur.String())
			}
			cur.Reset()
			in, quoted, drop = false, false, false
		}
	}
	for i := 0; i < len(s); {
		c := s[i]
		if c == '<' || c == '>' || c == '&' && i+1 < len(s) && s[i+1] == '>' {
			// Unquoted digits directly before the operator form its file descriptor, while any other in-progress word ends here.
			fd := c != '&' && in && !quoted && digitsOnly(cur.String())
			start := i
			if fd {
				start = i - cur.Len()
			}
			if end := redirectOperator(s, start); end >= 0 {
				if fd {
					cur.Reset()
					in = false
				} else {
					flush()
				}
				i = end
				for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
					i++
				}
				// The target is the next word, read with the same quoting rules and dropped.
				drop = true
				continue
			}
		}
		switch {
		case comments && c == '#' && !in:
			end := strings.IndexByte(s[i:], '\n')
			if end < 0 {
				i = len(s)
			} else {
				i += end
			}
		case c == '\'':
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				return nil, errUnclosed
			}
			cur.WriteString(s[i+1 : i+1+end])
			in, quoted, i = true, true, i+end+2
		case c == '"':
			i++
			closed := false
			for i < len(s) {
				d := s[i]
				if d == '"' {
					closed = true
					i++
					break
				}
				if d == '\\' && i+1 < len(s) && s[i+1] == '\n' {
					i += 2
					continue
				}
				if d == '\\' && i+1 < len(s) && strings.IndexByte("\"\\$`", s[i+1]) >= 0 {
					cur.WriteByte(s[i+1])
					i += 2
					continue
				}
				cur.WriteByte(d)
				i++
			}
			if !closed {
				return nil, errUnclosed
			}
			in, quoted = true, true
		case c == '\\':
			if i+1 >= len(s) {
				return nil, errDangling
			}
			if s[i+1] == '\n' {
				i += 2
				continue
			}
			cur.WriteByte(s[i+1])
			in, quoted, i = true, true, i+2
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f':
			flush()
			drop = false
			i++
		case strings.IndexByte(";&|()", c) >= 0:
			flush()
			drop = false
			j := i
			for j < len(s) && strings.IndexByte(";&|()", s[j]) >= 0 {
				j++
			}
			words = append(words, s[i:j])
			i = j
		case c == '<' || c == '>':
			// Keep '<' or '>' inside a non-redirection word (such as a process substitution opener) as part of the word.
			cur.WriteByte(c)
			in, i = true, i+1
		default:
			cur.WriteByte(c)
			in, i = true, i+1
		}
	}
	flush()
	return words, nil
}

// digitsOnly reports whether s is a non-empty run of ASCII digits.
func digitsOnly(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}
