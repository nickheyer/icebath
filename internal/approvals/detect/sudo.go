package detect

import (
	"cmp"
	"iter"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// StdinPassword is the refusal description when sudo reads a password from stdin without a configured profile password.
const StdinPassword = "sudo password guessing via stdin (sudo -S/--stdin)"

// Executables that accept sudo's option grammar.
var sudoWords = strs.Set("sudo", "sudoedit")

var (
	// ${NAME} expansion that env -S expands from the runtime environment.
	envExpansion = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*\}`)
	// Hint matching short option clusters containing S or --st... flags.
	stdinFlagHint = regexp.MustCompile(`-[A-Za-z]*S|--st`)
	// Linear fallback pattern matching a sudo segment containing an S-bundle or --st flag.
	sudoFallbackRest = regexp.MustCompile(`\A[^;&|\n]*?[` + strs.SpaceClass + `]['"]*-(?:[A-Za-z]*S|-st)`)
	// Replacer stripping backslashes and quotes for cheap pre-filtering.
	sudoQuoting = strings.NewReplacer(`\`, "", "'", "", `"`, "")
)

// Characters indicating shell expansion that could construct "sudo" or "-S" dynamically.
const expansionChars = "$`{"

// SudoStdin returns StdinPassword if command invokes sudo/sudoedit reading from stdin (-S/--stdin) and passwordSet is false.
// Falls back to linear scanning if the full lexer scan exceeds its budget.
func (r *Reader) SudoStdin(command string, passwordSet bool) string {
	if passwordSet || !r.mayRequestSudoStdin(command) {
		return ""
	}
	found := ""
	l := shell.New(command)
	if l.Run(func() { found = r.sudoScan(l, command) }) != nil {
		if sudoFallback(command) {
			return StdinPassword
		}
		return ""
	}
	return found
}

// mayRequestSudoStdin pre-filters commands to run the full sudo scan only when expansion characters or sudo + -S/--st hints appear.
func (r *Reader) mayRequestSudoStdin(command string) bool {
	if strings.ContainsAny(command, expansionChars) {
		return true
	}
	text := sudoQuoting.Replace(r.normalize(shell.Lexer{}, command))
	return strings.Contains(strings.ToLower(text), "sudo") && stdinFlagHint.MatchString(text)
}

// sudoScan checks command and its hardline variants (including case-body splits) for stdin-reading sudo invocations.
func (r *Reader) sudoScan(l shell.Lexer, command string) string {
	if parserLimitExceeded(command) {
		return ParserLimit
	}
	read := func(variant string) bool {
		marked := caseBodiesMarked(l, variant)
		return sudoInVariant(l, variant) || marked != variant && sudoInVariant(l, marked)
	}
	if read(command) {
		return StdinPassword
	}
	var capped []string
	for variant := range l.HardlineVariants(command, &floors{r: r}, &capped) {
		if read(variant) {
			return StdinPassword
		}
	}
	if len(capped) > 0 {
		return ParserLimit
	}
	return ""
}

// sudoInVariant checks command positions, unresolved env -S strings, and wrapper chains in variant for sudo -S/--stdin.
func sudoInVariant(l shell.Lexer, variant string) bool {
	for span := range l.CommandWords(variant) {
		if sudoWords[programWord(l, span.Word)] && sudoRequestsStdin(l, l.CommandAt(variant, span.Start)) {
			return true
		}
		if unprojectedEnvSplitRunsSudo(l, variant, span.Start, span.Word) {
			return true
		}
	}
	for start := range wrapperChainSudoStarts(l, variant) {
		if sudoRequestsStdin(l, l.CommandAt(variant, start)) {
			return true
		}
	}
	return false
}

// programWord extracts the lowercased executable basename from word.
func programWord(l shell.Lexer, word string) string {
	plain := l.Deobfuscate(word)
	return pythonLowerName(plain[strings.LastIndexAny(plain, `\/`)+1:])
}

// pythonLowerName lowercases text using Python str.lower behavior for dotted capital I (U+0130).
func pythonLowerName(text string) string {
	return strings.ToLower(strings.ReplaceAll(text, string(rune(0x130)), "i"+string(rune(0x307))))
}

// sudoRequestsStdin reports whether a sudo/sudoedit segment sets -S or --stdin before its target command.
// Respects getopt bundles, valued options, unambiguous long prefixes, NAME=value assignments, and interspersed redirections.
func sudoRequestsStdin(l shell.Lexer, segment string) bool {
	_, pos, _ := l.ReadWord(segment, 0)
	for {
		start, end, word := l.ReadWord(segment, l.SkipRedirects(segment, pos))
		pos = end
		if start == end {
			return false
		}
		token := shell.LongOption("sudo", l.Deobfuscate(word))
		if token == "--" || token == "-" {
			return false
		}
		if !strings.HasPrefix(token, "-") {
			if shell.Assignment(token) {
				continue
			}
			return false
		}
		if strings.HasPrefix(token, "--") {
			if name, _, _ := strings.Cut(token, "="); name == "--stdin" {
				return true
			}
		} else if flags, _, _ := shell.ShortBundle("sudo", token); strings.Contains(flags, "S") {
			return true
		}
		if strings.Contains(token, "=") {
			continue
		}
		if takes, _ := shell.OptionOperand("sudo", token); takes {
			_, pos, _ = l.ReadWord(segment, l.SkipRedirects(segment, pos))
		}
	}
}

// caseBodiesMarked inserts newlines after unquoted ) when "case" appears so case-arm bodies are visited at command position.
func caseBodiesMarked(l shell.Lexer, variant string) string {
	if !pyWordIn(variant, "case") {
		return variant
	}
	var b strings.Builder
	last := 0
	for st := range l.Scan(variant, 0, -1, shell.Options{Unquoted: true, Brace: true, Comments: true}) {
		if st.Kind == shell.Char && st.Quote == 0 && variant[st.I] == ')' {
			b.WriteString(variant[last:st.J])
			b.WriteByte('\n')
			last = st.J
		}
	}
	b.WriteString(variant[last:])
	return b.String()
}

// envSplitOperand extracts the raw -S / --split-string operand when literal projection fails.
func envSplitOperand(tokens []string) string {
	for i := 1; i < len(tokens); {
		token := tokens[i]
		if token == "--" || !strings.HasPrefix(token, "-") {
			return ""
		}
		following := ""
		if i+1 < len(tokens) {
			following = tokens[i+1]
		}
		if strings.HasPrefix(token, "--") {
			name, value, equals := strings.Cut(token, "=")
			if name == "--split-string" {
				if equals {
					return value
				}
				return following
			}
			if takes, _ := shell.OptionOperand("env", token); equals || !takes {
				i++
			} else {
				i += 2
			}
			continue
		}
		_, owner, rest := shell.ShortBundle("env", token)
		if owner == "-S" {
			return cmp.Or(rest, following)
		}
		if owner != "" && rest == "" {
			i += 2
		} else {
			i++
		}
	}
	return ""
}

// unprojectedEnvSplitRunsSudo reports whether an unresolved env -S payload runs sudo when ${NAME} expansions are treated as empty.
func unprojectedEnvSplitRunsSudo(l shell.Lexer, variant string, start int, word string) bool {
	if programWord(l, word) != "env" {
		return false
	}
	tokens, ok := shell.SegmentTokens(l.CommandAt(variant, start), 0)
	if !ok || len(tokens) == 0 {
		return false
	}
	if _, projected := l.EnvSplit(tokens, false, nil); projected {
		return false
	}
	operand := envSplitOperand(tokens)
	if operand == "" || !strings.Contains(operand, "$") {
		return false
	}
	fields, _ := shell.SplitEnv(envExpansion.ReplaceAllString(operand, ""))
	for _, field := range fields {
		if !shell.Assignment(field) {
			return sudoWords[programWord(l, field)]
		}
	}
	return false
}

// wrapperChainSudoStarts yields offsets of sudo/sudoedit tokens inside leading exec-wrapper chains.
func wrapperChainSudoStarts(l shell.Lexer, variant string) iter.Seq[int] {
	return func(yield func(int) bool) {
		for start := range l.Starts(variant) {
			var wrappers []int
			l.WrapperEnd(variant, start, &wrappers)
			for _, offset := range wrappers {
				if _, _, word := l.ReadWord(variant, offset); sudoWords[programWord(l, word)] && !yield(offset) {
					return
				}
			}
		}
	}
}

// sudoFallback performs a linear-time fallback check for sudo/sudoedit followed by an S-bundle or --st flag in the same segment.
func sudoFallback(command string) bool {
	checked, lastSep, seen := -2, -1, 0
	for from := 0; ; {
		k := strings.Index(command[from:], "sudo")
		if k < 0 {
			return false
		}
		at := from + k
		from = at + 1
		if j := strings.LastIndexAny(command[seen:at], ";&|\n"); j >= 0 {
			lastSep = seen + j
		}
		seen = at
		end, ok := sudoWordEnd(command, at)
		if !ok || lastSep == checked {
			continue
		}
		checked = lastSep
		if sudoFallbackRest.MatchString(command[end:]) {
			return true
		}
	}
}

// sudoWordEnd returns the end offset of a sudo or sudoedit word at at when bounded by non-word characters.
func sudoWordEnd(command string, at int) (int, bool) {
	if pyWordBefore(command, at) {
		return 0, false
	}
	end := at + len("sudo")
	if strings.HasPrefix(command[end:], "edit") && !pyWordAt(command, end+len("edit")) {
		return end + len("edit"), true
	}
	if pyWordAt(command, end) {
		return 0, false
	}
	return end, true
}

// pyWordIn reports whether word appears in text bounded by Python \w word boundaries.
func pyWordIn(text, word string) bool {
	for from := 0; ; {
		k := strings.Index(text[from:], word)
		if k < 0 {
			return false
		}
		at := from + k
		if !pyWordBefore(text, at) && !pyWordAt(text, at+len(word)) {
			return true
		}
		from = at + 1
	}
}

// pyWordBefore reports whether the rune immediately before index i is a Python word rune.
func pyWordBefore(text string, i int) bool {
	if i <= 0 {
		return false
	}
	r, _ := utf8.DecodeLastRuneInString(text[:i])
	return pyWordRune(r)
}

// pyWordAt reports whether the rune starting at index i is a Python word rune.
func pyWordAt(text string, i int) bool {
	if i >= len(text) {
		return false
	}
	r, _ := utf8.DecodeRuneInString(text[i:])
	return pyWordRune(r)
}

// pyWordRune reports whether r is a Python \w word character (letter, number, or underscore).
func pyWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r)
}
