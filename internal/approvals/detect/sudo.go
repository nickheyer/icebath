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

// Why a command is refused when sudo would read a password from stdin and none is set for the profile: the model piping a guess
const StdinPassword = "sudo password guessing via stdin (sudo -S/--stdin)"

// Programs of the sudo family, which read sudo's options
var sudoWords = strs.Set("sudo", "sudoedit")

var (
	// A ${NAME} expansion, which env expands in its split string from an environment the guard does not have
	envExpansion = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*\}`)
	// A short option bundle holding S or a --st... option, the only spellings of sudo's stdin flag
	stdinFlagHint = regexp.MustCompile(`-[A-Za-z]*S|--st`)
	// From the end of a sudo word, the rest of its simple command up to a blank and an option bundle holding S or a --st... option: the
	// linear re-read of a command too complex to scan whole
	sudoFallbackRest = regexp.MustCompile(`\A[^;&|\n]*?[` + strs.SpaceClass + `]['"]*-(?:[A-Za-z]*S|-st)`)
	// Backslashes and quotes, dropped before the cheap look for sudo and its flag
	sudoQuoting = strings.NewReplacer(`\`, "", "'", "", `"`, "")
)

// Characters an expansion that could build sudo or its flag starts with
const expansionChars = "$`{"

// Why the command is refused as sudo reading a guessed password from stdin (-S, --stdin), empty when it is not. Only when no sudo password
// is set for the profile: with one set, icebath hands it to sudo itself. Every place the shell runs a command is read (wrappers, subshells,
// compound commands, case bodies, carried sh -c, env -S and eval code) with sudo's own option grammar at each sudo word. A command too
// complex to read whole is refused when a linear re-read finds a sudo word with such a flag in its simple command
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

// Whether the command can spell sudo reading stdin at all: an expansion could build sudo or its flag, or with quotes and backslashes taken
// out the command names sudo and holds a short bundle with S or a --st... option. Checked first, so the full walk runs only on commands
// that may need it
func (r *Reader) mayRequestSudoStdin(command string) bool {
	if strings.ContainsAny(command, expansionChars) {
		return true
	}
	text := sudoQuoting.Replace(r.normalize(shell.Lexer{}, command))
	return strings.Contains(strings.ToLower(text), "sudo") && stdinFlagHint.MatchString(text)
}

// StdinPassword when a sudo the command runs reads stdin, ParserLimit when the command is past the parser's limits or holds eval code
// nested deeper than the walk reads, empty when neither. Reads the command as written, then every spelling the hardline floor reads, each
// also with its case bodies put on lines of their own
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

// Whether a sudo the variant runs reads stdin: at a command word, behind an env -S string the literal projection declines, or inside a
// leading chain of exec wrappers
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

// Name of the program a command word runs: the word as the shell reads it, after its last slash or backslash, in lower case
func programWord(l shell.Lexer, word string) string {
	plain := l.Deobfuscate(word)
	return pythonLowerName(plain[strings.LastIndexAny(plain, `\/`)+1:])
}

// Name in lower case as Python's str.lower writes it where that decides whether it spells an ASCII name: the dotted capital I lowers to an
// i and a combining dot above, never to the bare i Go's mapping gives
func pythonLowerName(text string) string {
	return strings.ToLower(strings.ReplaceAll(text, string(rune(0x130)), "i"+string(rune(0x307))))
}

// Whether the simple command, which starts at a sudo or sudoedit word, sets -S or --stdin before the command it runs. sudo's getopt
// grammar: bundles (-ES is -E -S, while -uS is -u with the value S), options that take the next word, unambiguous long option prefixes
// (--st is --stdin), NAME=value words sudo reads options through, and redirections between options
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

// The variant with a line break after every unquoted ) when it holds a case word: the ) of a pattern in `case x in a) cmd;; esac` puts cmd
// at a command position the start finder does not mark. A ) closing a subshell gains a harmless extra start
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

// The env -S or --split-string operand as written, for an operand the literal projection declines. Empty when there is none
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

// Whether the env word at start splits a string the literal projection declines (it holds an expansion) into a sudo command: env expands
// ${NAME} in its split string, so `env -S 'F=-S sudo ${F} id'` may take sudo's flags from the expansion, and the guard refuses. The
// string is split by env's own word rules (`sudo\_-S` is two words) with every ${NAME} read as empty and its NAME=value words dropped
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

// Offsets of the sudo words inside each leading chain of exec wrappers (`xargs sudo -S id`, `nice -n 5 sudo -S id`): the command word walk
// stops at wrappers it has no grammar for, and the wrapper peel blanks sudo with the rest of the chain. Option values are no wrappers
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

// Whether the command holds a sudo or sudoedit word whose simple command goes on to a blank and an option bundle holding S or a --st...
// option, as `\bsudo(?:edit)?\b[^;&|\n]*?\s['"]*-(?:[A-Za-z]*S|-st)` finds it with Python's word characters and blanks. Linear: within one
// stretch between separators the first sudo word reaches every flag a later one reaches, so only that one is read on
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

// End of the sudo or sudoedit word starting at at, when no word character is glued to either side of it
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

// Whether word stands in text with no word character glued to either end, as \bword\b finds a word that starts and ends with word
// characters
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

// Whether a word character ends right before i
func pyWordBefore(text string, i int) bool {
	if i <= 0 {
		return false
	}
	r, _ := utf8.DecodeLastRuneInString(text[:i])
	return pyWordRune(r)
}

// Whether a word character starts at i
func pyWordAt(text string, i int) bool {
	if i >= len(text) {
		return false
	}
	r, _ := utf8.DecodeRuneInString(text[i:])
	return pyWordRune(r)
}

// Whether r is a word character as Python's \w reads it: a letter, a number or an underscore
func pyWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r)
}
