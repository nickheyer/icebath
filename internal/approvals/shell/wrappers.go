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

// Wrapper-peeling and carrier-walking projections expose wrapped or carried commands at command position for hardline rules.

// peelWrappers lists wrapper commands that execute a subsequent command operand.
var peelWrappers = strs.Set("sudo", "doas", "env", "exec", "nohup", "setsid", "time", "command", "builtin", "nice", "ionice", "stdbuf",
	"timeout", "xargs", "prlimit", "flock", "unbuffer", "screen")

// peelPositionals counts positional arguments consumed before the wrapped command (e.g., flock lockfile).
var peelPositionals = map[string]int{"flock": 1}

// multiCall lists multi-call binaries that select an applet from their first operand.
var multiCall = strs.Set("busybox", "toybox")

// textOperand maps wrapper names to options that take the next word as a string value.
var textOperand = map[string]map[string]bool{
	"sudo": strs.Set("-u", "-g", "-h", "-p", "-U", "-D", "-R", "-T", "-a", "-c", "-r", "-t", "--user", "--group", "--host", "--prompt",
		"--chdir", "--auth-type", "--login-class", "--role", "--type", "--chroot", "--command-timeout", "--other-user"),
	"doas": strs.Set("-u", "-C"),
	// -S and --split-string pass the target command string to carrierPayloads.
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

// numberOperand maps wrapper names to options that require an integer argument.
var numberOperand = map[string]map[string]bool{
	"sudo":   strs.Set("-C", "--close-from"),
	"nice":   strs.Set("-n", "--adjustment"),
	"ionice": strs.Set("-n", "--classdata"),
}

// queryOptions lists wrapper modes that inspect or query without executing a trailing command.
var queryOptions = map[string]map[string]bool{
	"command": strs.Set("-v", "-V"),
	"ionice":  strs.Set("-p", "--pid", "--pgid", "--uid"),
	"screen":  strs.Set("-r", "-x"),
	"sudo":    strs.Set("-l", "--list", "-v", "--validate", "-K", "--remove-timestamp"),
}

// sudoFlags lists sudo long options without an argument.
var sudoFlags = strs.Set("--askpass", "--background", "--bell", "--preserve-env", "--edit", "--set-home", "--help", "--login",
	"--reset-timestamp", "--non-interactive", "--preserve-groups", "--stdin", "--shell", "--version")

// sudoLong indexes all known sudo long options for unambiguous prefix matching.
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

// Short options for su and runuser that take a value (util-linux su-common.c).
const suValueShort = "sgGwu"

var (
	// Long options for su and runuser that take a value.
	suValueLong = strs.Set("--shell", "--group", "--supp-group", "--whitelist-environment", "--user")
	// Long options for su and runuser that pass an executed command string.
	suCommandLong = strs.Set("--command", "--session-command")
)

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
}

// ShortBundle splits a short option cluster into leading boolean flags, the first valued option, and its attached value.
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

// LongOption expands an unambiguous abbreviated sudo long option while preserving any =value suffix.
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

// OptionOperand reports whether word consumes the next token as its value and whether that value must be numeric.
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

// queryOption reports whether word puts wrapper into a non-executing query or listing mode.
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

// envSplitOption reports whether word is env's -S or --split-string option.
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

// afterDoubleDash skips wrapper positional arguments that remain after -- (such as timeout's duration or flock's lockfile).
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

// leadingPositional reports whether word is a positional argument consumed before the wrapped command.
func leadingPositional(wrapper, word string, remaining int) bool {
	return remaining > 0 || wrapper == "timeout" && timeoutDuration(word)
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
func (l Lexer) WrapperEnd(text string, start int, wrappers *[]int) int {
	pos, seen := start, false
	for {
		if after := l.SkipRedirects(text, pos); after != pos {
			pos, seen = after, true
		}
		ws, we, word := l.ReadWord(text, pos)
		if ws == we {
			// Trailing prefixes with no command execute nothing.
			return start
		}
		if Assignment(word) {
			pos, seen = we, true
			continue
		}
		name := lowerName(lastPiece(l.Deobfuscate(word)))
		if multiCall[name] {
			// busybox executes its first non-option argument. Leading options select no applet.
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
			// Quoted options are not parsed as wrapper options here.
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
					// Keep env -S in place so carriedVariants parses its split string.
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
					// Wrapper fails on invalid numeric operand and executes nothing.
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

// suCommand extracts the -c or --command payload from su or runuser arguments.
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
			// Skip positional username or unknown long option.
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

// suShortOptions reports whether word is a short option bundle without embedded newlines.
func suShortOptions(word string) bool {
	return len(word) >= 2 && word[0] == '-' && (word[1] >= 'a' && word[1] <= 'z' || word[1] >= 'A' && word[1] <= 'Z') &&
		!strings.Contains(word[2:], "\n")
}

// carrierPayloads yields inline command strings executed via interpreter flags, shell -c, env -S, su -c, or runuser -c.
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

// carriedVariants yields variants of carried command strings up to maxCarrierDepth levels deep, both raw and wrapper-stripped.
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
