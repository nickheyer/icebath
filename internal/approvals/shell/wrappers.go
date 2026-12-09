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

// The hardline floor's rules see a verb only where the shell would run it. Two bounded projections put a verb that does run back where
// they anchor: the wrapper peel blanks a leading chain of exec wrappers (nice, timeout 5, doas -u x, a busybox applet), reading each
// wrapper's own options so an option's value is never taken for the program, and the carrier walk reads the literal command strings env
// -S, su -c, runuser -c and sh -c run as commands of their own. Computed strings (sh -c "$(...)", echo cmd | sh) and argv grammars such as
// find -exec are out of reach for a reading that runs nothing: this hardens the floor and is no boundary of its own

// Programs that run the command after their own options and operands. The command-word walker keeps a table of its own, as upstream does
var peelWrappers = strs.Set("sudo", "doas", "env", "exec", "nohup", "setsid", "time", "command", "builtin", "nice", "ionice", "stdbuf",
	"timeout", "xargs", "prlimit", "flock", "unbuffer", "screen")

// Words a wrapper reads before its program: flock /tmp/x.lock reboot locks the file first
var peelPositionals = map[string]int{"flock": 1}

// Programs whose first argument names the applet they run
var multiCall = strs.Set("busybox", "toybox")

// Wrapper options that take the next word as their value
var textOperand = map[string]map[string]bool{
	"sudo": strs.Set("-u", "-g", "-h", "-p", "-U", "-D", "-R", "-T", "-a", "-c", "-r", "-t", "--user", "--group", "--host", "--prompt",
		"--chdir", "--auth-type", "--login-class", "--role", "--type", "--chroot", "--command-timeout", "--other-user"),
	"doas": strs.Set("-u", "-C"),
	// -S and --split-string carry the command itself, which the carrier walk reads
	"env":     strs.Set("-u", "-C", "-a", "-S", "--unset", "--chdir", "--argv0", "--split-string"),
	"exec":    strs.Set("-a"),
	"flock":   strs.Set("-w", "-E", "--wait", "--timeout", "--conflict-exit-code"),
	"prlimit": strs.Set("-p", "--pid", "-o", "--output"),
	"screen":  strs.Set("-S", "-c", "-e", "-h", "-p", "-s", "-t", "-T"),
	"ionice":  strs.Set("-c", "-p", "--class", "--pid"),
	"stdbuf":  strs.Set("-i", "-o", "-e", "--input", "--output", "--error"),
	"time":    strs.Set("-f", "-o", "--format", "--output"),
	"timeout": strs.Set("-s", "-k", "--signal", "--kill-after"),
	"xargs": strs.Set("-a", "-d", "-E", "-I", "-L", "-n", "-P", "-s", "--arg-file", "--delimiter", "--max-args", "--max-procs",
		"--max-chars", "--process-slot-var"),
}

// Wrapper options that take the next word as a whole number
var numberOperand = map[string]map[string]bool{
	"sudo":   strs.Set("-C", "--close-from"),
	"nice":   strs.Set("-n", "--adjustment"),
	"ionice": strs.Set("-n", "--classdata"),
}

// Wrapper options that look a program up or ask a state and run nothing: command -v reboot, ionice -p 1. screen -r and -x reattach to a
// session of that name, and sudo -k cmd still runs cmd: only these sudo modes take no command
var queryOptions = map[string]map[string]bool{
	"command": strs.Set("-v", "-V"),
	"ionice":  strs.Set("-p", "--pid", "--pgid", "--uid"),
	"screen":  strs.Set("-r", "-x"),
	"sudo":    strs.Set("-l", "--list", "-v", "--validate", "-K", "--remove-timestamp"),
}

// sudo's long options that take no value
var sudoFlags = strs.Set("--askpass", "--background", "--bell", "--preserve-env", "--edit", "--set-home", "--help", "--login",
	"--reset-timestamp", "--non-interactive", "--preserve-groups", "--stdin", "--shell", "--version")

// Every long option of sudo the peel knows. getopt_long takes any prefix that names just one of them
var sudoLong = func() map[string]bool {
	out := map[string]bool{}
	for _, set := range []map[string]bool{textOperand["sudo"], numberOperand["sudo"], queryOptions["sudo"], sudoFlags} {
		for option := range set {
			if strings.HasPrefix(option, "--") {
				out[option] = true
			}
		}
	}
	return out
}()

// su and runuser short options that take a value (util-linux su-common.c)
const suValueShort = "sgGwu"

var (
	// su and runuser long options that take a value
	suValueLong = strs.Set("--shell", "--group", "--supp-group", "--whitelist-environment", "--user")
	// su and runuser long options whose value is the command they run
	suCommandLong = strs.Set("--command", "--session-command")
)

// Programs that only copy the body of a quoted-delimiter heredoc, so the body is text: any other reader may run it (bash, ssh host, cat |
// sh)
var literalReaders = strs.Set("cat", "tee")

// A heredoc opener with a quoted delimiter: the delimiter in single or double quotes, then the rest of the opener's line
var quotedHeredoc = regexp.MustCompile(`<<-?[ \t]*(?:'([A-Za-z0-9_.-]+)'|"([A-Za-z0-9_.-]+)")([^\n]*)\n`)

// Redirection operators in the order they are tried
var redirectOperators = []string{">>", ">&", ">|", "<>", "<&", "<<<", ">", "<"}

const (
	// Levels of carried command strings read inside one another
	maxCarrierDepth = 3
	// Words read after each rm and its flags
	maxRmOperands = 64
	// Backslash-continued lines read after a heredoc opener before its body counts as one a shell may run
	maxHeaderContinuations = 8
	// Characters a quoted rm operand keeps its quotes for, as unquoted they would be syntax: "/etc;backup" is one name
	rmOperandSyntax = ";|&()<>`"
)

// What a carrier walk hands the commands it finds to: the detection reader
type Rules interface {
	// Spellings of the command the floors read; sources left unread are appended to capped
	Variants(l Lexer, command string, capped *[]string) iter.Seq[string]
	// Non-empty code the command's interpreter, shell and program flags run
	Payloads(l Lexer, command string) iter.Seq[string]
	// Byte offsets just past each rm command and its flags, left to right, none overlapping
	RmOperands(variant string) []int
}

// Leading flags of a getopt bundle of the wrapper's short options, the first option in it that takes a value, and the rest of the word,
// which is that option's value: xargs -IfooI sets -I to fooI. owner is empty when no option of the bundle takes a value
func ShortBundle(wrapper, word string) (flags, owner, rest string) {
	_, size := utf8.DecodeRuneInString(word)
	body := word[size:]
	for i := 0; i < len(body); {
		_, n := utf8.DecodeRuneInString(body[i:])
		if option := "-" + body[i:i+n]; textOperand[wrapper][option] || numberOperand[wrapper][option] {
			return body[:i], option, body[i+n:]
		}
		i += n
	}
	return body, "", ""
}

// Whole name of an abbreviated sudo long option with its value kept: --chd=x is --chdir=x. Any other word comes back as it is, and so does
// a prefix that names no option or more than one
func LongOption(wrapper, word string) string {
	name, _, _ := strings.Cut(word, "=")
	if wrapper != "sudo" || !strings.HasPrefix(name, "--") || sudoLong[name] {
		return word
	}
	hit := ""
	for option := range sudoLong {
		if !strings.HasPrefix(option, name) {
			continue
		}
		if hit != "" {
			return word
		}
		hit = option
	}
	if hit == "" {
		return word
	}
	return hit + word[len(name):]
}

// Whether the wrapper's option word takes the next word as its value, and whether that value must be a whole number. Options are told
// apart by case, as sudo -h host and sudo -H are, and a short option whose value is attached to its word takes nothing more
func OptionOperand(wrapper, word string) (takes, numeric bool) {
	option := word
	if !strings.HasPrefix(word, "--") {
		var rest string
		_, option, rest = ShortBundle(wrapper, word)
		if option == "" || rest != "" {
			return false, false
		}
	}
	switch {
	case textOperand[wrapper][option]:
		return true, false
	case numberOperand[wrapper][option]:
		return true, true
	}
	return false, false
}

// Offset after the redirections at pos, each operator with its target word: 2>/dev/null reboot runs reboot. A redirection without a
// target ends the walk before it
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

// Offset after the redirection operator at pos with the blanks before it and its descriptor number or &, -1 when none stands there. A
// heredoc's << and a process substitution's <( or >( are no such operator: an operator followed by < or ( is refused and the shorter ones
// are tried, so >>( reads as > before >(. The blanks are Python's whitespace but the line break, the digits Python's decimal digits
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

// Offset after the run of decimal digits that starts at i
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

// Whether the word is a GNU timeout duration as strtod reads one: an optional +, then a decimal number with an optional exponent, a hex
// integer, or inf or infinity, then one optional s, m, h or d. A - is refused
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

// Rest of the text after a lowercase ASCII word read as Python's re.IGNORECASE reads it, false when the text does not start with the
// word. An i also matches the dotted capital I and the dotless small i, which Python folds onto it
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

// Whether the text is nothing or one duration unit
func durationUnit(text string) bool {
	return text == "" || len(text) == 1 && strings.IndexByte("smhd", text[0]) >= 0
}

// Whether the text is one or more hex digits
func allHex(text string) bool {
	return text != "" && !strings.ContainsFunc(text, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F')
	})
}

// Whether the word is a whole number with an optional sign, the value the numeric wrapper options take
func wholeNumber(word string) bool {
	if word != "" && (word[0] == '+' || word[0] == '-') {
		word = word[1:]
	}
	return word != "" && decimalEnd(word, 0) == len(word)
}

// Whether the word is one of screen's list modes, -ls, -list or -wipe, also after flags that take no value as in -dls. screen reads the
// word itself rather than through getopt, and the next word as a session filter, never a program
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

// Whether the wrapper's option word puts it in a mode that runs nothing: a lookup, a query or a listing. command -pv still only looks its
// program up, while in sudo -ul the l is -u's value and the program runs
func queryOption(wrapper, word string) bool {
	if wrapper == "screen" && screenList(word) {
		return true
	}
	queries := queryOptions[wrapper]
	if strings.HasPrefix(word, "--") {
		name, _, _ := strings.Cut(word, "=")
		return queries[name]
	}
	flags, owner, _ := ShortBundle(wrapper, word)
	if queries[owner] {
		return true
	}
	for i := 0; i < len(flags); {
		_, n := utf8.DecodeRuneInString(flags[i:])
		if queries["-"+flags[i:i+n]] {
			return true
		}
		i += n
	}
	return false
}

// Whether the option word is env's -S or --split-string, whose string is the program and its leading arguments
func envSplitOption(wrapper, word string) bool {
	if wrapper != "env" {
		return false
	}
	if strings.HasPrefix(word, "--") {
		name, _, _ := strings.Cut(word, "=")
		return name == "--split-string"
	}
	_, owner, _ := ShortBundle(wrapper, word)
	return owner == "-S"
}

// Where the program starts after a wrapper's --, which ends its options but not the words it still reads first: timeout -- 5 cmd's
// duration, flock -- lockfile cmd's lock file. A timeout whose next word is no duration errors, so that word is the program
func (l Lexer) afterDoubleDash(text, wrapper string, pos, positionals int) int {
	if wrapper == "timeout" {
		if _, end, word := l.ReadWord(text, pos); timeoutDuration(word) {
			return end
		}
		return pos
	}
	for range positionals {
		_, pos, _ = l.ReadWord(text, l.SkipRedirects(text, pos))
	}
	return pos
}

// Whether the word is one the wrapper reads before its program: timeout's duration, flock's lock file while remaining are still unread
func leadingPositional(wrapper, word string, remaining int) bool {
	return remaining > 0 || wrapper == "timeout" && timeoutDuration(word)
}

// Word after its last slash or backslash, the name a path runs a program by
func lastPiece(word string) string {
	return word[strings.LastIndexAny(word, `\/`)+1:]
}

// Word in lower case as Python's str.lower writes it. The dotted capital I lowers to an i and a combining dot above, so it never spells an
// ASCII name the way Go's mapping to a bare i would
func lowerName(word string) string {
	return strings.ToLower(strings.ReplaceAll(word, string(rune(0x130)), "i"+string(rune(0x307))))
}

// Offset where the program after the leading chain of exec wrappers at start begins, start when no wrapper leads or the chain runs
// nothing. Assignments and redirections before a wrapper go with it. A quote or escape spelled wrapper (n\ice, 'nice', /usr/bin/nice) is
// still the wrapper. wrappers gets the offset of each wrapper word of the chain when given, not of its options' values
func (l Lexer) WrapperEnd(text string, start int, wrappers *[]int) int {
	pos, seen := start, false
	for {
		if after := l.SkipRedirects(text, pos); after != pos {
			pos, seen = after, true
		}
		ws, we, word := l.ReadWord(text, pos)
		if ws == we {
			// A prefix with no program runs nothing
			return start
		}
		if Assignment(word) {
			pos, seen = we, true
			continue
		}
		name := lowerName(lastPiece(l.Deobfuscate(word)))
		if multiCall[name] {
			// busybox "reboot" runs its first argument, so the applet is read like a program. An option first, as in busybox --help
			// reboot, runs no applet
			if nws, nwe, next := l.ReadWord(text, we); nws == nwe || strings.HasPrefix(next, "-") {
				if seen {
					return ws
				}
				return start
			}
			seen, pos = true, we
			continue
		}
		if !peelWrappers[name] {
			if seen {
				return ws
			}
			return start
		}
		wrapperStart := start
		if seen {
			wrapperStart = ws
		}
		seen, pos = true, we
		if wrappers != nil {
			*wrappers = append(*wrappers, ws)
		}
		positionals := peelPositionals[name]
		for {
			pos = l.SkipRedirects(text, pos)
			ows, owe, option := l.ReadWord(text, pos)
			// Raw: a quoted option is no option here
			option = LongOption(name, option)
			if ows == owe || option == "--" {
				pos = owe
				if ows != owe {
					pos = l.afterDoubleDash(text, name, owe, positionals)
				}
				break
			}
			if strings.HasPrefix(option, "-") && option != "-" {
				if queryOption(name, option) {
					return start
				}
				if envSplitOption(name, option) {
					// The split string is the program and its leading arguments (env -S 'echo' reboot prints), so env stays the program
					// and the carrier walk reads the string
					return wrapperStart
				}
				if strings.Contains(option, "=") {
					pos = owe
					continue
				}
				takes, numeric := OptionOperand(name, option)
				if !takes {
					pos = owe
					continue
				}
				vws, vwe, value := l.ReadWord(text, owe)
				if vws == vwe {
					pos = owe
					continue
				}
				if numeric && !wholeNumber(value) {
					// The wrapper errors on its operand and runs nothing: nice -n echo reboot
					return start
				}
				pos = vwe
				continue
			}
			if name == "env" && Assignment(option) {
				pos = owe
				continue
			}
			if leadingPositional(name, option, positionals) {
				positionals, pos = max(positionals-1, 0), owe
				continue
			}
			break
		}
	}
}

// Text with every leading chain of exec wrappers blanked to one space, so the verb a wrapper runs sits where the command-position rules
// anchor: nice reboot reads as " reboot"
func (l Lexer) StripWrappers(text string) string {
	// Starts do not come in offset order, as an if body comes after later commands, so the cuts are sorted and overlaps dropped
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

// The -c or --command string of a su or runuser argv, its name left out. getopt permutes, so the option may come after the user name.
// false when the argv carries none: -- ends the options, and a value option such as -w or --shell owns its value
func suCommand(args []string) (string, bool) {
	for i := 0; i < len(args); {
		token := args[i]
		i++
		if token == "--" {
			return "", false
		}
		option, value, equals := strings.Cut(token, "=")
		if suCommandLong[option] {
			if equals {
				return value, true
			}
			if i < len(args) {
				return args[i], true
			}
			return "", false
		}
		if suValueLong[option] {
			if !equals {
				i++
			}
			continue
		}
		if !suShortOptions(token) {
			// A user name or an unknown long option
			continue
		}
		for k := 1; k < len(token); {
			r, n := utf8.DecodeRuneInString(token[k:])
			k += n
			if r == 'c' {
				if token[k:] != "" {
					return token[k:], true
				}
				if i < len(args) {
					return args[i], true
				}
				return "", false
			}
			if strings.ContainsRune(suValueShort, r) {
				if token[k:] == "" {
					i++
				}
				break
			}
		}
	}
	return "", false
}

// Whether the word is a bundle of short options: a dash, an ASCII letter, and no line break after them
func suShortOptions(word string) bool {
	return len(word) >= 2 && word[0] == '-' && (word[1] >= 'a' && word[1] <= 'z' || word[1] >= 'A' && word[1] <= 'Z') &&
		!strings.Contains(word[2:], "\n")
}

// Literal command strings the command hands to something that runs them: the code its interpreter, shell and program flags run, the
// string of an env -S, and the -c of a su or runuser. Each carrier is read up to its own command's end, so in echo "$(su -c 'x')" the )"
// closing the substitution is no argument of su's
func (l Lexer) carrierPayloads(command string, r Rules) iter.Seq[string] {
	return func(yield func(string) bool) {
		for payload := range r.Payloads(l, command) {
			if payload != "" && !yield(payload) {
				return
			}
		}
		for segment := range l.Segments(command) {
			for word := range l.CommandWords(segment) {
				name := lowerName(lastPiece(l.Deobfuscate(word.Word)))
				if name != "env" && name != "su" && name != "runuser" {
					continue
				}
				tokens, ok := SegmentTokens(l.CommandAt(segment, word.Start), 0)
				if !ok || len(tokens) == 0 {
					continue
				}
				var payload string
				if name == "env" {
					payload, _ = l.EnvSplit(tokens, false, nil)
				} else {
					payload, _ = suCommand(tokens[1:])
				}
				if payload != "" && !yield(payload) {
					return
				}
			}
		}
	}
}

// Variants of the literal command strings the command carries, three levels deep, each new string read raw and wrapper-peeled. A literal
// heredoc body inside a string is text here too, and a peeled string can show a carrier the raw walk stops before (xargs su -c ...)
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
	}
}

// Every spelling of the command the hardline floor reads, each once and as it is asked for: the rules' own variants, then those of the
// command with its exec wrappers peeled and of the strings that peeled command carries, then those of the strings the command carries.
// Each one holding rm is followed by its form with rm's quoted operands unquoted. The peel reads quotes as the command wrote them, so the
// verb a wrapper runs lands where the rules anchor, and its carried strings come along: xargs sh -c 'nice reboot' shows sh -c only once
// peeled. A literal heredoc body is text to the peel and the carriers. The dangerous rules never read these, as their pipe-to-shell rules
// would read a peeled || sudo bash as | bash. Sources the rules leave unread go to capped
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

// Text with the bodies LiteralHeredocs finds blanked byte by byte, line breaks kept, so offsets and lines survive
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

// Variant with each quoted operand word of an rm command unquoted as the shell passes it ("/"./* is /./*), so the rm rules judge the whole
// word rather than its quoted head. ends are where each rm and its flags end. A word whose plain form would hold a blank or a shell
// operator stays as written, as it is one operand and its quoted ; no separator, and so does a word with a quoted glob character, which
// names a file literally and would turn into a glob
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

// Whether a glob character of the word sits inside quotes
func (l Lexer) quotedGlob(word string) bool {
	for step := range l.Scan(word, 0, -1, Options{}) {
		if step.Kind == Char && step.Quote != 0 && strings.IndexByte("*?[", word[step.I]) >= 0 {
			return true
		}
	}
	return false
}

// Whether the line ends in a backslash that is not itself escaped: a line continuation
func continuedLine(line string) bool {
	return (len(line)-len(strings.TrimRight(line, `\`)))%2 == 1
}

// Byte spans of the bodies of quoted-delimiter heredocs that cat or tee only copy, so their text is no command, each up to its terminator
// line or the end of the text. An opener inside an earlier body is text. A body stays out when anything may run it: its reader is another
// program, or the opener's line, continued with backslashes, holds |, ; or &, or is still continued past eight more lines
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
		// A backslash line break carries the opener's line on (cat <<'EOF' \ then | sh), so the body starts after it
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
