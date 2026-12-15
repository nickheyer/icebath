package shell

import (
	"encoding/base64"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Static standard-input extraction for shells, interpreters, xargs, and make: handles here-strings, here-documents, literal upstream
// pipeline output, and literal process substitution output.

// Input is what one command reads on its standard input.
type Input struct {
	// Text is the input when Known.
	Text string
	// Known reports that the input is text written on the command line or produced from it by a program the reader models.
	Known bool
	// File is the file a < redirection reads, when the input comes from one.
	File string
	// Fed reports that stdin comes from a pipe, redirection, or here-document rather than the terminal.
	Fed bool
}

// Maximum bytes of literal output or decoded text one producer yields to the reader.
const maxProduced = 1 << 20

// Input returns what the command at start of text reads on standard input: its own here-string, here-document or < redirection (the
// last one wins, as in the shell), or else the output of the pipeline stage before it.
func (l Lexer) Input(text string, start int) Input {
	return l.input(text, start, 0)
}

// input is Input tracking producer chain depth so deeply chained pipes and process substitutions hit maxProducers.
func (l Lexer) input(text string, start, depth int) Input {
	limit := len(text)
	for region := range l.regions(text) {
		if region[0] == start {
			limit = region[1]
			break
		}
	}
	words, ok := l.Words(text[:limit], start)
	if !ok {
		return Input{Fed: true}
	}
	var in Input
	redirected := false
	for k, w := range words {
		op := strings.TrimLeft(w.Op, "0123456789")
		if fd := w.Op[:len(w.Op)-len(op)]; w.Op == "" || fd != "" && fd != "0" || !strings.HasPrefix(op, "<") {
			continue
		}
		switch op {
		case "<<<":
			// A here-string may be ANSI-C quoted ($'x\ny'), which the word's value leaves undecoded.
			value := w.Value
			if target := strings.TrimLeft(w.Raw[len(w.Op):], " \t"); strings.Contains(target, "$'") {
				if decoded, ok := unquote(ExpandANSIC(target)); ok {
					value = decoded
				}
			}
			in, redirected = Input{Text: value + "\n", Known: true, Fed: true}, true
		case "<<", "<<-":
			body, found := l.heredocBody(text, words, k)
			in, redirected = Input{Text: body, Known: found, Fed: true}, true
		case "<":
			in, redirected = Input{File: w.Value, Fed: true}, true
			if strings.HasPrefix(w.Value, "<(") {
				in = l.substitutedAt(w.Value, depth+1)
			}
		default:
			// <& duplicates another descriptor and <> opens a file read-write: what arrives there is not on the line.
			in, redirected = Input{Fed: true}, true
		}
	}
	if redirected {
		return in
	}
	if producer, piped := l.piped(text, start); piped {
		if producer < 0 {
			return Input{Fed: true}
		}
		return l.output(text, producer, depth+1)
	}
	return Input{}
}

// Substituted returns what a process substitution <(command) gives the program reading it: the literal output of its command.
func (l Lexer) Substituted(word string) Input {
	return l.substitutedAt(word, 0)
}

// substitutedAt returns the input a process substitution <(command) gives at producer chain depth.
func (l Lexer) substitutedAt(word string, depth int) Input {
	inner := strings.TrimSuffix(strings.TrimPrefix(word, "<("), ")")
	return l.output(inner, 0, depth)
}

// Output returns the literal output of the command at start of text, the way Input reads a pipeline stage.
func (l Lexer) Output(text string, start int) Input {
	return l.output(text, start, 0)
}

// Maximum producers chained through pipes, decoders or here-documents that one output reads through.
const maxProducers = 16

// output returns what the command at start of text writes on standard output when that is literal: echo and printf of literal words,
// cat, tee, rev and the decoders (base64 -d, xxd -r, openssl base64 -d, basenc, tr) of literal input. Anything else is unknown.
func (l Lexer) output(text string, start, depth int) Input {
	if depth > maxProducers {
		l.Unread("pipeline stages chained deeper than the analyzer allows")
		return Input{Fed: true}
	}
	limit := len(text)
	for region := range l.regions(text) {
		if region[0] == start {
			limit = region[1]
			break
		}
	}
	words, ok := l.Words(text[:limit], start)
	if !ok {
		return Input{Fed: true}
	}
	args := Values(words)
	k := 0
	for k < len(args) && Assigns(args[k]) {
		k++
	}
	if k >= len(args) {
		return Input{Fed: true}
	}
	name := lowerName(Base(args[k]))
	rest := args[k+1:]
	var produced string
	known := false
	switch name {
	case "echo":
		produced, known = echoOutput(rest)
	case "printf":
		produced, known = printfOutput(rest)
	case "cat", "tac", "rev", "head", "tail", "base64", "basenc", "xxd", "openssl":
		// Reject any file operand or input-file option so decoy stdin cannot hide data read from disk.
		if !readsStdinOnly(name, rest) {
			return Input{Fed: true}
		}
		fallthrough
	case "tee", "tr":
		in := l.input(text, start, depth)
		if !in.Known {
			return Input{Fed: true}
		}
		produced, known = transformed(name, rest, in.Text)
	}
	if !known {
		return Input{Fed: true}
	}
	if len(produced) > maxProduced {
		l.Unread("a pipeline produces more text than the analyzer allows")
		return Input{Fed: true}
	}
	l.spend(utf8.RuneCountInString(produced) + 1)
	return Input{Text: produced, Known: true, Fed: true}
}

// readsStdinOnly reports whether a filter or decoder invoked with args reads only from standard input without any input file operands.
func readsStdinOnly(name string, args []string) bool {
	switch name {
	case "cat", "tac", "rev", "head", "tail":
		for i := 0; i < len(args); i++ {
			arg := args[i]
			if arg == "--" {
				return i+1 >= len(args)
			}
			if (arg == "-n" || arg == "-c" || arg == "--lines" || arg == "--bytes") && i+1 < len(args) {
				i++
				continue
			}
			if arg != "-" && !strings.HasPrefix(arg, "-") {
				return false
			}
		}
		return true
	case "base64", "basenc":
		for i := 0; i < len(args); i++ {
			arg := args[i]
			switch {
			case arg == "--":
				return i+1 >= len(args)
			case arg == "-":
				continue
			case strings.HasPrefix(arg, "--"):
				opt, _, eq := strings.Cut(arg, "=")
				if opt == "--input" {
					return false
				}
				if (opt == "--wrap" || opt == "--break" || opt == "--output") && !eq && i+1 < len(args) {
					i++
				}
			case strings.HasPrefix(arg, "-"):
				for k := 1; k < len(arg); k++ {
					switch arg[k] {
					case 'w', 'b', 'o':
						if k == len(arg)-1 && i+1 < len(args) {
							i++
						}
						k = len(arg)
					case 'i':
						// BSD/macOS base64 takes an input file via -i, so reject attached paths like -i/tmp/x.
						if strings.Trim(arg[1:], "idD") != "" {
							return false
						}
					}
				}
			default:
				return false
			}
		}
		return true
	case "xxd":
		for i := 0; i < len(args); i++ {
			arg := args[i]
			switch {
			case arg == "--":
				return i+1 >= len(args)
			case arg == "-":
				continue
			case arg == "-c" || arg == "-cols" || arg == "-g" || arg == "-groupsize" || arg == "-n" || arg == "-name" || arg == "-R":
				if i+1 < len(args) {
					i++
				}
			case arg == "-s" || arg == "-seek" || arg == "-l" || arg == "-len" || arg == "-o" || arg == "-offset":
				return false
			case strings.HasPrefix(arg, "-"):
			default:
				return false
			}
		}
		return true
	case "openssl":
		if len(args) == 0 || args[0] != "base64" && args[0] != "enc" {
			return false
		}
		for _, arg := range args[1:] {
			switch arg {
			case "-d", "-base64", "-a", "-A", "-nopad":
			default:
				return false
			}
		}
		return true
	}
	return false
}

// piped reports whether '|' or '|&' precedes the command at start and returns the start offset for the upstream simple command,
// or -1 if the preceding stage is an unmodeled compound command (group, subshell, or loop).
func (l Lexer) piped(text string, start int) (int, bool) {
	at := start - 1
	for at >= 0 && (text[at] == ' ' || text[at] == '\t' || text[at] == '\n' || text[at] == '\r') {
		at--
	}
	if at >= 0 && text[at] == '&' && at > 0 && text[at-1] == '|' {
		at--
	}
	if at < 0 || text[at] != '|' || at > 0 && text[at-1] == '|' || at > 0 && text[at-1] == '>' {
		return 0, false
	}
	limit := -1
	for region := range l.regions(text) {
		if region[0] == start {
			limit = region[1]
			break
		}
	}
	producer := -1
	for region := range l.regions(text) {
		if region[1] == limit && region[0] < at && region[0] > producer {
			producer = region[0]
		}
	}
	if producer < 0 {
		return -1, true
	}
	words, ok := l.Words(text[:at], producer)
	if !ok || len(words) == 0 || strings.TrimSpace(text[words[len(words)-1].End:at]) != "" {
		return -1, true
	}
	// A compound-command closer directly before '|' indicates a group, subshell, loop, conditional, or case block with unmodeled output.
	switch words[0].Raw {
	case "}", ")", "fi", "done", "esac":
		return -1, true
	}
	return producer, true
}

// Pipeline returns the start offset for the first simple command in the pipeline feeding start, or -1 if no pipe precedes start, an
// upstream stage is an unmodeled compound command, or the pipeline exceeds maxProducers stages.
func (l Lexer) Pipeline(text string, start int) int {
	first := -1
	for at, stages := start, 0; stages <= maxProducers; stages++ {
		producer, piped := l.piped(text, at)
		if !piped {
			return first
		}
		if producer < 0 {
			return -1
		}
		first, at = producer, producer
	}
	return -1
}

// heredocBody extracts the body for the k-th here-document operator in words from lines following the command line, skipping earlier
// here-document bodies on the same line. '<<-' strips leading tabs.
func (l Lexer) heredocBody(text string, words []Word, k int) (string, bool) {
	line := strings.IndexByte(text[words[k].End:], '\n')
	if line < 0 {
		return "", false
	}
	at := words[k].End + line + 1
	for j, w := range words {
		if !strings.Contains(w.Op, "<<") || strings.HasSuffix(w.Op, "<<<") {
			continue
		}
		body, end, found := heredocAt(text, at, w.Value, strings.HasSuffix(w.Op, "-"))
		if j == k {
			l.spend(utf8.RuneCountInString(body) + 1)
			return body, found
		}
		at = end
	}
	return "", false
}

// heredocAt reads a here-document body starting at offset at up to a line holding delimiter alone (after leading tabs when tabs is
// set), and returns the body, the offset past the delimiter line, and whether the delimiter was found.
func heredocAt(text string, at int, delimiter string, tabs bool) (string, int, bool) {
	var b strings.Builder
	for at <= len(text) {
		end := strings.IndexByte(text[at:], '\n')
		next := len(text) + 1
		line := text[at:]
		if end >= 0 {
			line, next = text[at:at+end], at+end+1
		}
		check := line
		if tabs {
			check = strings.TrimLeft(line, "\t")
			line = check
		}
		if check == delimiter {
			return b.String(), min(next, len(text)), true
		}
		b.WriteString(line)
		b.WriteByte('\n')
		if end < 0 {
			break
		}
		at = next
	}
	return b.String(), len(text), false
}

// echoOutput returns what echo prints for args: the words joined by spaces and a newline, with -n dropping the trailing newline and -e
// enabling backslash escapes (-E disabling them, last flag wins). When backslashes appear without -e, shells disagree on whether escapes
// expand (bash defaults to literal unless xpg_echo is on, while dash and zsh expand them), so echoOutput returns unknown rather than
// guessing or letting \c hide trailing text.
func echoOutput(args []string) (string, bool) {
	newline, escapes := true, false
	for len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' && strings.Trim(args[0][1:], "neE") == "" {
		for i := 1; i < len(args[0]); i++ {
			switch args[0][i] {
			case 'n':
				newline = false
			case 'e':
				escapes = true
			case 'E':
				escapes = false
			}
		}
		args = args[1:]
	}
	out := strings.Join(args, " ")
	if strings.Contains(out, `\`) {
		if !escapes {
			return "", false
		}
		expanded, stopped, trailing := backslashEscapes(out, true)
		if stopped {
			// Shells such as BSD sh ignore -e and still print text after \c, so trailing text after \c cannot be trusted as suppressed.
			if strings.TrimSpace(trailing) != "" {
				return "", false
			}
			return expanded, true
		}
		out = expanded
	}
	if newline {
		out += "\n"
	}
	return out, true
}

// backslashEscapes expands C escapes the way echo -e and printf %b do: \n, \t, \\, \0NNN, \xHH, \uHHHH, \UHHHHHHHH and the rest.
// When stop is true, \c ends output and returns stopped=true along with any remaining text after \c.
func backslashEscapes(text string, stop bool) (expanded string, stopped bool, trailing string) {
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c != '\\' || i+1 >= len(text) {
			b.WriteByte(c)
			continue
		}
		i++
		switch e := text[i]; e {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case 'a':
			b.WriteByte('\a')
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'v':
			b.WriteByte('\v')
		case 'e', 'E':
			b.WriteByte(0x1b)
		case '\\':
			b.WriteByte('\\')
		case 'c':
			if stop {
				return b.String(), true, text[i+1:]
			}
			b.WriteString(`\c`)
		case 'x':
			j := i + 1
			for j < len(text) && j < i+3 && strings.IndexByte("0123456789abcdefABCDEF", text[j]) >= 0 {
				j++
			}
			if n, err := strconv.ParseUint(text[i+1:j], 16, 8); err == nil && j > i+1 {
				b.WriteByte(byte(n))
				i = j - 1
			} else {
				b.WriteString(`\x`)
			}
		case 'u', 'U':
			want := 4
			if e == 'U' {
				want = 8
			}
			j := i + 1
			for j < len(text) && j < i+1+want && strings.IndexByte("0123456789abcdefABCDEF", text[j]) >= 0 {
				j++
			}
			if j > i+1 {
				if n, err := strconv.ParseUint(text[i+1:j], 16, 32); err == nil && n <= utf8.MaxRune && utf8.ValidRune(rune(n)) {
					b.WriteRune(rune(n))
					i = j - 1
					continue
				}
			}
			b.WriteByte('\\')
			b.WriteByte(e)
		case '0', '1', '2', '3', '4', '5', '6', '7':
			j := i
			if e == '0' {
				j++
			}
			start := j
			for j < len(text) && j < start+3 && text[j] >= '0' && text[j] <= '7' {
				j++
			}
			n, _ := strconv.ParseUint("0"+text[start:j], 8, 16)
			b.WriteByte(byte(n))
			i = j - 1
		default:
			b.WriteByte('\\')
			b.WriteByte(e)
		}
	}
	return b.String(), false, ""
}

// printfOutput returns what printf prints: the format applied to the arguments, reused while arguments remain. %s and %b print an
// argument (%b expanding its escapes), the number conversions print it as written, and %% prints %.
func printfOutput(args []string) (string, bool) {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) > 0 && strings.HasPrefix(args[0], "-v") {
		return "", false
	}
	if len(args) == 0 {
		return "", false
	}
	format, values := args[0], args[1:]
	var b strings.Builder
	for {
		used := 0
		for i := 0; i < len(format); i++ {
			c := format[i]
			if c == '\\' && i+1 < len(format) {
				// The escape runs to the end of its digits: \0 and up to three octal digits, up to three octal digits, \x and up to two
				// hex digits, \u and up to four hex digits, \U and up to eight hex digits, or one character.
				j, digits, most := i+2, "", 0
				switch e := format[i+1]; {
				case e == 'x':
					digits, most = "0123456789abcdefABCDEF", 2
				case e == 'u':
					digits, most = "0123456789abcdefABCDEF", 4
				case e == 'U':
					digits, most = "0123456789abcdefABCDEF", 8
				case e == '0':
					digits, most = "01234567", 3
				case e >= '1' && e <= '7':
					digits, most, j = "01234567", 2, i+2
				}
				for n := 0; n < most && j < len(format) && strings.IndexByte(digits, format[j]) >= 0; n++ {
					j++
				}
				piece, _, _ := backslashEscapes(format[i:j], false)
				b.WriteString(piece)
				i = j - 1
				continue
			}
			if c != '%' || i+1 >= len(format) {
				b.WriteByte(c)
				continue
			}
			j := i + 1
			for j < len(format) && strings.IndexByte("-+ #0123456789.*", format[j]) >= 0 {
				j++
			}
			if j >= len(format) {
				b.WriteString(format[i:])
				break
			}
			verb := format[j]
			i = j
			if verb == '%' {
				b.WriteByte('%')
				continue
			}
			value := ""
			if used < len(values) {
				value = values[used]
			}
			used++
			if verb == 'b' {
				expanded, stopped, _ := backslashEscapes(value, true)
				b.WriteString(expanded)
				if stopped {
					return b.String(), true
				}
				continue
			}
			b.WriteString(value)
		}
		values = values[min(used, len(values)):]
		if used == 0 || len(values) == 0 || b.Len() > maxProduced {
			break
		}
	}
	return b.String(), true
}

// transformed returns what a pass-through or decoding program writes for input: cat, tee, head and tail copy it, tac and rev reverse
// it, base64 -d, basenc --base64 -d, xxd -r -p, openssl base64 -d (or enc -d -base64) decode it, and tr maps characters between two
// literal sets. Any other use is unknown.
func transformed(name string, args []string, input string) (string, bool) {
	has := func(options ...string) bool {
		return slices.ContainsFunc(args, func(a string) bool { return slices.Contains(options, a) })
	}
	switch name {
	case "cat", "tee", "head", "tail":
		return input, true
	case "tac":
		lines := strings.SplitAfter(strings.TrimSuffix(input, "\n"), "\n")
		slices.Reverse(lines)
		return strings.Join(lines, "") + "\n", true
	case "rev":
		var b strings.Builder
		for _, line := range strings.Split(strings.TrimSuffix(input, "\n"), "\n") {
			runes := []rune(line)
			slices.Reverse(runes)
			b.WriteString(string(runes))
			b.WriteByte('\n')
		}
		return b.String(), true
	case "base64", "basenc":
		if !has("-d", "--decode", "-D", "-di", "-id") || name == "basenc" && !has("--base64", "--base64url") {
			return "", false
		}
		return base64Decoded(input)
	case "openssl":
		if !(has("base64") || has("enc") && has("-base64", "-a")) || !has("-d") {
			return "", false
		}
		return base64Decoded(input)
	case "xxd":
		hasR := has("-r", "-revert") || slices.ContainsFunc(args, func(a string) bool { return a == "-rp" || a == "-pr" })
		hasP := has("-p", "-ps", "-plain", "-postscript") || slices.ContainsFunc(args, func(a string) bool { return a == "-rp" || a == "-pr" })
		if !hasR || !hasP {
			return "", false
		}
		data, err := hex.DecodeString(strings.Join(strings.Fields(input), ""))
		return string(data), err == nil
	case "tr":
		var sets []string
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				return "", false
			}
			sets = append(sets, a)
		}
		if len(sets) != 2 {
			return "", false
		}
		from, to := trSet(sets[0]), trSet(sets[1])
		if len(from) == 0 || len(to) == 0 {
			return "", false
		}
		return strings.Map(func(r rune) rune {
			if k := slices.Index(from, r); k >= 0 {
				return to[min(k, len(to)-1)]
			}
			return r
		}, input), true
	}
	return "", false
}

// base64Decoded decodes base64 text with its line breaks and padding read leniently, the way base64 -d does.
func base64Decoded(input string) (string, bool) {
	plain := strings.Join(strings.Fields(input), "")
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if data, err := encoding.DecodeString(plain); err == nil {
			return string(data), true
		}
	}
	return "", false
}

// trSet expands a tr character set including a-z ranges. Character classes like [:upper:] are unsupported and return empty.
func trSet(set string) []rune {
	if strings.Contains(set, "[:") {
		return nil
	}
	runes := []rune(set)
	var out []rune
	for i := 0; i < len(runes); i++ {
		if i+2 < len(runes) && runes[i+1] == '-' && runes[i] <= runes[i+2] {
			for r := runes[i]; r <= runes[i+2]; r++ {
				out = append(out, r)
			}
			i += 2
			continue
		}
		out = append(out, runes[i])
	}
	return out
}
