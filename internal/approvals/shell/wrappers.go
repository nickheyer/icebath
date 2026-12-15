package shell

import (
	"cmp"
	"iter"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Wrapper-peeling and carrier-walking projections expose wrapped or carried commands at command position for hardline rules. Every
// wrapper is read through the one table in run.go.

// literalReaders lists commands that only copy quoted-delimiter heredocs as passive text.
var literalReaders = strs.Set("cat", "tee")

// Matches a heredoc opener with a single- or double-quoted delimiter and trailing header text.
var quotedHeredoc = regexp.MustCompile(`<<-?[ \t]*(?:'([A-Za-z0-9_.-]+)'|"([A-Za-z0-9_.-]+)")([^\n]*)\n`)

// Redirection operators ordered longest-first.
var redirectOperators = []string{">>", ">&", ">|", "<>", "<&", "<<<", ">", "<"}

const (
	// Maximum depth for nested carrier string extraction.
	maxCarrierDepth = 3
	// Maximum rm operands unquoted per rm invocation.
	maxRmOperands = 64
	// Maximum continuation lines inspected after a heredoc opener.
	maxHeaderContinuations = 8
	// Shell metacharacters that prevent unquoting an rm operand.
	rmOperandSyntax = ";|&()<>`"
)

// Rules provides detection rule variants, inline payloads, and rm operand offsets to HardlineVariants.
type Rules interface {
	// Variants yields normalized command variants, appending unread sources to capped.
	Variants(l Lexer, command string, capped *[]string) iter.Seq[string]
	// Payloads yields non-empty code strings executed via interpreter, shell, or program flags.
	Payloads(l Lexer, command string) iter.Seq[string]
	// RmOperands returns non-overlapping byte offsets immediately past each rm command and its flags.
	RmOperands(variant string) []int
	// Local reports that only commands run on this machine are read, leaving out those a wrapper runs on another machine or in a
	// container (ssh, docker exec).
	Local() bool
}

// SkipRedirects advances pos past any leading redirection operators and their target tokens.
func (l Lexer) SkipRedirects(text string, pos int) int {
	for {
		at := redirectEnd(text, pos)
		if at < 0 {
			return pos
		}
		start, end, _ := l.ReadWord(text, at)
		if start == end {
			return pos
		}
		pos = end
	}
}

// redirectEnd returns the offset past a redirection operator at pos (excluding heredocs and process substitutions), or -1.
func redirectEnd(text string, pos int) int {
	i := pos
	for i < len(text) {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == '\n' || !strs.Space(r) {
			break
		}
		i += size
	}
	j := decimalEnd(text, i)
	if j == i && j < len(text) && text[j] == '&' {
		j++
	}
	for _, operator := range redirectOperators {
		if !strings.HasPrefix(text[j:], operator) {
			continue
		}
		if end := j + len(operator); end == len(text) || text[end] != '<' && text[end] != '(' {
			return end
		}
	}
	return -1
}

// decimalEnd returns the offset after consecutive decimal digits starting at i.
func decimalEnd(text string, i int) int {
	for i < len(text) {
		r, size := utf8.DecodeRuneInString(text[i:])
		if decimalDigit(r) < 0 {
			break
		}
		i += size
	}
	return i
}

// timeoutDuration reports whether word is a valid GNU timeout duration (strtod syntax with optional s/m/h/d suffix).
func timeoutDuration(word string) bool {
	word = strings.TrimPrefix(word, "+")
	if rest, ok := foldedPrefix(word, "inf"); ok {
		if durationUnit(rest) {
			return true
		}
		if rest, ok = foldedPrefix(rest, "inity"); ok && durationUnit(rest) {
			return true
		}
	}
	if len(word) > 2 && word[0] == '0' && (word[1] == 'x' || word[1] == 'X') {
		digits := word[2:]
		if allHex(digits) || len(digits) > 1 && strings.IndexByte("smh", digits[len(digits)-1]) >= 0 && allHex(digits[:len(digits)-1]) {
			return true
		}
	}
	i := decimalEnd(word, 0)
	switch {
	case i < len(word) && word[i] == '.' && (i > 0 || decimalEnd(word, i+1) > i+1):
		i = decimalEnd(word, i+1)
	case i == 0:
		return false
	}
	if i < len(word) && (word[i] == 'e' || word[i] == 'E') {
		k := i + 1
		if k < len(word) && (word[k] == '+' || word[k] == '-') {
			k++
		}
		if end := decimalEnd(word, k); end > k {
			i = end
		}
	}
	return durationUnit(word[i:])
}

// foldedPrefix strips a case-folded ASCII prefix matching word, including Python's dotted/dotless i folding.
func foldedPrefix(text, word string) (string, bool) {
	for k := 0; k < len(word); k++ {
		r, size := utf8.DecodeRuneInString(text)
		c := rune(word[k])
		if size == 0 || r != c && r != c-'a'+'A' && !(c == 'i' && (r == 0x130 || r == 0x131)) {
			return "", false
		}
		text = text[size:]
	}
	return text, true
}

// durationUnit reports whether text is empty or a single s/m/h/d suffix.
func durationUnit(text string) bool {
	return text == "" || len(text) == 1 && strings.IndexByte("smhd", text[0]) >= 0
}

// allHex reports whether text is a non-empty hexadecimal string.
func allHex(text string) bool {
	return text != "" && !strings.ContainsFunc(text, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F')
	})
}

// wholeNumber reports whether word is a signed or unsigned integer.
func wholeNumber(word string) bool {
	if word != "" && (word[0] == '+' || word[0] == '-') {
		word = word[1:]
	}
	return word != "" && decimalEnd(word, 0) == len(word)
}

// screenList reports whether word is a screen list/wipe mode (-ls, -list, -wipe, or combined flags like -dls).
func screenList(word string) bool {
	if word == "-wipe" {
		return true
	}
	if len(word) < 3 || word[0] != '-' || strings.ContainsFunc(word[1:], func(r rune) bool { return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') }) {
		return false
	}
	for k := 1; k+1 < len(word); k++ {
		if strings.IndexByte("ScehpstT", word[k]) >= 0 {
			return false
		}
		if word[k] == 'l' && (word[k+1] == 's' || word[k+1] == 'i') {
			return true
		}
	}
	return false
}

// lastPiece returns the substring after the last slash or backslash.
func lastPiece(word string) string {
	return word[strings.LastIndexAny(word, `\/`)+1:]
}

// lowerName lowercases word using Python str.lower semantics for dotted capital I (U+0130).
func lowerName(word string) string {
	return strings.ToLower(strings.ReplaceAll(word, string(rune(0x130)), "i"+string(rune(0x307))))
}

// WrapperEnd returns the byte offset of the command after any leading exec wrappers, or start if none apply.
// When wrappers is non-nil, it appends the offset of each wrapper token encountered.
// Using the wrapper table, it follows the first unambiguous run or otherwise the latest-starting run (stripping the most prefix).
// Non-executing wrappers (queries or invalid numeric options) leave text unchanged, and shell-string wrappers (env -S) remain intact for carriedVariants.
func (l Lexer) WrapperEnd(text string, start int, wrappers *[]int) int {
	found, _ := l.Words(text, start)
	args := Arguments(found)
	// The word at k is the first one after a leading redirection, assignment or wrapper.
	seen := len(found) > 0 && found[0].Op != ""
	k := 0
	for depth := 0; ; depth++ {
		for k < len(args) && Assignment(args[k].Raw) {
			k, seen = k+1, true
		}
		if k >= len(args) || depth > maxWrapperDepth {
			// Trailing prefixes with no command execute nothing.
			return start
		}
		w := args[k]
		name := l.Deobfuscate(w.Raw)
		if _, ok := WrapperName(name); !ok {
			if seen {
				return w.Start
			}
			return start
		}
		wrapperStart := start
		if seen {
			wrapperStart = w.Start
		}
		if wrappers != nil {
			*wrappers = append(*wrappers, w.Start)
		}
		runs := l.Runs(name, WordValues(args[k+1:]))
		next := followedRun(runs, len(args)-k-1)
		switch {
		case next >= 0:
			k, seen = k+1+runs[next].At, true
		case slices.ContainsFunc(runs, func(r Run) bool { return r.Shell }):
			return wrapperStart
		default:
			return start
		}
	}
}

// followedRun picks which run index WrapperEnd strips to (or -1): among full-tail argument-vector runs, prefers the first unambiguous run
// or else the latest-starting one. Early-ending runs (find -exec ... ;), remote runs, rejected-option runs, and wordless stdin runs are
// left for carrierPayloads instead of prefix stripping.
func followedRun(runs []Run, last int) int {
	next := -1
	for i, run := range runs {
		switch {
		case run.Shell || run.End != last || run.End <= run.At || run.Fill != "" || run.Remote || run.Rejected:
		case !run.Guess:
			if next < 0 || runs[next].Guess {
				next = i
			}
		case next < 0 || runs[next].Guess && run.At > runs[next].At:
			next = i
		}
	}
	return next
}

// StripWrappers replaces each leading exec-wrapper chain with a single space so wrapped verbs land at command position.
func (l Lexer) StripWrappers(text string) string {
	// Starts may arrive out of offset order (e.g., if bodies), so sort and deduplicate overlapping spans.
	var cuts [][2]int
	for start := range l.Starts(text) {
		if end := l.WrapperEnd(text, start, nil); end > start {
			cuts = append(cuts, [2]int{start, end})
		}
	}
	slices.SortFunc(cuts, func(a, b [2]int) int { return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1])) })
	var edits []Edit
	last := -1
	for _, cut := range cuts {
		if cut[0] >= last {
			edits = append(edits, Edit{Start: cut[0], End: cut[1], Text: " "})
			last = cut[1]
		}
	}
	return Splice(text, edits)
}

// Wrapped pairs a wrapper-launched shell text string with its originating Run. Followed is true when StripWrappers already stripped the
// wrapper down to this run so it sits in command position.
type Wrapped struct {
	Text     string
	Run      Run
	Followed bool
}

// WrappedText extracts every command launched by the wrapper at start as shell text across all option interpretations: shell strings
// (su -c, env -S, watch, ssh) and literal argument vectors (such as find -exec ... ; with {} substituted). Runs with unseen programs
// (such as bare sed e) mark the scan incomplete.
func (l Lexer) WrappedText(text string, start int) []Wrapped {
	found, _ := l.Words(text, start)
	args := Arguments(found)
	if len(args) == 0 {
		return nil
	}
	name := l.Deobfuscate(args[0].Raw)
	if _, ok := WrapperName(name); !ok {
		return nil
	}
	runs := l.Runs(name, WordValues(args[1:]))
	followed := followedRun(runs, len(args)-1)
	var out []Wrapped
	index := map[string]int{}
	for i, run := range runs {
		// The pipeline reader decides a run that executes standard input, since it may see the input (see Run.Executes).
		if run.Unknown != "" && !run.Executes() {
			l.Unread(run.Unknown)
		}
		code := run.Code
		// Wordless runs (such as make reading a makefile from stdin) have no inline command text to extract here.
		if !run.Shell && run.End > run.At && run.At < len(args)-1 {
			first, last := args[1+run.At], args[min(run.End, len(args)-1)]
			code = text[first.Start:last.End]
			if run.Fill != "" {
				code = strings.ReplaceAll(code, "{}", Join(run.Fill))
			}
		}
		if code == "" {
			continue
		}
		l.spend(len(code) + 1)
		if at, ok := index[code]; ok {
			out[at].Followed = out[at].Followed || i == followed
			continue
		}
		index[code] = len(out)
		out = append(out, Wrapped{code, run, i == followed})
	}
	return out
}

// carrierPayloads yields inline interpreter and shell -c strings plus wrapped commands from WrappedText so unstrippable wrappers
// (find -exec, watch, ssh, unknown options) still expose their inner commands at command position, excluding the run StripWrappers already
// stripped to. When r.Local is set, remote and container runs are skipped.
func (l Lexer) carrierPayloads(command string, r Rules) iter.Seq[string] {
	return func(yield func(string) bool) {
		for payload := range r.Payloads(l, command) {
			if payload != "" && l.Candidate() && !yield(payload) {
				return
			}
		}
		for segment := range l.Segments(command) {
			for word := range l.CommandWords(segment) {
				if r.Local() && word.Remote {
					continue
				}
				for _, wrapped := range l.WrappedText(segment[:max(word.Limit, word.End)], word.Start) {
					if wrapped.Followed || r.Local() && wrapped.Run.Remote {
						continue
					}
					if l.Candidate() && !yield(wrapped.Text) {
						return
					}
				}
			}
		}
	}
}

// carriedVariants yields variants of carried command strings up to maxCarrierDepth levels deep, both raw and wrapper-stripped. Command
// strings carried deeper than that are not read, and the scan is marked incomplete.
func (l Lexer) carriedVariants(command string, r Rules, capped *[]string) iter.Seq[string] {
	return func(yield func(string) bool) {
		seen := map[string]bool{command: true}
		frontier := []string{command}
		for range maxCarrierDepth {
			var nested []string
			for _, source := range frontier {
				for payload := range l.carrierPayloads(source, r) {
					if seen[payload] {
						continue
					}
					seen[payload] = true
					for variant := range r.Variants(l, payload, capped) {
						if !yield(variant) {
							return
						}
					}
					payload = blankLiteral(payload)
					nested = append(nested, payload)
					peeled := l.StripWrappers(payload)
					for variant := range r.Variants(l, peeled, capped) {
						if !yield(variant) {
							return
						}
					}
					if !seen[peeled] {
						seen[peeled] = true
						nested = append(nested, peeled)
					}
				}
			}
			frontier = nested
		}
		for _, source := range frontier {
			for payload := range l.carrierPayloads(source, r) {
				if !seen[payload] {
					l.Unread("command strings nested deeper than the analyzer allows")
					return
				}
			}
		}
	}
}

// HardlineVariants yields deduplicated command variants for hardline floor evaluation: direct variants, wrapper-stripped forms,
// carried payloads, and dequoted rm operand forms. Unread sources are appended to capped.
func (l Lexer) HardlineVariants(command string, r Rules, capped *[]string) iter.Seq[string] {
	return func(yield func(string) bool) {
		masked := blankLiteral(l.MaskQuotedNewlines(command))
		stripped := l.StripWrappers(masked)
		blanked := blankLiteral(command)
		seen := map[string]bool{}
		emit := func(variant string) bool {
			plain := variant
			if strings.Contains(strings.ToLower(variant), "rm") {
				plain = l.dequoteRm(variant, r.RmOperands(variant))
			}
			for _, candidate := range [2]string{variant, plain} {
				if seen[candidate] {
					continue
				}
				seen[candidate] = true
				if !yield(candidate) {
					return false
				}
			}
			return true
		}
		for variant := range r.Variants(l, command, capped) {
			if !emit(variant) {
				return
			}
		}
		if stripped != masked {
			for variant := range r.Variants(l, stripped, capped) {
				if !emit(variant) {
					return
				}
			}
			for variant := range l.carriedVariants(stripped, r, capped) {
				if !emit(variant) {
					return
				}
			}
		}
		for variant := range l.carriedVariants(blanked, r, capped) {
			if !emit(variant) {
				return
			}
		}
	}
}

// blankLiteral blanks literal heredoc bodies byte-for-byte while preserving newlines.
func blankLiteral(text string) string {
	spans := LiteralHeredocs(text)
	if len(spans) == 0 {
		return text
	}
	out := []byte(text)
	for _, span := range spans {
		for i := span[0]; i < span[1]; i++ {
			if out[i] != '\n' {
				out[i] = ' '
			}
		}
	}
	return string(out)
}

// dequoteRm unquotes rm operand words unless unquoting would introduce whitespace, shell operators, or unquoted globs.
func (l Lexer) dequoteRm(variant string, ends []int) string {
	var edits []Edit
	cursor := 0
	for _, pos := range ends {
		if pos < cursor {
			continue
		}
		for range maxRmOperands {
			start, end, word := l.ReadWord(variant, pos)
			if start == end {
				break
			}
			if strings.ContainsAny(word, `'"`) && !l.quotedGlob(word) {
				plain := l.StripSyntax(word)
				if plain != "" && !strings.ContainsFunc(plain, func(r rune) bool { return strs.Space(r) || strings.ContainsRune(rmOperandSyntax, r) }) {
					edits = append(edits, Edit{Start: start, End: end, Text: plain})
				}
			}
			pos = end
		}
		cursor = pos
	}
	if len(edits) == 0 {
		return variant
	}
	return Splice(variant, edits)
}

// quotedGlob reports whether word contains a glob character (*, ?, or [) inside quotes.
func (l Lexer) quotedGlob(word string) bool {
	for step := range l.Scan(word, 0, -1, Options{}) {
		if step.Kind == Char && step.Quote != 0 && strings.IndexByte("*?[", word[step.I]) >= 0 {
			return true
		}
	}
	return false
}

// continuedLine reports whether line ends with an unescaped trailing backslash.
func continuedLine(line string) bool {
	return (len(line)-len(strings.TrimRight(line, `\`)))%2 == 1
}

// LiteralHeredocs returns byte spans of quoted-delimiter heredoc bodies read passively by cat or tee.
// Heredoc bodies on continued lines with |, ;, or &, or exceeding maxHeaderContinuations, are excluded.
func LiteralHeredocs(text string) [][2]int {
	var spans [][2]int
	cursor := 0
	for _, m := range quotedHeredoc.FindAllStringSubmatchIndex(text, -1) {
		if m[0] < cursor {
			continue
		}
		lineStart := strings.LastIndexByte(text[:m[0]], '\n') + 1
		head := text[lineStart:m[0]]
		words := strings.FieldsFunc(head[strings.LastIndexAny(head, ";&|(")+1:], strs.Space)
		if len(words) == 0 || !literalReaders[lowerName(Base(words[0]))] {
			continue
		}
		delimiter := ""
		if m[2] >= 0 {
			delimiter = text[m[2]:m[3]]
		} else {
			delimiter = text[m[4]:m[5]]
		}
		// Follow backslash-newline continuations on the opener line before locating the body start.
		header, bodyStart := text[m[6]:m[7]], m[1]
		for range maxHeaderContinuations + 1 {
			if !continuedLine(header) || strings.ContainsAny(header, "|;&") {
				break
			}
			lineEnd := len(text)
			if bodyStart < len(text) {
				if k := strings.IndexByte(text[bodyStart:], '\n'); k >= 0 {
					lineEnd = bodyStart + k
				}
			}
			piece := ""
			if bodyStart < lineEnd {
				piece = text[bodyStart:lineEnd]
			}
			header, bodyStart = header[:len(header)-1]+piece, lineEnd+1
		}
		if strings.ContainsAny(header, "|;&") || continuedLine(header) || bodyStart > len(text) {
			continue
		}
		closeStart, closeEnd := len(text), len(text)
		for at := bodyStart; ; {
			end := len(text)
			if k := strings.IndexByte(text[at:], '\n'); k >= 0 {
				end = at + k
			}
			if strings.TrimLeft(text[at:end], "\t") == delimiter {
				closeStart, closeEnd = at, end
				break
			}
			if end == len(text) {
				break
			}
			at = end + 1
		}
		cursor = closeEnd
		spans = append(spans, [2]int{bodyStart, closeStart})
	}
	return spans
}
