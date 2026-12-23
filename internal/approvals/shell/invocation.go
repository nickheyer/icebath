package shell

import (
	"cmp"
	"slices"
	"strings"
	"unicode"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Shell command-line parsing modeled per shell family. Any option unknown to a grammar is evaluated both as a standalone flag and as
// consuming the next word so potential executed commands stay visible either way.

// Call represents one parsed option interpretation for a shell invocation.
type Call struct {
	// Command reports whether the options ask for a command string (-c, a cluster holding c, or a long form such as fish --command).
	Command bool
	// Code is the command string the call runs, set when Has is true.
	Code string
	Has  bool
	// Operand is the args index where positional operands begin after options.
	Operand int
	// Stdin reports whether -s makes the shell read its commands from standard input, so every operand is a positional parameter.
	Stdin bool
	// NoExec reports whether -n (or fish --no-execute) makes the shell only read its commands without running them.
	NoExec bool
	// Guess reports that the reading rests on a guess about an option the grammar does not know, which the shell may read either way.
	Guess bool
}

// Script returns the script file the call runs: its first operand, unless it runs a command string or reads standard input.
func (c Call) Script(args []string) (string, bool) {
	if c.Command || c.Stdin || c.Operand >= len(args) {
		return "", false
	}
	return args[c.Operand], true
}

// ReadsStdin reports whether the call takes its commands from standard input.
func (c Call) ReadsStdin(args []string) bool {
	return !c.Command && (c.Stdin || c.Operand >= len(args))
}

// at closes the option scan at index i: the first operand is there, and under -c it is the command string.
func (c Call) at(args []string, i int) Call {
	c.Operand = min(i, len(args))
	if c.Command && c.Operand < len(args) {
		c.Code, c.Has = args[c.Operand], true
	}
	return c
}

// flag applies option letter c, s or n: a leading - sets it, and a leading + clears it unless the grammar honours the letter either
// way.
func (c *Call) flag(letter, sign byte, unsigned string) {
	on := sign == '-' || strings.IndexByte(unsigned, letter) >= 0
	switch letter {
	case 'c':
		c.Command = on
	case 's':
		c.Stdin = on
	case 'n':
		c.NoExec = on
	}
}

// optionWord reports whether word starts with - or +, the words shells read as options.
func optionWord(word string) bool {
	return word != "" && (word[0] == '-' || word[0] == '+')
}

// Shells lists every shell name Calls reads, the base names ShellName returns.
var Shells = strs.Set("sh", "bash", "rbash", "dash", "ash", "hush", "ksh", "ksh93", "mksh", "lksh", "pdksh", "oksh", "loksh", "posh", "zsh",
	"yash", "osh", "ysh", "fish", "csh", "tcsh", "nu", "elvish", "xonsh", "rc", "es", "sash")

// Shells installed under a restricted name: r before the name (rbash is listed in Shells, since bash reads it as its own).
var restricted = strs.Set("ksh", "ksh93", "zsh")

// ShellName normalizes word (a program name or path) to its shell family name (lowercased basename without .exe, -static, version
// suffixes like zsh-5.9.2/bash5, or restricted prefixes like rksh/rzsh) and reports whether Calls supports it.
func ShellName(word string) (string, bool) {
	name := strings.TrimSuffix(lowerName(Base(strings.ReplaceAll(word, `\`, "/"))), ".exe")
	known := func(n string) (string, bool) {
		if Shells[n] {
			return n, true
		}
		if rest, cut := strings.CutPrefix(n, "r"); cut && restricted[rest] {
			return rest, true
		}
		return "", false
	}
	if base, ok := known(name); ok {
		return base, true
	}
	name = strings.TrimSuffix(name, "-static")
	if base, ok := known(name); ok {
		return base, true
	}
	if k := strings.TrimRight(name, "0123456789."); k != name && k != "" && name[len(k)] != '.' {
		name = strings.TrimSuffix(k, "-")
	}
	if base, ok := known(name); ok {
		return base, true
	}
	return name, false
}

// ShellPattern is a regular expression, without anchors, matching every program name ShellName reads as a shell (a .exe suffix is
// left to the caller).
var ShellPattern = func() string {
	names := make([]string, 0, len(Shells)+len(restricted))
	for name := range Shells {
		names = append(names, name)
	}
	for name := range restricted {
		names = append(names, "r"+name)
	}
	slices.SortFunc(names, func(a, b string) int { return cmp.Or(cmp.Compare(len(b), len(a)), cmp.Compare(a, b)) })
	return `(?:` + strings.Join(names, "|") + `)(?:-?[0-9][0-9.]*)?(?:-static)?`
}()

// Maximum unknown options expanded both ways per command line. Beyond this cap, every subsequent word is treated as a possible command string.
const maxGuesses = 6

// guesses replays one choice for each option a grammar does not know, in the order the reader meets them: whether it takes a value.
type guesses struct {
	taken []bool
	met   int
	// Index in args for the first unknown option, or -1.
	first int
}

// takes records an unknown option in args[i] and reports whether this reading lets it take a value.
func (g *guesses) takes(i int) bool {
	if g.met == 0 {
		g.first = i
	}
	g.met++
	return g.met <= len(g.taken) && g.taken[g.met-1]
}

// calls collects distinct readings in the order they are found. A reading found again that rests on no guess clears the guess on the
// one kept, so a reading two grammars agree on, one of them certain, counts as certain.
type calls struct {
	out  []Call
	seen map[Call]int
}

// add keeps c unless an equal reading, guess aside, is kept already.
func (cs *calls) add(c Call) {
	key := c
	key.Guess = false
	if at, ok := cs.seen[key]; ok {
		cs.out[at].Guess = cs.out[at].Guess && c.Guess
		return
	}
	if cs.seen == nil {
		cs.seen = map[Call]int{}
	}
	cs.seen[key] = len(cs.out)
	cs.out = append(cs.out, c)
}

// guessed enumerates all flag/value combinations for unknown options encountered by read and returns distinct readings (marking each as
// guessed if an unknown option was hit). Beyond maxGuesses unknown options, every word from the first unknown option onward is also
// returned once as a candidate command string. Each reading charges l's budget so enumeration stops with ErrSpent instead of exploding.
func guessed(l Lexer, args []string, read func(g *guesses) []Call) []Call {
	var cs calls
	first, over := -1, false
	pending := [][]bool{nil}
	for len(pending) > 0 {
		taken := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		l.spend(len(args) + 1)
		g := &guesses{taken: taken, first: -1}
		for _, c := range read(g) {
			c.Guess = c.Guess || g.met > 0
			cs.add(c)
		}
		if g.met > maxGuesses {
			over = true
			if first < 0 || g.first >= 0 && g.first < first {
				first = g.first
			}
		}
		for j := len(taken); j < min(g.met, maxGuesses); j++ {
			next := append(slices.Clone(taken), make([]bool, j-len(taken)+1)...)
			next[j] = true
			pending = append(pending, next)
		}
	}
	if over {
		l.spend(len(args))
		for i := max(first, 0); i < len(args); i++ {
			cs.add(Call{Command: true, Code: args[i], Has: true, Operand: i, Guess: true})
		}
	}
	return cs.out
}

// one adapts a reader returning a single reading to guessed.
func one(read func(g *guesses) Call) func(g *guesses) []Call {
	return func(g *guesses) []Call { return []Call{read(g)} }
}

// Calls returns every distinct parsing interpretation for shell program name and argument slice args. Ambiguous names shared across
// multiple shells (such as sh or ksh) are parsed under each applicable grammar so every candidate command string or script is returned.
// Unrecognized program names return nil.
func Calls(name string, args []string) []Call {
	l := within(args)
	var out []Call
	_ = l.Run(func() { out = l.Calls(name, args) })
	return out
}

// Calls wraps package Calls with lexer budgeting and per-detection memoization per (name, args).
func (l Lexer) Calls(name string, args []string) []Call {
	base, ok := ShellName(name)
	if !ok {
		return nil
	}
	key := ""
	if l.b != nil {
		key = readingKey(base, args)
		if out, ok := l.b.calls[key]; ok {
			l.spend(1)
			return out
		}
	}
	var cs calls
	add := func(read func(g *guesses) []Call) {
		for _, c := range guessed(l, args, read) {
			cs.add(c)
		}
	}
	bash := one(func(g *guesses) Call { return bashCall(args, g) })
	dash := one(func(g *guesses) Call { return ashCall(args, "c", g) })
	ash := one(func(g *guesses) Call { return ashCall(args, "cs", g) })
	zshNative := one(func(g *guesses) Call { return zshCall(args, false, g) })
	zshSh := one(func(g *guesses) Call { return zshCall(args, true, g) })
	mksh := one(func(g *guesses) Call { return kshCall(args, "oT", false, g) })
	ksh93 := one(func(g *guesses) Call { return kshCall(args, "oR", true, g) })
	yash := one(func(g *guesses) Call { return yashCall(args, g) })
	zsh := func() {
		// zsh starts under sh option letters when installed as sh or ksh or run with --emulate sh, and under its own otherwise, and either
		// may be switched part way through the options, so it is read from both starting sets with every switch on the line followed.
		add(zshNative)
		add(zshSh)
	}
	switch base {
	case "bash", "rbash", "osh", "ysh":
		add(bash)
	case "dash":
		add(dash)
	case "ash":
		add(ash)
	case "zsh":
		zsh()
	case "mksh", "lksh", "pdksh", "oksh", "loksh", "posh":
		add(mksh)
	case "ksh93":
		add(ksh93)
	case "ksh":
		add(mksh)
		add(ksh93)
		zsh()
	case "yash":
		add(yash)
	case "fish":
		add(func(g *guesses) []Call { return optionCalls(args, fishGrammar, g) })
	case "csh", "tcsh":
		add(one(func(g *guesses) Call { return cshCall(args, g) }))
	case "nu":
		add(func(g *guesses) []Call { return optionCalls(args, nuGrammar, g) })
	case "elvish":
		add(func(g *guesses) []Call { return optionCalls(args, elvishGrammar, g) })
	case "xonsh":
		add(func(g *guesses) []Call { return optionCalls(args, xonshGrammar, g) })
	case "rc", "es":
		add(func(g *guesses) []Call { return optionCalls(args, rcGrammar, g) })
	case "sash":
		add(one(func(g *guesses) Call { return sashCall(args, g) }))
	default:
		// sh and hush are bash, dash, busybox ash, zsh, a Korn shell or yash depending on the system.
		add(bash)
		add(dash)
		add(ash)
		zsh()
		add(mksh)
		add(ksh93)
		add(yash)
	}
	if l.b != nil {
		l.b.calls[key] = cs.out
	}
	return cs.out
}

// Bash long options, which only count before every single-letter option and may be spelled with one dash, mapped to whether they take
// the next word.
var bashLong = map[string]bool{"debug": false, "debugger": false, "dump-po-strings": false, "dump-strings": false, "help": false,
	"init-file": true, "login": false, "noediting": false, "noprofile": false, "norc": false, "posix": false, "pretty-print": false,
	"protected": false, "rcfile": true, "restricted": false, "verbose": false, "version": false, "wordexp": false}

// Option letters bash reads at invocation: the set letters, c, i, l, r, s and D, and o and O, which take the next word.
const bashLetters = "abcefhiklmnoprstuvxBCDEHOPT"

// bashCall reads bash: long options first (-rcfile FILE is --rcfile FILE, not a cluster holding c), then words of letters after - or +
// where c and s count either way and every o or O takes the next word, until - or -- ends the options. A lone + is skipped.
func bashCall(args []string, g *guesses) Call {
	i := 0
	for i < len(args) && len(args[i]) > 1 && args[i][0] == '-' && args[i] != "--" {
		takes, known := bashLong[strings.TrimPrefix(args[i][1:], "-")]
		if !known && !strings.HasPrefix(args[i], "--") {
			break
		}
		if !known {
			takes = g.takes(i)
		}
		i++
		if takes {
			i++
		}
	}
	var c Call
	for i < len(args) && optionWord(args[i]) {
		arg, at := args[i], i
		i++
		if arg == "-" || arg == "--" {
			break
		}
		for k := 1; k < len(arg); k++ {
			switch letter := arg[k]; {
			case letter == 'c' || letter == 's' || letter == 'n':
				c.flag(letter, arg[0], "cs")
			case letter == 'o' || letter == 'O':
				i++
			case strings.IndexByte(bashLetters, letter) < 0 && g.takes(at):
				i++
			}
		}
	}
	return c.at(args, i)
}

// Option letters dash and busybox ash read: the set letters, c, l, s and o, which takes the next word.
const ashLetters = "abCcEefIilmnopqsuVvx"

// ashCall reads dash and busybox ash: words of letters after - or + where every o takes the next word, until - or -- ends the options.
// unsigned holds the letters that count after + as well (busybox honours +s, dash clears it). busybox reads the rest of a - word
// after a second - as a long option name and ignores it. A lone + is skipped.
func ashCall(args []string, unsigned string, g *guesses) Call {
	var c Call
	i := 0
	for i < len(args) && optionWord(args[i]) {
		arg, at := args[i], i
		i++
		if arg == "-" || arg == "--" {
			break
		}
	letters:
		for k := 1; k < len(arg); k++ {
			switch letter := arg[k]; {
			case letter == 'c' || letter == 's' || letter == 'n':
				c.flag(letter, arg[0], unsigned)
			case letter == 'o':
				i++
			case letter == '-':
				if arg[0] == '-' {
					break letters
				}
			case strings.IndexByte(ashLetters, letter) < 0 && g.takes(at):
				i++
			}
		}
	}
	return c.at(args, i)
}

// zshCall parses zsh invocations. A lone '-' or '+', '--' or '+-', or a trailing '-' in a flag cluster terminates options. --name and
// +-name are long options (--emulate takes the next word), 'o' consumes the rest of its word or the next word, 'c' applies regardless of
// sign, and 's' follows its sign. Under native letters 'b' ends options after its word, whereas under sh option letters (zsh invoked as
// sh/ksh or with -o shoptionletters) 'b' is a plain flag. Letters and digits are known zsh flags, and other characters are evaluated both
// ways. Option letter sets update dynamically whenever -o/+o shoptionletters or --[no-]sh-option-letters appears.
func zshCall(args []string, shLetters bool, g *guesses) Call {
	var c Call
	i := 0
	if len(args) > 1 && args[0] == "--emulate" {
		i = 2
	}
	letterSet := func(name string, sign byte) {
		if on, ok := zshLetterOption(name); ok {
			shLetters = on == (sign == '-')
		}
	}
	for i < len(args) && optionWord(args[i]) {
		arg, at := args[i], i
		i++
		if len(arg) == 1 || arg == "--" || arg == "+-" {
			break
		}
		if arg[1] == '-' {
			if arg[2:] == "emulate" {
				i++
			} else {
				letterSet(arg[2:], arg[0])
			}
			continue
		}
		ends := false
	letters:
		for k := 1; k < len(arg); k++ {
			switch letter := arg[k]; {
			case letter == 'c' || letter == 's' || letter == 'n':
				c.flag(letter, arg[0], "c")
			case letter == 'b':
				ends = ends || !shLetters
			case letter == 'o':
				value := arg[k+1:]
				if k == len(arg)-1 {
					if i < len(args) {
						value = args[i]
					}
					i++
				}
				letterSet(value, arg[0])
				break letters
			case letter == '-':
				// A trailing - ends the options like a separate --, and anywhere else zsh refuses the word.
				ends = ends || k == len(arg)-1
			case !asciiAlnum(letter) && g.takes(at):
				if k == len(arg)-1 {
					i++
				}
				break letters
			}
		}
		if ends {
			break
		}
	}
	return c.at(args, i)
}

// zshLetterOption normalizes a zsh option name (ignoring case, underscores, dashes, and leading "no") and reports whether it toggles
// SH_OPTION_LETTERS on or off.
func zshLetterOption(name string) (on, ok bool) {
	plain := strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(name))
	if plain == "shoptionletters" {
		return true, true
	}
	if plain == "noshoptionletters" {
		return false, true
	}
	return false, false
}

// asciiAlnum reports whether b is an ASCII letter or digit.
func asciiAlnum(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// Option letters the Korn shells read: mksh and the pdksh family (T takes a word), and ksh93 (R takes a word).
const (
	mkshLetters  = "abCcefhiklmnoprsTUuvXx"
	ksh93Letters = "abBcCDeEfGhHiklmnoPprRstuvx"
)

// ksh93 long options, each a flag: the set -o names and the invocation names.
var ksh93Long = strs.Set("allexport", "bgnice", "braceexpand", "emacs", "errexit", "globstar", "gmacs", "histexpand", "ignoreeof",
	"interactive", "keyword", "letoctal", "login", "markdirs", "monitor", "multiline", "noclobber", "noexec", "noglob", "nolog", "notify",
	"nounset", "pipefail", "posix", "privileged", "restricted", "showme", "stdin", "trackall", "verbose", "vi", "viraw", "xtrace", "help",
	"version", "man", "usage")

// kshCall parses Korn shells using getopt-style +/- options: valued letters (o/T for mksh and pdksh, o/R for ksh93) consume the rest of
// their word or the next word, c and s follow their sign, and a single lone '-' or '+' immediately after options is skipped. When long is
// true (ksh93), --name and ++name are long options, only bare -- or ++ ends options, and a trailing 'o' leaves option-like next words for
// option scanning. For mksh and pdksh, any word starting with -- or ++ ends options.
func kshCall(args []string, valued string, long bool, g *guesses) Call {
	known := mkshLetters
	if long {
		known = ksh93Letters
	}
	var c Call
	i, ended := 0, false
	for i < len(args) && len(args[i]) > 1 && optionWord(args[i]) {
		arg, at := args[i], i
		i++
		if arg[1] == arg[0] && (len(arg) == 2 || !long) {
			ended = true
			break
		}
		if long && arg[1] == arg[0] {
			name, _, inline := strings.Cut(arg[2:], "=")
			if !inline && !ksh93Long[name] && g.takes(at) {
				i++
			}
			continue
		}
	letters:
		for k := 1; k < len(arg); k++ {
			switch letter := arg[k]; {
			case letter == 'c' || letter == 's' || letter == 'n':
				c.flag(letter, arg[0], "")
			case strings.IndexByte(valued, letter) >= 0:
				if k == len(arg)-1 && (!long || letter != 'o' || i >= len(args) || !(len(args[i]) > 1 && optionWord(args[i]))) {
					i++
				}
				break letters
			case strings.IndexByte(known, letter) < 0 && g.takes(at):
				if k == len(arg)-1 {
					i++
				}
				break letters
			}
		}
	}
	if !ended && i < len(args) && (args[i] == "-" || args[i] == "+") {
		i++
	}
	return c.at(args, i)
}

// yash shell option names and invocation flags, matched by unique prefix after yash normalizes them (letters and digits, lowercased).
// Its invocation options --profile and --rcfile take a value and are matched as written.
var yashOptions = []string{"allexport", "braceexpand", "caseglob", "clobber", "cmdline", "curasync", "curbg", "curstop", "dotglob", "emacs",
	"emptylastfield", "errexit", "errreturn", "exec", "extendedglob", "forlocal", "glob", "hashondef", "histspace", "ignoreeof",
	"interactive", "lealwaysrp", "lecompdebug", "leconvmeta", "lenoconvmeta", "lepredict", "lepredictempty", "lepromptsp", "levisiblebell",
	"log", "login", "markdirs", "monitor", "notify", "notifyle", "nullglob", "pipefail", "posixlycorrect", "stdin", "traceall", "unset",
	"verbose", "vi", "xtrace", "help", "version", "noprofile", "norcfile"}

// Option letters yash reads after - or +.
const yashLetters = "abCcefhilmnosuVvx"

// yashCall reads yash. Letters follow - or +, and o takes the rest of its word or else the next word. A long option is normalized the way
// yash does it (letters and digits only, lowercased), may be abbreviated, and may start with no to negate it: --cmdline is -c and
// --stdin is -s. --profile and --rcfile take the next word unless written with =. - or -- ends the options, and a lone + or ++ is the
// first operand.
func yashCall(args []string, g *guesses) Call {
	var c Call
	i := 0
	for i < len(args) && optionWord(args[i]) {
		arg, at := args[i], i
		if arg == "+" || arg == "++" {
			break
		}
		i++
		if arg == "-" || arg == "--" {
			break
		}
		if strings.HasPrefix(arg, "--") {
			raw, _, inline := strings.Cut(arg[2:], "=")
			if abbreviates(raw, "profile", 2) || abbreviates(raw, "rcfile", 1) {
				if !inline {
					i++
				}
				continue
			}
			name, on := yashOption(yashNormal(raw))
			switch name {
			case "cmdline":
				c.Command = on
			case "stdin":
				c.Stdin = on
			case "exec":
				c.NoExec = !on
			case "":
				// cmdline abbreviated so far that other names share the prefix: yash refuses the word, read here as -c either way.
				if normal := yashNormal(raw); normal != "" && strings.HasPrefix("cmdline", strings.TrimPrefix(normal, "no")) {
					c.Command = true
				}
				if !inline && g.takes(at) {
					i++
				}
			}
			continue
		}
	letters:
		for k := 1; k < len(arg); k++ {
			switch letter := arg[k]; {
			case letter == 'c' || letter == 's' || letter == 'n':
				c.flag(letter, arg[0], "")
			case letter == 'o':
				if k == len(arg)-1 {
					i++
				}
				break letters
			case strings.IndexByte(yashLetters, letter) < 0 && g.takes(at):
				if k == len(arg)-1 {
					i++
				}
				break letters
			}
		}
	}
	return c.at(args, i)
}

// yashNormal normalizes a long option name to lowercase ASCII letters and digits, matching yash.
func yashNormal(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, name)
}

// yashOption resolves a normalized yash long option the way yash does: an exact name or a prefix only one name has, or else, after a
// leading no, the same for the rest, which negates it. It returns the option name and whether it is turned on, or "" when the name
// is unknown or ambiguous.
func yashOption(name string) (string, bool) {
	resolve := func(n string) string {
		if n == "" {
			return ""
		}
		if slices.Contains(yashOptions, n) {
			return n
		}
		hit := ""
		for _, option := range yashOptions {
			if strings.HasPrefix(option, n) {
				if hit != "" {
					return ""
				}
				hit = option
			}
		}
		return hit
	}
	if option := resolve(name); option != "" {
		return option, true
	}
	if rest, negated := strings.CutPrefix(name, "no"); negated {
		if option := resolve(rest); option != "" {
			return option, false
		}
	}
	return "", true
}

// abbreviates reports whether name is option or a prefix of it at least least bytes long.
func abbreviates(name, option string, least int) bool {
	return len(name) >= least && strings.HasPrefix(option, name)
}

// names is a set of options spelled as short letters and long names.
type names struct {
	letters string
	long    []string
}

// letter reports whether the set holds short option letter b.
func (n names) letter(b byte) bool {
	return strings.IndexByte(n.letters, b) >= 0
}

// optionGrammar describes a shell that parses its options getopt_long style and stops at its first operand.
type optionGrammar struct {
	// Short option letters that are flags, and letters that take the rest of their word or else the next word (even one starting with -).
	flags, valued string
	// Long options mapped to whether they take a value (written with = or as the next word).
	long map[string]bool
	// Long options may be abbreviated to any unambiguous prefix.
	abbreviated bool
	// Every option is a name after one dash or two, and a flag never takes a word (Go's flag package): letters never cluster.
	named bool
	// Options taking a command string that executes instead of a script file.
	codes names
	// Options taking an init command string that executes before a script, -c string, or stdin (such as fish -C).
	inits names
	// Flag that makes the first operand the command string (elvish -c).
	codeOperand string
	// Options that only read the commands without running them.
	noExec names
}

// Shell option grammars handled by optionCalls.
var (
	// fish: getopt string +hPilNnvc:C:p:d:f:D:o:, where -c runs its command string and -C its init command after the config files and
	// before -c, the script or standard input.
	fishGrammar = optionGrammar{flags: "hPilNnv", valued: "cCpdfDo", long: map[string]bool{"command": true, "debug": true,
		"debug-output": true, "debug-stack-frames": true, "features": true, "help": false, "init-command": true, "interactive": false,
		"login": false, "no-config": false, "no-execute": false, "print-debug-categories": false, "print-rusage-self": false, "private": false,
		"profile": true, "profile-startup": true, "version": false}, abbreviated: true, codes: names{"c", []string{"command"}},
		inits: names{"C", []string{"init-command"}}, noExec: names{"n", []string{"no-execute"}}}
	// nushell: -c/--commands runs its string and exits, -e/--execute runs it before the prompt or the script.
	nuGrammar = optionGrammar{flags: "hvlin", valued: "ceItm", long: map[string]bool{"commands": true, "execute": true, "config": true,
		"env-config": true, "plugin-config": true, "include-path": true, "log-level": true, "log-target": true, "log-include": true,
		"log-exclude": true, "threads": true, "table-mode": true, "error-style": true, "testbin": true, "experimental-options": true,
		"plugins": true, "ide-goto-def": true, "ide-hover": true, "ide-complete": true, "ide-check": true, "stdin": false, "login": false,
		"interactive": false, "no-config-file": false, "no-history": false, "no-std-lib": false, "lsp": false, "ide-ast": false, "mcp": false,
		"help": false, "version": false}, codes: names{"c", []string{"commands"}}, inits: names{"e", []string{"execute"}}}
	// elvish: Go flags, where -c makes the first operand the code.
	elvishGrammar = optionGrammar{long: map[string]bool{"c": false, "norc": false, "rc": true, "i": false, "compileonly": false,
		"json": false, "help": false, "version": false, "buildinfo": false, "daemon": false, "sock": true, "db": true,
		"deprecation-level": true, "log": true, "web": false, "port": true, "lsp": false}, named: true, codeOperand: "c"}
	// xonsh: argparse, where -c takes the command string and long options may be abbreviated.
	xonshGrammar = optionGrammar{flags: "ilhV", valued: "cD", long: map[string]bool{"rc": true, "no-rc": false, "no-env": false,
		"no-script-cache": false, "cache-everything": false, "shell-type": true, "timings": false, "save-origin": false, "help": false,
		"version": false, "interactive": false, "login": false}, abbreviated: true, codes: names{"c", nil}}
	// Plan 9 rc and es: -c takes the command string.
	rcGrammar = optionGrammar{flags: "deiIlnopsvxV", valued: "c", codes: names{"c", nil}, noExec: names{"n", nil}}
)

// sashCall reads sash, which loops over the words starting with - and reads each of their letters: c takes the next whole word as the
// command string at once, f takes the next word as the script, p takes the next word, q, a and i are flags, and a - inside a word is
// ignored, so -- ends nothing. The first word not starting with - ends the options.
func sashCall(args []string, g *guesses) Call {
	var c Call
	script := -1
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		arg, at := args[i], i
		i++
		for k := 1; k < len(arg); k++ {
			switch letter := arg[k]; {
			case letter == '-', letter == 'q', letter == 'a', letter == 'i':
			case letter == 'c':
				c.Command = true
				if i < len(args) {
					c.Code, c.Has = args[i], true
					i++
				}
			case letter == 'f':
				if i < len(args) {
					script = i
					i++
				}
			case letter == 'p':
				i++
			case g.takes(at):
				i++
			}
		}
	}
	c.Operand = min(i, len(args))
	if script >= 0 && !c.Command {
		c.Operand = script
	}
	return c
}

// optionCalls parses a shell following grammar: flag clusters stop at the first valued letter (consuming the remainder or next word),
// long options accept '=' or the next word, '--' ends options, and the first positional word is the script. Each command-string option
// yields its own Call in order. Replacing options (such as fish -c, repeatable) override script execution, while init options (fish -C)
// prepend without replacing the main call.
func optionCalls(args []string, grammar optionGrammar, g *guesses) []Call {
	var base Call
	var codes, inits []string
	keep := func(letter byte, long, value string) {
		switch {
		case letter != 0 && grammar.codes.letter(letter), long != "" && slices.Contains(grammar.codes.long, long):
			codes = append(codes, value)
		case letter != 0 && grammar.inits.letter(letter), long != "" && slices.Contains(grammar.inits.long, long):
			inits = append(inits, value)
		}
	}
	i := 0
	for i < len(args) && len(args[i]) > 1 && args[i][0] == '-' {
		arg, at := args[i], i
		i++
		if arg == "--" {
			break
		}
		if grammar.named || strings.HasPrefix(arg, "--") {
			raw, value, inline := strings.Cut(strings.TrimPrefix(arg[1:], "-"), "=")
			name, takes, known := grammar.option(raw)
			if !known {
				takes = !inline && g.takes(at)
			}
			if takes && !inline && i < len(args) {
				value = args[i]
				i++
			}
			switch {
			case name != "" && name == grammar.codeOperand:
				base.Command = true
			case slices.Contains(grammar.noExec.long, name):
				base.NoExec = true
			case takes || inline:
				keep(0, name, value)
			}
			continue
		}
		for k := 1; k < len(arg); k++ {
			letter := arg[k]
			if strings.IndexByte(grammar.flags, letter) >= 0 {
				base.NoExec = base.NoExec || grammar.noExec.letter(letter)
				continue
			}
			if strings.IndexByte(grammar.valued, letter) < 0 && !g.takes(at) {
				continue
			}
			value := arg[k+1:]
			if value == "" && i < len(args) {
				value = args[i]
				i++
			}
			keep(letter, "", value)
			break
		}
	}
	base = base.at(args, i)
	var out []Call
	for _, code := range inits {
		call := base
		call.Command, call.Code, call.Has = true, code, true
		out = append(out, call)
	}
	if len(codes) == 0 || base.Command {
		return append(out, base)
	}
	for _, code := range codes {
		call := base
		call.Command, call.Code, call.Has = true, code, true
		out = append(out, call)
	}
	return out
}

// option resolves a long option name of the grammar, exact or (when the grammar allows it) by unique prefix, and reports whether it
// takes a value and whether it is known. An ambiguous prefix is not known.
func (grammar optionGrammar) option(name string) (string, bool, bool) {
	if takes, ok := grammar.long[name]; ok {
		return name, takes, true
	}
	if !grammar.abbreviated || name == "" {
		return name, false, false
	}
	hit := ""
	for option := range grammar.long {
		if strings.HasPrefix(option, name) {
			if hit != "" {
				return name, false, false
			}
			hit = option
		}
	}
	if hit == "" {
		return name, false, false
	}
	return hit, grammar.long[hit], true
}

// Option letters csh and tcsh read.
const cshLetters = "bcdDefFilmnqstvVxX"

// cshCall parses csh and tcsh: short option clusters after '-', where 'c' immediately consumes the next word as the command string
// (allowing further options afterward), 's'/'i'/'t' read stdin instead of running a script ('t' reads one line), 'D' consumes the rest of
// its word, and 'b' ends options after its word. '--' ends options.
func cshCall(args []string, g *guesses) Call {
	var c Call
	i := 0
	for i < len(args) && len(args[i]) > 1 && args[i][0] == '-' {
		arg, at := args[i], i
		i++
		if arg == "--" {
			break
		}
		ends := false
	letters:
		for k := 1; k < len(arg); k++ {
			switch letter := arg[k]; {
			case letter == 'c':
				c.Command, c.Has, c.Code = true, i < len(args), ""
				if i < len(args) {
					c.Code = args[i]
					i++
				}
			case letter == 's' || letter == 'i' || letter == 't':
				c.Stdin = true
			case letter == 'n':
				c.NoExec = true
			case letter == 'b':
				ends = true
			case letter == 'D':
				break letters
			case strings.IndexByte(cshLetters, letter) < 0 && g.takes(at):
				i++
			}
		}
		if ends {
			break
		}
	}
	c.Operand = min(i, len(args))
	return c
}
