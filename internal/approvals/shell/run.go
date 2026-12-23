package shell

import (
	"cmp"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Shared table of commands that launch other commands, parsed according to each tool's argument rules. Every approval floor (hardline
// variants, deny projections, lifecycle/self-repo walks, skill-lock guard, and runtime protection) uses this table covering prefix wrappers
// (sudo, env, timeout, etc.), shell-string wrappers (su -c, watch, ssh), and tools with command-running options (tar --to-command,
// git -c core.sshCommand, rsync -e, sed e, awk system()).

// Run is one command a wrapper invocation may run.
type Run struct {
	// At and End slice the wrapped command's words in args[At:End] for argument-vector runs.
	At, End int
	// Code is the shell command string passed to a shell when Shell is true.
	Code  string
	Shell bool
	// Remote reports that the command runs on another machine or in a container rather than locally.
	Remote bool
	// Host is the ssh destination where the command runs, or "".
	Host string
	// Mounts lists host directories bind-mounted into a container run along with container paths.
	Mounts []Mount
	// Root is the chroot target directory, or "".
	Root string
	// Fill replaces {} in find -exec commands, or "".
	Fill string
	// Feed describes how the wrapper consumes stdin: FeedItems appends stdin items to argv (xargs), FeedMakefile runs recipes from a stdin
	// makefile (make -f -), FeedCommands runs each stdin line as a shell command (bare sed e or awk system($0)), FeedEx runs stdin lines in
	// vim Ex mode, and FeedKeys sends keystrokes to vim outside Ex mode unless attached to a terminal. Empty means normal stdin. FeedCommands
	// also sets Unknown, whereas FeedEx and FeedKeys leave Unknown empty and rely on Typed when pipeline input is tracked.
	Feed string
	// Split is how xargs splits input into items: "" for whitespace/quotes, "\x00" for -0, or the -d delimiter.
	Split string
	// Replace is the xargs -I placeholder substituted in command words, or "".
	Replace string
	// Unknown describes an indirect command not visible on the command line (such as bare sed e or dynamic awk system()), or "".
	Unknown string
	// Guess reports that the run relies on guessing how an unknown option was parsed.
	Guess bool
	// Rejected reports that an option received an invalid value (such as a non-numeric timeout) so the wrapper would fail before exec.
	// The run stays marked as a guess for inspection without stripping the wrapper prefix.
	Rejected bool
}

// Mount is one folder a container run binds from this machine.
type Mount struct {
	// From is the raw host mount source from the command line (absolute, relative, ~, or shell expansion), and To is the container path.
	From, To string
	// ReadOnly reports that the container cannot write the folder (:ro, readonly).
	ReadOnly bool
}

// Standard input uses a run may make.
const (
	FeedItems    = "items"
	FeedMakefile = "makefile"
	FeedCommands = "commands"
	FeedEx       = "ex"
	FeedKeys     = "keys"
)

// Executes reports whether the run executes the wrapper's standard input: lines run by a shell, lines run by vim's Ex mode, or keys
// typed into vim.
func (r Run) Executes() bool {
	return r.Feed == FeedCommands || r.Feed == FeedEx || r.Feed == FeedKeys
}

// Typed returns the shell commands a run that executes its standard input (see Executes) runs when that input is input, and the reason
// it runs something input does not show, or "".
func (r Run) Typed(input string) (commands []string, unknown string) {
	switch r.Feed {
	case FeedCommands:
		return []string{input}, ""
	case FeedEx:
		return ExScript(input)
	case FeedKeys:
		return KeyCommands(input)
	}
	return nil, ""
}

// Argv returns the argument vector for a non-shell run, substituting Fill for '{}' in find commands.
func (r Run) Argv(args []string) []string {
	if r.Shell || r.At >= len(args) {
		return nil
	}
	out := slices.Clone(args[r.At:min(r.End, len(args))])
	if r.Fill != "" {
		for i, word := range out {
			out[i] = strings.ReplaceAll(word, "{}", r.Fill)
		}
	}
	return out
}

// key returns a deduplication identity for a run, ignoring Guess.
func (r Run) key() string {
	var b strings.Builder
	for _, n := range []int{r.At, r.End} {
		b.WriteString(strconv.Itoa(n))
		b.WriteByte(0)
	}
	for _, flag := range []bool{r.Shell, r.Remote, r.Rejected} {
		b.WriteString(strconv.FormatBool(flag))
		b.WriteByte(0)
	}
	for _, text := range []string{r.Code, r.Host, r.Root, r.Fill, r.Feed, r.Split, r.Replace, r.Unknown} {
		b.WriteString(strconv.Quote(text))
	}
	for _, m := range r.Mounts {
		b.WriteString(strconv.Quote(m.From))
		b.WriteString(strconv.Quote(m.To))
		b.WriteString(strconv.FormatBool(m.ReadOnly))
	}
	return b.String()
}

// Fed returns the argument vectors an xargs run executes when its standard input holds input: the command words with the items
// appended, or with -I, one vector per item with the replace string filled in.
func (r Run) Fed(args []string, input string) [][]string {
	words := r.Argv(args)
	items := xargsItems(input, r.Split, r.Replace != "")
	if r.Replace == "" {
		return [][]string{append(words, items...)}
	}
	var out [][]string
	for _, item := range items {
		filled := make([]string, len(words))
		for i, word := range words {
			filled[i] = strings.ReplaceAll(word, r.Replace, item)
		}
		out = append(out, filled)
	}
	return out
}

// xargsItems splits xargs input the way it reads it: on NUL with -0, at a -d delimiter, by lines with -I, or else at blanks and newlines
// with single quotes, double quotes and backslashes honoured.
func xargsItems(input, split string, lines bool) []string {
	switch {
	case split != "":
		var out []string
		for _, item := range strings.Split(input, split) {
			if item != "" {
				out = append(out, item)
			}
		}
		return out
	case lines:
		var out []string
		for _, line := range strings.Split(input, "\n") {
			if line = strings.TrimLeft(line, " \t"); line != "" {
				out = append(out, line)
			}
		}
		return out
	}
	if words, err := SplitPunct(input, "", false); err == nil {
		return words
	}
	return strings.Fields(input)
}

// Long option value kinds in a wrapper's table.
const (
	flag     = 0
	required = ':'
	optional = '?'
)

// wrapper is how one command that runs another command reads its own arguments, getopt_long style unless runs says otherwise: options
// stop at the first operand (every wrapper here parses with a leading + or its own scanner), a cluster of short letters ends at the
// first letter taking a value, and -- ends the options.
type wrapper struct {
	// Short options as a getopt string: a letter followed by : takes the rest of its word or else the next word, by :: only the rest.
	short string
	// Long options mapped to flag, required (= or the next word) or optional (= only).
	long map[string]byte
	// Long options are matched as written, never by unambiguous prefix.
	exact bool
	// Options that prevent the wrapper from launching a command (listings, queries, checks), as -x or --name.
	queries []string
	// Options requiring an integer value (as -x or --name), where an invalid value causes the wrapper to fail before exec.
	numeric []string
	// Operands before the command: timeout's duration, chroot's root, flock's lock file.
	operands int
	// Join command words and pass them to a shell rather than executing an argument vector.
	joined bool
	// The command runs on another machine or in a container.
	remote bool
	// A word of digits after a dash is a flag (nice -10).
	numbers bool
	// Every option is a flag or carries its value after = (firejail, valgrind), never in the next word.
	bare bool
	// Options may follow operands (GNU getopt without a leading +, as su and runuser parse): only -- ends them.
	permute bool
	// NAME=VALUE operands come before the command (env).
	assignments bool
	// Options taking a string that splits into words prepended to the wrapped command (such as env -S).
	split []string
	// Ordinary marks tools that perform their own work and only launch commands via select options or scripts (tar, git, sed),
	// so other checks (such as runtime file walks) continue inspecting the tool itself.
	ordinary bool
	// Custom run extractor overriding operandRuns for one option reading.
	runs func(l Lexer, args []string, r reading) []Run
}

// opt stores a parsed wrapper option (-x or resolved --long) and its value.
type opt struct {
	name, value string
	has         bool
	at          int
}

// reading stores one wrapper option-parsing outcome: parsed options in order and either the first operand index or all operand indices
// for permuting wrappers.
type reading struct {
	opts     []opt
	rest     int
	operands []int
	guess    bool
}

// value returns the last value given to any of the named options, and whether one was given.
func (r reading) value(names ...string) (string, bool) {
	for k := len(r.opts) - 1; k >= 0; k-- {
		if slices.Contains(names, r.opts[k].name) {
			return r.opts[k].value, true
		}
	}
	return "", false
}

// values returns every value given to any of the named options, in order.
func (r reading) values(names ...string) []string {
	var out []string
	for _, o := range r.opts {
		if slices.Contains(names, o.name) && o.has {
			out = append(out, o.value)
		}
	}
	return out
}

// has reports whether any of the named options was given.
func (r reading) has(names ...string) bool {
	_, ok := r.value(names...)
	return ok
}

// takes returns how short option letter c takes a value under the getopt string: flag, required, optional, or -1 when unknown.
func (w wrapper) takes(c byte) int {
	k := strings.IndexByte(w.short, c)
	if k < 0 || c == ':' {
		return -1
	}
	switch {
	case strings.HasPrefix(w.short[k+1:], "::"):
		return optional
	case strings.HasPrefix(w.short[k+1:], ":"):
		return required
	}
	return flag
}

// longOption matches a long option name exactly or by unique prefix, returning its canonical name and value kind, or known=false if
// unrecognized or ambiguous.
func (w wrapper) longOption(name string) (full string, kind byte, known bool) {
	if kind, ok := w.long[name]; ok {
		return name, kind, true
	}
	if w.exact || name == "" {
		return name, flag, false
	}
	hit := ""
	for option := range w.long {
		if strings.HasPrefix(option, name) {
			if hit != "" {
				return name, flag, false
			}
			hit = option
		}
	}
	if hit == "" {
		return name, flag, false
	}
	return hit, w.long[hit], true
}

// readOptions reads the options at the front of args under the choices g replays for options the table does not know.
func (w wrapper) readOptions(args []string, g *guesses) reading {
	var r reading
	i := 0
	for i < len(args) {
		word, at := args[i], i
		if word == "--" {
			i++
			break
		}
		if len(word) < 2 || word[0] != '-' {
			if !w.permute {
				break
			}
			r.operands = append(r.operands, i)
			i++
			continue
		}
		i++
		if w.numbers && wholeNumber(word[1:]) || w.bare {
			name, value, has := strings.Cut(word, "=")
			r.opts = append(r.opts, opt{name, value, has, at})
			continue
		}
		if strings.HasPrefix(word, "--") {
			raw, value, inline := strings.Cut(word[2:], "=")
			full, kind, known := w.longOption(raw)
			take := kind == required && !inline
			if !known {
				take = !inline && g.takes(at)
			}
			if take && i < len(args) {
				value, inline = args[i], true
				i++
			}
			r.opts = append(r.opts, opt{"--" + full, value, inline, at})
			continue
		}
		for k := 1; k < len(word); k++ {
			c := word[k]
			kind := w.takes(c)
			if kind == flag {
				r.opts = append(r.opts, opt{name: "-" + string(c), at: at})
				continue
			}
			if kind < 0 && !g.takes(at) {
				r.opts = append(r.opts, opt{name: "-" + string(c), at: at})
				continue
			}
			value, has := word[k+1:], k+1 < len(word)
			if !has && kind != optional && i < len(args) {
				value, has = args[i], true
				i++
			}
			r.opts = append(r.opts, opt{"-" + string(c), value, has, at})
			break
		}
	}
	r.rest = min(i, len(args))
	if w.permute {
		for k := r.rest; k < len(args); k++ {
			r.operands = append(r.operands, k)
		}
	}
	return r
}

// readings enumerates all flag/value combinations for unknown wrapper options. If unknown options exceed maxGuesses, every remaining word
// is also tried as a potential command start using the all-flags option set so commands behind many unknown options stay visible.
// Each reading charges l's budget before proceeding.
func (w wrapper) readings(l Lexer, args []string) []reading {
	var out []reading
	var flags reading
	first, over := -1, false
	pending := [][]bool{nil}
	for len(pending) > 0 {
		taken := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		l.spend(len(args) + 1)
		g := &guesses{taken: taken, first: -1}
		r := w.readOptions(args, g)
		r.guess = g.met > 0
		if taken == nil {
			flags = r
		}
		out = append(out, r)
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
		for k := max(first, 0) + 1; k <= len(args); k++ {
			extra := reading{opts: flags.opts, rest: k, guess: true}
			if w.permute {
				for x := k; x < len(args); x++ {
					extra.operands = append(extra.operands, x)
				}
			}
			out = append(out, extra)
		}
	}
	return out
}

// fails reports whether the reading gives a numeric option a value strtol rejects (it skips leading blanks), so the wrapper fails before
// it runs anything.
func (w wrapper) fails(r reading) bool {
	for _, o := range r.opts {
		if o.has && slices.Contains(w.numeric, o.name) && !wholeNumber(strings.TrimLeft(o.value, " \t\n\v\f\r")) {
			return true
		}
	}
	return false
}

// queried reports whether reading includes an option that suppresses command execution.
func (w wrapper) queried(r reading) bool {
	return slices.ContainsFunc(r.opts, func(o opt) bool { return slices.Contains(w.queries, o.name) })
}

// operandRuns applies the default wrapper rule: words after options and skipped wrapper operands form either an argument vector or a
// joined shell command string.
func (w wrapper) operandRuns(l Lexer, args []string, r reading) []Run {
	if len(w.split) > 0 && r.has(w.split...) {
		// The split string is the command, and the words after it are its arguments.
		if code, ok := l.EnvSplit(append([]string{"env"}, args...), false, nil); ok && code != "" {
			return []Run{{Code: code, Shell: true}}
		}
		return nil
	}
	at := r.rest + w.operands
	if w.assignments && at < len(args) && args[at] == "-" && (at == 0 || args[at-1] != "--") {
		// A lone - after env's options clears the environment like -i.
		at++
	}
	for w.assignments && at < len(args) && Assigns(args[at]) {
		at++
	}
	if at >= len(args) {
		return nil
	}
	if w.joined {
		return []Run{{Code: strings.Join(args[at:], " "), Shell: true, Remote: w.remote}}
	}
	return []Run{{At: at, End: len(args), Remote: w.remote}}
}

// Runs returns every command that wrapper name may execute for args across all option interpretations. Unknown options are evaluated both
// as flags and as taking a value so hidden commands stay visible, and runs with invalid numeric options stay marked as guesses.
// Returns nil for non-wrapper commands or invocations that execute nothing.
func Runs(name string, args []string) []Run {
	l := within(args)
	var out []Run
	_ = l.Run(func() { out = l.Runs(name, args) })
	return out
}

// within creates a bounded lexer sized for args when package helpers are called without a caller lexer: oversized invocations return empty
// here while approval floors using their own lexer mark them incomplete.
func within(args []string) Lexer {
	n := 0
	for _, arg := range args {
		n += utf8.RuneCountInString(arg) + 1
	}
	return Lexer{b: &budget{left: MaxScanUnits + UnitsPerChar*n, ends: map[string]map[int]int{}, known: map[textID]map[int]int{},
		plain: map[string]string{}, words: map[wordsAt]wordsRead{}, calls: map[string][]Call{}, runs: map[string][]Run{},
		memo: map[memoKey]any{}}}
}

// Runs wraps package Runs with lexer budgeting and per-detection memoization per (name, args).
func (l Lexer) Runs(name string, args []string) []Run {
	base, ok := WrapperName(name)
	if !ok {
		return nil
	}
	key := ""
	if l.b != nil {
		key = readingKey(base, args)
		if out, ok := l.b.runs[key]; ok {
			l.spend(1)
			return out
		}
	}
	w := wrappers[base]
	var out []Run
	seen := map[string]int{}
	for _, r := range w.readings(l, args) {
		if w.queried(r) {
			continue
		}
		// Each reading's runs cost up to the words after its options, so readings that start at every word charge for it.
		l.spend(len(args) - min(r.rest, len(args)) + 1)
		var runs []Run
		if w.runs != nil {
			runs = w.runs(l, args, r)
		} else {
			runs = w.operandRuns(l, args, r)
		}
		failed := w.fails(r)
		for _, run := range runs {
			run.Guess, run.Rejected = run.Guess || r.guess || failed, run.Rejected || failed
			k := run.key()
			if at, ok := seen[k]; ok {
				out[at].Guess = out[at].Guess && run.Guess
				continue
			}
			seen[k] = len(out)
			out = append(out, run)
		}
	}
	if l.b != nil {
		l.b.runs[key] = out
	}
	return out
}

// Option represents one parsed wrapper option (-x or expanded --long) and its optional value.
type Option struct {
	Name, Value string
	Has         bool
}

// Reading represents one wrapper option parse: parsed options in order, the args index for the first operand, and whether it guessed on an
// unknown option.
type Reading struct {
	Options []Option
	Rest    int
	Guess   bool
}

// Readings returns all option-parsing outcomes for wrapper name over args (matching Runs), or nil if name is not a wrapper.
func Readings(name string, args []string) []Reading {
	l := within(args)
	var out []Reading
	_ = l.Run(func() { out = l.Readings(name, args) })
	return out
}

// Readings is the package Readings with each reading charged to the budget of l.
func (l Lexer) Readings(name string, args []string) []Reading {
	base, ok := WrapperName(name)
	if !ok {
		return nil
	}
	var out []Reading
	for _, r := range wrappers[base].readings(l, args) {
		read := Reading{Rest: r.rest, Guess: r.guess}
		for _, o := range r.opts {
			read.Options = append(read.Options, Option{o.name, o.value, o.has})
		}
		out = append(out, read)
	}
	return out
}

// Has reports whether any of the named options is present in r.
func (r Reading) Has(names ...string) bool {
	return slices.ContainsFunc(r.Options, func(o Option) bool { return slices.Contains(names, o.Name) })
}

// Value returns the value from the last matching named option in r and whether a valued match was found.
func (r Reading) Value(names ...string) (string, bool) {
	for k := len(r.Options) - 1; k >= 0; k-- {
		if o := r.Options[k]; slices.Contains(names, o.Name) {
			return o.Value, o.Has
		}
	}
	return "", false
}

// Wrapper names spelled another way: GNU coreutils installed with a g prefix, and programs that read another wrapper's arguments.
var wrapperAliases = map[string]string{"genv": "env", "gnice": "nice", "gnohup": "nohup", "gtimeout": "timeout", "gstdbuf": "stdbuf",
	"gchroot": "chroot", "gtime": "time", "gxargs": "xargs", "gfind": "find", "slogin": "ssh", "autossh": "ssh", "podman": "docker",
	"nerdctl": "docker", "docker-compose": "compose", "proxychains4": "proxychains", "proxychains-ng": "proxychains", "sem": "parallel",
	"oc": "kubectl", "mosh": "ssh", "su-exec": "gosu", "gtar": "tar", "bsdtar": "tar", "gsed": "sed", "gawk": "awk", "mawk": "awk",
	"nawk": "awk", "busybox-awk": "awk", "vi": "vim", "view": "vim", "gvim": "vim", "gview": "vim", "vimdiff": "vim", "gvimdiff": "vim",
	"evim": "vim", "eview": "vim", "rvim": "vim", "rview": "vim", "rgvim": "vim", "rgview": "vim", "vim.tiny": "vim", "vim.basic": "vim",
	"vim.nox": "vim", "vim.gtk3": "vim", "nvi": "vim", "nex": "ex", "nview": "nvim", "gmake": "make", "bmake": "make",
	"compgen": "complete", "yarnpkg": "yarn", "mamba": "conda", "micromamba": "conda", "bundler": "bundle", "rtx": "mise",
	"rbenv": "pyenv", "nodenv": "pyenv", "goenv": "pyenv", "linux64": "linux32", "i386": "linux32", "x86_64": "linux32",
	"uname26": "linux32"}

// WrapperName returns the table name word reads under (the lowercased base name without .exe, GNU's g prefix and other aliases
// resolved) and whether it is a command that runs another command.
func WrapperName(word string) (string, bool) {
	name := strings.TrimSuffix(lowerName(lastPiece(word)), ".exe")
	if alias, ok := wrapperAliases[name]; ok {
		name = alias
	}
	_, ok := wrappers[name]
	return name, ok
}

// Ordinary reports whether name is a tool in the wrapper table that performs its own work and only runs commands via options or scripts
// (tar, git, rsync, sed, awk, vim, make), rather than a pure command wrapper.
func Ordinary(name string) bool {
	base, ok := WrapperName(name)
	return ok && wrappers[base].ordinary
}

// WrapperNames returns every name WrapperName accepts, aliases included, sorted.
func WrapperNames() []string {
	var out []string
	for name := range wrappers {
		out = append(out, name)
	}
	for alias := range wrapperAliases {
		out = append(out, alias)
	}
	slices.Sort(out)
	return out
}

// ValuedOptions returns the options of wrapper name that take a separate value word: short letters and long names without dashes.
func ValuedOptions(name string) (short string, long []string) {
	base, ok := WrapperName(name)
	if !ok {
		return "", nil
	}
	w := wrappers[base]
	for k := 0; k < len(w.short); k++ {
		if c := w.short[k]; c != ':' && w.takes(c) == required {
			short += string(c)
		}
	}
	for option, kind := range w.long {
		if kind == required {
			long = append(long, option)
		}
	}
	slices.Sort(long)
	return short, long
}

// Prefix reports whether wrapper name executes its remaining words directly after options with no preceding operands or shell-string joining,
// allowing regex patterns to skip straight past its options.
func Prefix(name string) bool {
	base, ok := WrapperName(name)
	if !ok {
		return false
	}
	w := wrappers[base]
	return w.runs == nil && w.operands == 0 && !w.joined && !w.remote
}

// Prefixes returns every name (aliases included) Prefix accepts, longest first, for patterns that run on command text.
func Prefixes() []string {
	var out []string
	for _, name := range WrapperNames() {
		if Prefix(name) {
			out = append(out, name)
		}
	}
	slices.SortStableFunc(out, func(a, b string) int { return len(b) - len(a) })
	return out
}

// Optioned reports whether wrapper name takes any option that leaves it running a command (busybox and toybox take only queries, and
// nohup, builtin and eatmydata none) or NAME=VALUE words before it (env, cross-env), so a pattern may skip options and assignments
// after its name.
func Optioned(name string) bool {
	base, ok := WrapperName(name)
	if !ok {
		return false
	}
	w := wrappers[base]
	if w.bare {
		return true
	}
	for k := 0; k < len(w.short); k++ {
		if c := w.short[k]; c != ':' && c != '+' && !slices.Contains(w.queries, "-"+string(c)) {
			return true
		}
	}
	for option := range w.long {
		if !slices.Contains(w.queries, "--"+option) {
			return true
		}
	}
	return w.numbers || w.assignments
}

// FlagLetters returns short flag letters for wrapper name that do not take an argument.
func FlagLetters(name string) string {
	base, ok := WrapperName(name)
	if !ok {
		return ""
	}
	w := wrappers[base]
	var out []byte
	for k := 0; k < len(w.short); k++ {
		if c := w.short[k]; c != ':' && c != '+' && w.takes(c) == flag {
			out = append(out, c)
		}
	}
	return string(out)
}

// LongName returns word with a long option of wrapper name, exact or abbreviated to an unambiguous prefix, spelled in full, keeping any
// =value. Any other word, and an ambiguous prefix, is returned unchanged.
func LongName(name, word string) string {
	base, ok := WrapperName(name)
	if !ok || !strings.HasPrefix(word, "--") || word == "--" {
		return word
	}
	raw, value, inline := strings.Cut(word[2:], "=")
	full, _, known := wrappers[base].longOption(raw)
	if !known {
		return word
	}
	if inline {
		return "--" + full + "=" + value
	}
	return "--" + full
}

// longs builds a long option table from names, each optionally followed by : (required value) or ? (optional value).
func longs(names ...string) map[string]byte {
	out := make(map[string]byte, len(names))
	for _, name := range names {
		switch {
		case strings.HasSuffix(name, ":"):
			out[strings.TrimSuffix(name, ":")] = required
		case strings.HasSuffix(name, "?"):
			out[strings.TrimSuffix(name, "?")] = optional
		default:
			out[name] = flag
		}
	}
	return out
}

// Wrapper option specifications modeled on each tool's getopt_long table (sudo, coreutils env/nice/timeout/stdbuf/chroot/time,
// util-linux setsid/ionice/chrt/taskset/flock/prlimit/setpriv/nsenter/unshare/su/runuser/script, findutils find/xargs, procps watch,
// OpenSSH ssh/scp/sftp, systemd run0, and others).
var wrappers = map[string]wrapper{
	// -h is help alone and takes a host when a word follows, so it is left out and read both ways.
	"sudo": {short: "+Aa:BbC:c:D:Eeg:HiKklNnPp:R:r:SsT:t:U:u:Vv", long: longs("askpass", "auth-type:", "background", "bell",
		"close-from:", "login-class:", "chdir:", "preserve-env?", "edit", "group:", "set-home", "help", "host:", "login", "remove-timestamp",
		"reset-timestamp", "list", "non-interactive", "preserve-groups", "prompt:", "chroot:", "role:", "stdin", "shell", "type:",
		"command-timeout:", "other-user:", "user:", "version", "validate"),
		queries: []string{"-l", "--list", "-v", "--validate", "-K", "--remove-timestamp", "-V", "--version", "--help", "-e", "--edit"},
		numeric: []string{"-C", "--close-from"}},
	// systemd's run0 (systemd 256 and later), which reads sudo-like options and runs its command through a transient unit.
	"run0": {short: "+nkKvu:g:D:i", long: longs("non-interactive", "reset-timestamp", "remove-timestamp", "validate", "user:", "group:",
		"chdir:", "machine:", "unit:", "property:", "description:", "slice:", "slice-inherit", "nice:", "setenv:", "background:",
		"shell-prompt-prefix:", "lightweight:", "area:", "via-shell", "pty", "pty-late", "pipe", "empower", "same-root-dir", "login", "help",
		"version"), queries: []string{"-v", "--validate", "-K", "--remove-timestamp", "--help", "--version"}},
	"doas": {short: "+C:Lnsu:", queries: []string{"-C", "-L"}},
	"env": {short: envOptions.short, long: envOptions.long, queries: envOptions.queries, assignments: true,
		split: []string{"-S", "--split-string"}},
	"exec":    {short: "cla:"},
	"nohup":   {long: longs("help", "version"), queries: []string{"--help", "--version"}},
	"setsid":  {short: "+cfwhV", long: longs("ctty", "fork", "wait", "help", "version"), queries: []string{"-h", "-V", "--help", "--version"}},
	"time":    {short: "+f:o:apqvV", long: longs("format:", "output:", "append", "portability", "quiet", "verbose", "help", "version"), queries: []string{"-V", "--help", "--version"}},
	"command": {short: "pvV", queries: []string{"-v", "-V"}},
	"builtin": {},
	"nice": {short: "+n:", long: longs("adjustment:", "help", "version"), numeric: []string{"-n", "--adjustment"}, numbers: true,
		queries: []string{"--help", "--version"}},
	"timeout": {short: "+fk:ps:v", long: longs("foreground", "kill-after:", "preserve-status", "signal:", "verbose", "help", "version"),
		queries: []string{"--help", "--version"}, runs: timeoutRuns},
	"stdbuf": {short: "+i:o:e:", long: longs("input:", "output:", "error:", "help", "version"), queries: []string{"--help", "--version"}},
	"ionice": {short: "+c:n:p:P:tu:hV", long: longs("class:", "classdata:", "pid:", "pgid:", "ignore", "uid:", "help", "version"),
		queries: []string{"-p", "--pid", "-P", "--pgid", "-u", "--uid", "-h", "-V", "--help", "--version"}, numeric: []string{"-n", "--classdata"}},
	// The priority is optional in util-linux 2.41 and later, so chrtRuns reads where the command starts.
	"chrt": {short: "+abdefimoprRT:P:D:U:X:OGvhV", long: longs("all-tasks", "batch", "deadline", "ext", "fifo", "idle", "max", "other", "pid",
		"rr", "reset-on-fork", "sched-runtime:", "sched-period:", "sched-deadline:", "clamp-min:", "clamp-max:", "deadline-overrun",
		"reclaim-grub", "verbose", "help", "version"), queries: []string{"-p", "--pid", "-m", "--max", "-h", "-V", "--help", "--version"},
		runs: chrtRuns},
	"taskset": {short: "+acphV", long: longs("all-tasks", "cpu-list", "pid", "help", "version"), operands: 1,
		queries: []string{"-p", "--pid", "-h", "-V", "--help", "--version"}},
	"chroot": {long: longs("groups:", "userspec:", "skip-chdir", "help", "version"), operands: 1, queries: []string{"--help", "--version"},
		runs: chrootRuns},
	"flock": {short: "+sexnoFuw:E:hV", long: longs("shared", "exclusive", "unlock", "nonblock", "nb", "timeout:", "wait:",
		"conflict-exit-code:", "close", "no-fork", "verbose", "help", "version"), queries: []string{"-h", "-V", "--help", "--version"},
		runs: flockRuns},
	// prlimit refuses --pid together with a command, read here as running it anyway.
	"prlimit": {short: "+p:o:c::d::e::f::i::l::m::n::q::r::s::t::u::v::x::y::hV", long: longs("pid:", "output:", "noheadings", "raw",
		"verbose", "core?", "data?", "nice?", "fsize?", "sigpending?", "memlock?", "rss?", "nofile?", "msgqueue?", "rtprio?", "stack?", "cpu?",
		"nproc?", "as?", "locks?", "rttime?", "help", "version"), queries: []string{"-h", "-V", "--help", "--version"}},
	"unbuffer": {short: "p"},
	// --show-limits prints the limits and then runs the command, so it is a flag.
	"xargs": {short: "+0a:d:E:e::I:i::L:l::n:opP:rs:txh", long: longs("null", "arg-file:", "delimiter:", "eof?", "replace?", "max-lines?",
		"max-args:", "open-tty", "interactive", "max-procs:", "no-run-if-empty", "max-chars:", "verbose", "exit", "process-slot-var:",
		"show-limits", "help", "version"), queries: []string{"--help", "--version"}, runs: xargsRuns},
	"screen":    {short: "+4:6:aAc:dDe:fFh:iL:lmOp:qQrRs:S:t:T:UvwxX:", exact: true, queries: []string{"-r", "-x", "-v", "-Q"}, runs: screenRuns},
	"pkexec":    {long: longs("user:", "disable-internal-agent", "keep-cwd", "help", "version"), exact: true, queries: []string{"--help", "--version"}},
	"eatmydata": {},
	"setpriv": {short: "+dhV", long: longs("dump", "nnp", "no-new-privs", "inh-caps:", "ambient-caps:", "bounding-set:", "ruid:", "euid:",
		"rgid:", "egid:", "reuid:", "regid:", "clear-groups", "keep-groups", "init-groups", "groups:", "securebits:", "pdeathsig:",
		"selinux-label:", "apparmor-profile:", "landlock-access:", "landlock-rule:", "seccomp-filter:", "reset-env", "help", "version"),
		queries: []string{"-d", "--dump", "-h", "-V", "--help", "--version"}},
	// -W/--wdns takes its value only when attached in util-linux 2.41 and later and the next word before that, so it is left out and
	// read both ways.
	"nsenter": {short: "+ahVt:m::u::i::n::N:p::C::U::T::S:G:r::w::ecFZ", long: longs("all", "target:", "mount?", "uts?", "ipc?", "net?",
		"pid?", "cgroup?", "user?", "time?", "user-parent", "setuid:", "setgid:", "preserve-credentials", "keep-caps", "root?", "wd?", "env",
		"no-fork", "follow-context", "join-cgroup", "net-socket:", "help", "version"), queries: []string{"-h", "-V", "--help", "--version"}},
	"unshare": {short: "+fhVmuinpCTUrR:w:S:G:cl:", long: longs("mount?", "uts?", "ipc?", "net?", "pid?", "user?", "cgroup?", "time?", "fork",
		"kill-child?", "mount-proc?", "mount-binfmt?", "map-root-user", "map-current-user", "map-user:", "map-group:", "map-users:",
		"map-groups:", "map-auto", "propagation:", "setgroups:", "root:", "wd:", "setuid:", "setgid:", "load-interp:", "monotonic:",
		"boottime:", "keep-caps", "help", "version"), queries: []string{"-h", "-V", "--help", "--version"}},
	"systemd-run": {short: "+hrC:H:M:E:p:tPqGdSu:", long: longs("help", "version", "user", "system", "scope", "unit:", "property:",
		"description:", "slice:", "slice-inherit", "remain-after-exit", "send-sighup", "service-type:", "uid:", "gid:", "nice:",
		"working-directory:", "same-dir", "setenv:", "pty", "pipe", "shell", "quiet", "on-active:", "on-boot:", "on-startup:",
		"on-unit-active:", "on-unit-inactive:", "on-calendar:", "on-timezone-change", "on-clock-change", "timer-property:", "path-property:",
		"socket-property:", "no-block", "wait", "collect", "no-ask-password", "host:", "machine:", "capsule:", "json:", "job-mode:",
		"ignore-failure", "background:", "expand-environment:"), queries: []string{"-h", "--help", "--version"}},
	"su": {short: "c:fg:G:lmpPs:Tw:hV", long: longs("command:", "session-command:", "fast", "group:", "supp-group:", "login",
		"preserve-environment", "pty", "no-pty", "shell:", "whitelist-environment:", "help", "version"), permute: true,
		queries: []string{"-h", "-V", "--help", "--version"}, runs: suRuns},
	"runuser": {short: "c:fg:G:lmpPs:Tu:w:hV", long: longs("command:", "session-command:", "fast", "group:", "supp-group:", "login",
		"preserve-environment", "pty", "no-pty", "shell:", "user:", "whitelist-environment:", "help", "version"), permute: true,
		queries: []string{"-h", "-V", "--help", "--version"}, runs: suRuns},
	"sg": {bare: true, runs: sgRuns},
	// gosu, su-exec and s6-setuidgid take the user, then the command.
	"gosu":         {operands: 1, bare: true},
	"s6-setuidgid": {operands: 1},
	"watch": {short: "+bcCd::eghn:pq:rtwxv", long: longs("beep", "color", "no-color", "differences?", "errexit", "chgexit", "interval:",
		"precise", "equexit:", "no-rerun", "no-title", "no-wrap", "exec", "help", "version", "no-linewrap"), queries: []string{"-v", "-h", "--help", "--version"},
		runs: watchRuns},
	// util-linux's -t takes its value only attached while BSD's takes the next word, so it is left out and read both ways.
	"script": {short: "+ac:E:efqB:I:O:T:m:o:Vh", long: longs("append", "command:", "echo:", "return", "flush", "force", "quiet",
		"log-io:", "log-in:", "log-out:", "log-timing:", "logging-format:", "output-limit:", "timing?", "version", "help"),
		queries: []string{"-V", "-h", "--version", "--help"}, runs: scriptRuns},
	"strace": {short: "+a:Ab:cCdDe:E:fFhiI:kno:O:p:P:qrs:S:tTu:U:vVwxX:yzZ", long: longs("abbrev:", "attach:", "argv0:",
		"const-print-style:", "columns:", "daemonize?", "debug", "decode-fds?", "decode-pids?", "detach-on:", "env:", "failed-only", "fault:",
		"follow-forks", "help", "inject:", "instruction-pointer", "kvm:", "namespace:", "no-abbrev", "output:", "output-separately", "quiet?",
		"raw:", "read:", "relative-timestamps?", "absolute-timestamps?", "seccomp-bpf", "signal:", "silent?", "stack-trace", "status:",
		"string-limit:", "successful-only", "summary", "summary-only", "summary-columns:", "summary-sort-by:", "summary-syscall-overhead:",
		"summary-wall-clock", "syscall-limit:", "syscall-times?", "timestamps?", "tips?", "trace:", "trace-fds:", "trace-path:", "user:",
		"verbose:", "version", "write:"), queries: []string{"-h", "-V", "--help", "--version"}},
	"ltrace":      {short: "+a:A:bcCD:e:fF:hiLl:n:o:p:rs:Stu:Vw:x:", long: longs("align:", "demangle", "help", "indent:", "library:", "output:", "version", "where:", "no-signals", "config:"), queries: []string{"-h", "-V", "--help", "--version"}},
	"valgrind":    {bare: true, queries: []string{"-h", "--help", "--version", "--help-debug", "--help-dyn-options"}},
	"numactl":     {short: "+ai:m:N:C:p:P:w:lbuHsf:L:I:M:o:Tt", long: longs("all", "interleave:", "membind:", "cpunodebind:", "physcpubind:", "preferred:", "preferred-many:", "weighted-interleave:", "localalloc", "balancing", "huge", "hardware", "show", "file:", "length:", "shmid:", "shmmode:", "offset:", "touch", "strict", "dump", "dump-nodes", "help"), queries: []string{"-H", "--hardware", "-s", "--show", "--help"}},
	"cgexec":      {short: "+g:h", long: longs("sticky", "help"), queries: []string{"-h", "--help"}},
	"runcon":      {short: "+cu:r:t:l:hV", long: longs("compute", "user:", "role:", "type:", "range:", "help", "version"), queries: []string{"-h", "-V", "--help", "--version"}, runs: runconRuns},
	"faketime":    {short: "+mfp:", long: longs("exclude-monotonic", "disable-shm", "date-prog:", "help", "version"), exact: true, operands: 1, queries: []string{"--help", "--version"}},
	"proxychains": {short: "+qf:"},
	"torsocks":    {short: "+u:p:a:P:idqh", long: longs("user:", "pass:", "address:", "port:", "isolate", "debug", "quiet", "shell", "help", "version"), queries: []string{"-h", "--help", "--version"}},
	"catchsegv":   {},
	"firejail":    {bare: true},
	"busybox":     {exact: true, long: longs("list", "list-full", "install", "help"), queries: []string{"--list", "--list-full", "--install", "--help"}},
	"toybox":      {exact: true, long: longs("long", "help", "version"), queries: []string{"--long", "--help", "--version"}},
	"find":        {bare: true, runs: findRuns},
	"parallel": {short: "+0a:C:d:E:I:j:J:kL:l::n:N:P:qrS:s:tuvX", long: longs("null", "arg-file:", "arg-file-sep:", "arg-sep:", "basefile:",
		"bf:", "bar", "block:", "block-size:", "colsep:", "compress-program:", "decompress-program:", "delay:", "delimiter:", "env:", "eta",
		"filter:", "group", "halt:", "halt-on-error:", "header:", "hostgroups", "joblog:", "jobs:", "keep-order", "load:", "max-args:",
		"max-chars:", "max-lines?", "max-procs:", "max-replace-args:", "memfree:", "memsuspend:", "nice:", "onall", "pipe", "plus",
		"process-slot-var:", "profile:", "quote", "results:", "res:", "retries:", "return:", "rpl:", "semaphore", "shebang", "sshdelay:",
		"sshlogin:", "sshloginfile:", "slf:", "tag", "tagstring:", "termseq:", "timeout:", "tmpdir:", "transferfile:", "tf:", "verbose",
		"workdir:", "wd:", "help", "version", "number-of-cpus", "number-of-cores", "citation"), queries: []string{"--help", "--version",
		"--number-of-cpus", "--number-of-cores", "--citation"}, runs: parallelRuns},
	"tmux":    {short: "+2CDlNuVvc:f:L:S:T:", queries: []string{"-V"}, runs: tmuxRuns},
	"ssh":     {short: sshOptions.short, queries: sshOptions.queries, remote: true, runs: sshRuns},
	"scp":     {short: "+346ABCOpqRrTvc:D:F:i:J:l:o:P:S:X:", bare: true, ordinary: true, runs: copyRuns},
	"sftp":    {short: "+46AaCfNpqrvB:b:c:D:F:i:J:l:o:P:R:S:s:X:", bare: true, ordinary: true, runs: copyRuns},
	"sshpass": {short: "+p:f:d:eP:vhV", queries: []string{"-h", "-V"}},
	"docker":  {bare: true, runs: dockerRuns},
	"compose": {bare: true, runs: composeRuns},
	"kubectl": {bare: true, runs: kubectlRuns},
	"wsl": {short: "+d:u:e", long: longs("exec", "distribution:", "distribution-id:", "user:", "cd:", "shell-type:", "system", "install",
		"list", "shutdown", "terminate", "unregister", "export", "import", "import-in-place", "set-default", "set-default-version",
		"set-version", "status", "update", "help", "version", "mount", "unmount", "manage", "debug-shell", "uninstall"),
		queries: []string{"-l", "--list", "--install", "--shutdown", "--terminate", "--unregister", "--export", "--import", "--import-in-place",
			"--set-default", "--set-default-version", "--set-version", "--status", "--update", "--help", "--version", "--mount", "--unmount",
			"--manage", "--debug-shell", "--uninstall"}, runs: wslRuns},
	"caffeinate":   {short: "+disumt:w:"},
	"sandbox-exec": {short: "+f:n:p:D:"},
	"arch":         {bare: true, runs: archRuns},
	"cpulimit":     {short: "+l:e:p:P:Lzikqvh", long: longs("limit:", "exe:", "pid:", "path:", "lazy", "include-children", "kill", "quiet", "verbose", "help"), queries: []string{"-h", "--help"}},
	"chpst":        {short: "+u:U:b:e:/:C:n:l:L:m:d:o:p:f:c:r:t:vP012"},
	"setuidgid":    {operands: 1},
	"ifne":         {short: "+n"},
	"chronic":      {short: "+evd"},
	"nocache":      {short: "+n:D:f"},
	"trickle":      {short: "+hvVsd:u:w:t:l:n:"},
	"timelimit":    {short: "+pqs:S:t:T:"},
	"softlimit":    {short: "+a:c:d:f:l:m:o:p:r:s:t:"},
	"fakeroot":     {short: "+l:s:i:ub:hv", long: longs("lib:", "faked:", "unknown-is-real", "fd-base:", "help", "version"), queries: []string{"-h", "-v", "--help", "--version"}},
	// bubblewrap: options consuming one or two words before the command, handled by bwrapRuns.
	"bwrap":            {bare: true, runs: bwrapRuns},
	"flatpak-spawn":    {bare: true},
	"dbus-run-session": {long: longs("config-file:", "dbus-daemon:", "help", "version"), queries: []string{"--help", "--version"}},
	"xvfb-run":         {short: "+ae:f:hln:p:s:w:", long: longs("auto-servernum", "error-file:", "auth-file:", "help", "listen-tcp", "server-num:", "xauth-protocol:", "server-args:", "wait:"), queries: []string{"-h", "--help"}},
	// cmd's start and call, and Windows runas, which run the command after them (start after an optional window title and switches).
	"start": {bare: true, runs: startRuns},
	"call":  {bare: true},
	"runas": {bare: true, runs: runasRuns},
	// Ordinary programs that run a command through one of their options or their own script.
	"tar":      {bare: true, ordinary: true, runs: tarRuns},
	"rsync":    {bare: true, ordinary: true, runs: rsyncRuns},
	"git":      {bare: true, ordinary: true, runs: gitRuns},
	"trap":     {bare: true, ordinary: true, runs: trapRuns},
	"complete": {bare: true, ordinary: true, runs: completeRuns},
	"bind":     {bare: true, ordinary: true, runs: bindRuns},
	"bindkey":  {bare: true, ordinary: true, runs: bindkeyRuns},
	"make":     {bare: true, ordinary: true, runs: makeRuns},
	"sed":      {bare: true, ordinary: true, runs: sedRuns},
	"awk":      {bare: true, ordinary: true, runs: awkRuns},
	"vim":      {bare: true, ordinary: true, runs: vimRuns(vimVisual)},
	"ex":       {bare: true, ordinary: true, runs: vimRuns(vimEx)},
	"nvim":     {bare: true, ordinary: true, runs: vimRuns(vimNeo)},
	// Package runners, environment/version managers, and secret-loading wrappers handled in runners.go.
	// -p specifies a package for npx but is a flag in npm, and -n takes a value in some npx versions, so both are omitted to be tried both ways.
	"npx": {short: "+c:p:w:C:m:L:ydqsgflavhH", long: npmLong, exact: true, queries: []string{"--help", "--usage", "--version", "-h", "-H",
		"-v"}, runs: npxRuns},
	"npm": {short: npmOptions.short, long: npmLong, exact: true, permute: true, ordinary: true, queries: npmOptions.queries,
		runs: npmRuns},
	"pnpx":      {short: pnpmOptions.short, long: pnpmOptions.long, exact: true, queries: pnpmOptions.queries, runs: pnpxRuns},
	"pnpm":      {bare: true, ordinary: true, runs: pnpmRuns},
	"yarn":      {bare: true, ordinary: true, runs: yarnRuns},
	"bunx":      {short: bunOptions.short, long: bunOptions.long, exact: true, queries: bunOptions.queries},
	"bun":       {bare: true, ordinary: true, runs: bunRuns},
	"uvx":       {short: uvOptions.short, long: uvOptions.long, exact: true, queries: uvOptions.queries},
	"uv":        {bare: true, ordinary: true, runs: uvRuns},
	"pipx":      {bare: true, ordinary: true, runs: pipxRuns},
	"poetry":    {bare: true, ordinary: true, runs: runSubcommand(poetryOptions)},
	"hatch":     {bare: true, ordinary: true, runs: hatchRuns},
	"pdm":       {bare: true, ordinary: true, runs: runSubcommand(pdmOptions)},
	"rye":       {bare: true, ordinary: true, runs: runSubcommand(ryeOptions)},
	"conda":     {bare: true, ordinary: true, runs: runSubcommand(condaOptions)},
	"pixi":      {bare: true, ordinary: true, runs: pixiRuns},
	"nix":       {bare: true, ordinary: true, runs: nixRuns},
	"nix-shell": {bare: true, ordinary: true, runs: nixShellRuns},
	"devbox":    {bare: true, ordinary: true, runs: devboxRuns},
	"mise":      {bare: true, ordinary: true, runs: miseRuns},
	"asdf":      {bare: true, ordinary: true, runs: asdfRuns},
	"direnv":    {bare: true, ordinary: true, runs: execSubcommand(wrapper{}, 1, "exec")},
	"pyenv":     {bare: true, ordinary: true, runs: execSubcommand(wrapper{}, 0, "exec")},
	"bundle":    {bare: true, ordinary: true, runs: execSubcommand(bundleOptions, 0, "exec", "exe", "ex", "e")},
	"rustup":    {bare: true, ordinary: true, runs: execSubcommand(rustupOptions, 1, "run")},
	"volta":     {bare: true, ordinary: true, runs: execSubcommand(voltaOptions, 0, "run")},
	"fnm":       {bare: true, ordinary: true, runs: execSubcommand(fnmOptions, 0, "exec")},
	"dotenvx":   {bare: true, ordinary: true, runs: execSubcommand(dotenvxOptions, 0, "run")},
	// -c takes an optional value and -q differs between tools sharing this name, so both are evaluated both ways.
	"dotenv": {short: "+e:v:p:f:o", long: longs("file:", "quote:", "export:", "override", "help", "version"), exact: true,
		queries: []string{"-p", "--help", "--version"}, runs: dotenvRuns},
	"cross-env":       {assignments: true},
	"cross-env-shell": {assignments: true, joined: true},
	"envchain": {long: longs("set", "list", "unset", "noecho", "require-passphrase", "no-require-passphrase", "help"), exact: true,
		operands: 1, queries: []string{"--set", "--list", "--unset", "--help"}},
	"doppler":   {bare: true, ordinary: true, runs: dashRuns},
	"op":        {bare: true, ordinary: true, runs: dashRuns},
	"aws-vault": {bare: true, ordinary: true, runs: dashRuns},
	"infisical": {bare: true, ordinary: true, runs: dashRuns},
	"chamber":   {bare: true, ordinary: true, runs: dashRuns},
	// Other programs that run the command after their options: setarch and the names it goes by, init shims, and watchers.
	"setarch": {short: setarchOptions.short, long: setarchOptions.long, queries: setarchOptions.queries, runs: setarchRuns},
	"linux32": {short: setarchOptions.short, long: setarchOptions.long, queries: setarchOptions.queries},
	"tini":    {short: "+hvwgslp:e:", queries: []string{"-h", "-l"}},
	"dumb-init": {short: "+cr:vhV", long: longs("single-child", "rewrite:", "verbose", "help", "version"),
		queries: []string{"-h", "-V", "--help", "--version"}},
	"torify": {},
	"systemd-inhibit": {short: "+h", long: longs("what:", "who:", "why:", "mode:", "list", "no-pager", "no-legend", "no-ask-password",
		"help", "version"), queries: []string{"-h", "--list", "--help", "--version"}},
	"entr": {short: "+acdnprsxz", runs: entrRuns},
	// -c and --clear take a value only when it is attached, so they are left out and read both ways.
	"watchexec": {short: "+w:e:f:i:s:d:o:E:rpnNvqhV", long: longs("watch:", "exts:", "filter:", "ignore:", "signal:", "debounce:",
		"on-busy-update:", "env:", "shell:", "workdir:", "delay-run:", "stop-signal:", "stop-timeout:", "project-origin:",
		"emit-events-to:", "watch-file:", "filter-file:", "ignore-file:", "fs-events:", "wrap-process:", "restart", "postpone", "notify",
		"no-vcs-ignore", "no-project-ignore", "no-global-ignore", "no-default-ignore", "no-discover-ignore", "ignore-nothing", "no-meta",
		"no-process-group", "no-environment", "only-emit-events", "bell", "timings", "quiet", "help", "version"), exact: true,
		queries: []string{"-h", "-V", "--help", "--version"}, runs: watchexecRuns},
	"hyperfine":    {bare: true, runs: stringRuns},
	"concurrently": {bare: true, runs: stringRuns},
	"nodemon":      {bare: true, ordinary: true, runs: nodemonRuns},
}

// Option tables the wrapper readers use themselves (ssh reads its options again after the destination, and EnvSplit reads env's
// options in an -S string), kept apart from wrappers so its readers do not refer back to it.
var (
	sshOptions = wrapper{short: "+46AaCfGgKkMNnqsTtVvXxYyB:b:c:D:E:e:F:I:i:J:L:l:m:O:o:P:p:Q:R:S:W:w:", queries: []string{"-G", "-O", "-Q",
		"-V"}}
	envOptions = wrapper{short: "+a:C:iS:u:v0", long: longs("argv0:", "chdir:", "ignore-environment", "split-string:", "unset:", "null",
		"debug", "block-signal?", "default-signal?", "ignore-signal?", "list-signal-handling", "help", "version"),
		queries: []string{"--help", "--version"}}
)

// timeoutRuns parses `timeout DURATION COMMAND...`: if the first operand is not a valid duration, timeout fails, so both the first operand
// and the following word are checked.
func timeoutRuns(_ Lexer, args []string, r reading) []Run {
	at := r.rest
	if at+1 >= len(args) {
		if at < len(args) && !timeoutDuration(args[at]) {
			return []Run{{At: at, End: len(args)}}
		}
		return nil
	}
	if timeoutDuration(args[at]) {
		return []Run{{At: at + 1, End: len(args)}}
	}
	return []Run{{At: at, End: len(args)}, {At: at + 1, End: len(args), Guess: true}}
}

// chrtRuns parses `chrt [options] [PRIORITY] COMMAND...`, where priority is optional in util-linux 2.41+: a numeric first word followed by
// more words is treated as priority, and any other first word is treated as the command.
func chrtRuns(_ Lexer, args []string, r reading) []Run {
	at := r.rest
	if at < len(args) && digitsOnly(args[at]) {
		at++
	}
	if at >= len(args) {
		return nil
	}
	return []Run{{At: at, End: len(args)}}
}

// chrootRuns reads chroot NEWROOT [COMMAND...], which runs an interactive shell when no command follows.
func chrootRuns(_ Lexer, args []string, r reading) []Run {
	if r.rest+1 >= len(args) {
		return nil
	}
	return []Run{{At: r.rest + 1, End: len(args), Root: args[r.rest]}}
}

// flockRuns parses `flock FILE -c COMMAND` (shell string) and `flock FILE COMMAND [ARG...]`. A lone file-descriptor operand executes nothing.
func flockRuns(_ Lexer, args []string, r reading) []Run {
	at := r.rest + 1
	if at >= len(args) {
		return nil
	}
	if args[at] == "-c" || args[at] == "--command" {
		if at+1 < len(args) {
			return []Run{{Code: args[at+1], Shell: true}}
		}
		return nil
	}
	return []Run{{At: at, End: len(args)}}
}

// xargsRuns reads xargs [options] [COMMAND...]: the command (echo when none is given) runs with the items xargs reads from standard
// input or an -a file appended, or with -I, put in place of the replace string.
func xargsRuns(_ Lexer, args []string, r reading) []Run {
	run := Run{At: r.rest, End: len(args), Feed: FeedItems}
	if r.has("-a", "--arg-file") {
		run.Feed = ""
	}
	if r.has("-0", "--null") {
		run.Split = "\x00"
	}
	if d, ok := r.value("-d", "--delimiter"); ok && d != "" {
		run.Split = xargsDelimiter(d)
	}
	if replace, ok := r.value("-I", "-i", "--replace"); ok {
		run.Replace = cmp.Or(replace, "{}")
	}
	if r.rest >= len(args) {
		return nil
	}
	return []Run{run}
}

// xargsDelimiter reads an xargs -d value: a character or a C escape such as \n or \t.
func xargsDelimiter(d string) string {
	if unquoted, err := strconv.Unquote(`"` + d + `"`); err == nil && unquoted != "" {
		return unquoted
	}
	return d
}

// suRuns parses permuting su and runuser options: -c/--command/--session-command pass a string to the user's shell, and `runuser -u USER`
// executes operands directly. Remaining operands after optional '-' and user pass through sh (so `su root -- -c 'x'` executes x).
func suRuns(l Lexer, args []string, r reading) []Run {
	var out []Run
	for _, code := range r.values("-c", "--command", "--session-command") {
		out = append(out, Run{Code: code, Shell: true})
	}
	operands := r.operands
	if r.has("-u", "--user") {
		if len(operands) > 0 && len(out) == 0 {
			out = append(out, Run{At: operands[0], End: len(args)})
		}
		return out
	}
	if len(operands) > 0 && args[operands[0]] == "-" {
		operands = operands[1:]
	}
	if len(operands) > 1 {
		rest := make([]string, 0, len(operands)-1)
		for _, k := range operands[1:] {
			rest = append(rest, args[k])
		}
		for _, call := range l.Calls("sh", rest) {
			if call.Has {
				out = append(out, Run{Code: call.Code, Shell: true, Guess: call.Guess})
			}
		}
	}
	return out
}

// sgRuns parses `sg [-] GROUP [-c] COMMAND`, passing COMMAND to /bin/sh -c. Each word after the group is inspected as a candidate command string.
func sgRuns(_ Lexer, args []string, _ reading) []Run {
	at := 0
	if at < len(args) && args[at] == "-" {
		at++
	}
	at++
	if at < len(args) && args[at] == "-c" {
		at++
	}
	var out []Run
	for ; at < len(args); at++ {
		out = append(out, Run{Code: args[at], Shell: true})
	}
	return out
}

// watchRuns parses watch: words join into a string passed to sh -c unless -x/--exec executes them as an argument vector.
func watchRuns(_ Lexer, args []string, r reading) []Run {
	if r.rest >= len(args) {
		return nil
	}
	if r.has("-x", "--exec") {
		return []Run{{At: r.rest, End: len(args)}}
	}
	return []Run{{Code: strings.Join(args[r.rest:], " "), Shell: true}}
}

// scriptRuns parses util-linux `script -c/--command` (passed to a shell) and BSD/macOS `script [options] [file [command ...]]` positional commands.
func scriptRuns(_ Lexer, args []string, r reading) []Run {
	var out []Run
	for _, code := range r.values("-c", "--command") {
		out = append(out, Run{Code: code, Shell: true})
	}
	if r.rest+1 < len(args) {
		out = append(out, Run{At: r.rest + 1, End: len(args), Guess: true})
	}
	return out
}

// Screen subcommands that execute commands: exec and screen run their arguments, while stuff sends keystrokes to the window's shell.
var screenRunners = strs.Set("exec", "screen", "stuff")

// screenRuns reads screen [-options] [cmd [args]], where a listing (-ls, -list, -wipe, a cluster such as -dls) runs nothing. -X sends a
// screen command to a running session: stuff types its text into the shell there, exec runs its words after an optional redirection
// spec, and screen opens a window running its words.
func screenRuns(_ Lexer, args []string, r reading) []Run {
	if slices.ContainsFunc(args[:r.rest], screenList) {
		return nil
	}
	if command, ok := r.value("-X"); ok {
		operands := args[r.rest:]
		if command == "" && len(operands) > 0 {
			command, operands = operands[0], operands[1:]
		}
		at := len(args) - len(operands)
		switch {
		case !screenRunners[command] || len(operands) == 0:
			return nil
		case command == "stuff":
			return []Run{{Code: strings.TrimSuffix(strings.Join(operands, " "), "^M"), Shell: true, Guess: true}}
		case command == "exec":
			if strings.Trim(operands[0], ".!|:") == "" {
				at++
			}
		default:
			for at < len(args) && strings.HasPrefix(args[at], "-") {
				switch args[at] {
				case "-t", "-Logfile", "-T", "-h":
					at++
				}
				at++
			}
		}
		if at >= len(args) {
			return nil
		}
		return []Run{{At: at, End: len(args)}}
	}
	if r.rest >= len(args) {
		return nil
	}
	return []Run{{At: r.rest, End: len(args)}}
}

// cmd start switches that take the next word.
var startValued = strs.Set("/d", "/node", "/affinity")

// startRuns reads cmd's start ["title"] [/switches] COMMAND: the switches after / come first, and the first operand is the command or,
// when cmd saw it quoted (which the words no longer show), a window title with the switches and the command after it.
func startRuns(_ Lexer, args []string, _ reading) []Run {
	skip := func(at int) int {
		for at < len(args) && strings.HasPrefix(args[at], "/") {
			if startValued[strings.ToLower(args[at])] {
				at++
			}
			at++
		}
		return at
	}
	at := skip(0)
	if at >= len(args) {
		return nil
	}
	out := []Run{{At: at, End: len(args)}}
	if after := skip(at + 1); after < len(args) {
		out = append(out, Run{At: after, End: len(args), Guess: true})
	}
	return out
}

// runasRuns reads Windows runas: /noprofile, /profile, /env, /netonly, /savecred, /smartcard, /machine (with optional :arch),
// /user:NAME and /trustlevel:LEVEL come before the command string operand; /showtrustlevels runs nothing.
func runasRuns(_ Lexer, args []string, _ reading) []Run {
	i := 0
	for i < len(args) {
		lower := strings.ToLower(args[i])
		switch {
		case lower == "/showtrustlevels" || lower == "/?" || lower == "/help":
			return nil
		case lower == "/noprofile" || lower == "/profile" || lower == "/env" || lower == "/netonly" ||
			lower == "/savecred" || lower == "/smartcard" || lower == "/machine":
			i++
		case strings.HasPrefix(lower, "/user:") || strings.HasPrefix(lower, "/trustlevel:") || strings.HasPrefix(lower, "/machine:"):
			i++
		default:
			goto command
		}
	}
command:
	if i >= len(args) {
		return nil
	}
	rest := args[i:]
	if len(rest) == 1 {
		parts := windowsSplit(rest[0])
		if len(parts) == 0 {
			return nil
		}
		return []Run{{Code: Join(parts...), Shell: true}}
	}
	if strings.ContainsAny(rest[0], " \t\"\\") {
		if parts := windowsSplit(strings.Join(rest, " ")); len(parts) > 0 {
			return []Run{{Code: Join(parts...), Shell: true}}
		}
	}
	return []Run{{At: i, End: len(args)}}
}

// windowsSplit splits a Windows command line string into argv tokens using CommandLineToArgvW quoting rules.
func windowsSplit(line string) []string {
	var out []string
	var cur strings.Builder
	inArg, quoted := false, false
	flush := func() {
		if inArg {
			out = append(out, cur.String())
			cur.Reset()
			inArg = false
		}
	}
	for i := 0; i < len(line); {
		c := line[i]
		if !quoted && (c == ' ' || c == '\t') {
			flush()
			i++
			continue
		}
		inArg = true
		switch c {
		case '\\':
			slashes := 0
			for i < len(line) && line[i] == '\\' {
				slashes++
				i++
			}
			if i < len(line) && line[i] == '"' {
				cur.WriteString(strings.Repeat(`\`, slashes/2))
				if slashes%2 == 1 {
					cur.WriteByte('"')
					i++
				}
			} else {
				cur.WriteString(strings.Repeat(`\`, slashes))
			}
		case '"':
			if quoted && i+1 < len(line) && line[i+1] == '"' {
				cur.WriteByte('"')
				i += 2
			} else {
				quoted = !quoted
				i++
			}
		default:
			cur.WriteByte(c)
			i++
		}
	}
	flush()
	return out
}

// runconRuns reads runcon CONTEXT COMMAND [args], or runcon with -u, -r, -t or -l (and no context operand) before the command.
func runconRuns(_ Lexer, args []string, r reading) []Run {
	at := r.rest
	if !r.has("-u", "--user", "-r", "--role", "-t", "--type", "-l", "--range") {
		at++
	}
	if at >= len(args) {
		return nil
	}
	return []Run{{At: at, End: len(args)}}
}

// archRuns reads macOS arch: -arch NAME or -NAME (-x86_64, -arm64) pick the architecture, -c clears the environment, -d NAME and
// -e NAME=VALUE edit it, and the first other word is the command.
func archRuns(_ Lexer, args []string, _ reading) []Run {
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		switch args[i] {
		case "-arch", "-d", "-e":
			i++
		case "--":
			i++
			if i < len(args) {
				return []Run{{At: i, End: len(args)}}
			}
			return nil
		}
		i++
	}
	if i >= len(args) {
		return nil
	}
	return []Run{{At: i, End: len(args)}}
}

// bubblewrap option arities (0, 1, or 2 following words). Unlisted options are evaluated as taking 0, 1, or 2 words.
var (
	bwrapTwo = strs.Set("--bind", "--bind-try", "--dev-bind", "--dev-bind-try", "--ro-bind", "--ro-bind-try", "--symlink", "--setenv",
		"--chmod", "--file", "--bind-data", "--ro-bind-data", "--bind-fd", "--ro-bind-fd", "--overlay-src")
	bwrapOne = strs.Set("--args", "--argv0", "--chdir", "--dev", "--proc", "--tmpfs", "--mqueue", "--dir", "--remount-ro", "--unsetenv",
		"--uid", "--gid", "--hostname", "--lock-file", "--sync-fd", "--userns", "--userns2", "--pidns", "--seccomp", "--add-seccomp-fd",
		"--block-fd", "--userns-block-fd", "--info-fd", "--json-status-fd", "--cap-add", "--cap-drop", "--exec-label", "--file-label",
		"--perms", "--size", "--tmp-overlay", "--ro-overlay", "--overlay")
	bwrapNone = strs.Set("--help", "--version", "--level-prefix", "--unshare-all", "--share-net", "--unshare-user", "--unshare-user-try",
		"--unshare-ipc", "--unshare-pid", "--unshare-net", "--unshare-uts", "--unshare-cgroup", "--unshare-cgroup-try", "--clearenv",
		"--new-session", "--die-with-parent", "--as-pid-1", "--disable-userns", "--assert-userns-disabled")
)

// bwrapRuns parses `bwrap [options] COMMAND [args]` using bwrapArity, trying 0, 1, and 2 arguments for unknown options so wrapped commands
// stay visible. '--' terminates option scanning.
func bwrapRuns(l Lexer, args []string, _ reading) []Run {
	var out []Run
	seen := map[int]bool{}
	type state struct {
		at    int
		guess bool
	}
	pending := []state{{0, false}}
	for len(pending) > 0 {
		s := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if seen[s.at] {
			continue
		}
		seen[s.at] = true
		l.spend(1)
		switch {
		case s.at >= len(args):
		case args[s.at] == "--":
			if s.at+1 < len(args) {
				out = append(out, Run{At: s.at + 1, End: len(args), Guess: s.guess})
			}
		case !strings.HasPrefix(args[s.at], "--"):
			out = append(out, Run{At: s.at, End: len(args), Guess: s.guess})
		case bwrapTwo[args[s.at]]:
			pending = append(pending, state{s.at + 3, s.guess})
		case bwrapOne[args[s.at]]:
			pending = append(pending, state{s.at + 2, s.guess})
		case bwrapNone[args[s.at]]:
			pending = append(pending, state{s.at + 1, s.guess})
		default:
			pending = append(pending, state{s.at + 1, true}, state{s.at + 2, true}, state{s.at + 3, true})
		}
	}
	return out
}

// find primaries that start a command, which ends at a ; or + word.
var findCommands = strs.Set("-exec", "-execdir", "-ok", "-okdir")

// find tests that match a starting point's name or path against a pattern, mapped to whether they ignore case.
var findTests = map[string]bool{"-name": false, "-iname": true, "-path": false, "-ipath": true, "-wholename": false, "-iwholename": true,
	"-regex": false, "-iregex": true}

// FindPlaceholder replaces '{}' below a starting point that cannot match find's tests, representing nested paths without triggering
// rules aimed at top-level roots like '/' or '/etc'.
const FindPlaceholder = "found-by-find"

// findRuns parses `find [-H -L -P -D opts -Olevel] [starting-point...] [expression]`: -exec/-execdir/-ok/-okdir run commands up to ';' or
// '+' substituting '{}' with the starting point when prior tests can match it (no -mindepth >= 1 and no failing name/path/regex test), or
// a child path otherwise. -delete is modeled as `rm -rf` on the matched path.
func findRuns(_ Lexer, args []string, _ reading) []Run {
	// find's own options come first: -H, -L and -P, -D with a value, and -O with an attached level.
	at := 0
	for at < len(args) {
		word := args[at]
		if word == "-H" || word == "-L" || word == "-P" || strings.HasPrefix(word, "-O") && len(word) > 2 {
			at++
			continue
		}
		if word == "-D" {
			at += 2
			continue
		}
		if word == "--" {
			at++
		}
		break
	}
	at = min(at, len(args))
	var roots []string
	for at < len(args) && args[at] != "" && strings.IndexByte("-(!,", args[at][0]) < 0 {
		roots = append(roots, args[at])
		at++
	}
	if len(roots) == 0 {
		roots = []string{"."}
	}
	deep := false
	for i := at; i+1 < len(args); i++ {
		if args[i] == "-mindepth" {
			if n, err := strconv.Atoi(args[i+1]); err != nil || n >= 1 {
				deep = true
			}
		}
	}
	// Active name, path, and regex predicates in the current conjunction.
	var tests [][2]string
	negated := false
	fill := func(root string) (string, bool) {
		if deep || slices.ContainsFunc(tests, func(t [2]string) bool { return !findMatches(t[0], t[1], root) }) {
			return strings.TrimRight(root, "/") + "/" + FindPlaceholder, false
		}
		return root, true
	}
	var out []Run
	for i := at; i < len(args); i++ {
		word := args[i]
		switch {
		case word == "-o" || word == "-or" || word == "," || word == "(" || word == ")":
			tests, negated = nil, false
		case word == "!" || word == "-not":
			negated = true
		case findTest(word):
			if i+1 < len(args) {
				if !negated {
					tests = append(tests, [2]string{word, args[i+1]})
				}
				i++
			}
			negated = false
		case findCommands[word]:
			end := i + 1
			for end < len(args) && args[end] != ";" && args[end] != "+" {
				end++
			}
			if i+1 < end {
				for _, root := range roots {
					filled, _ := fill(root)
					out = append(out, Run{At: i + 1, End: end, Fill: filled})
				}
			}
			i, negated = end, false
		case word == "-delete":
			for _, root := range roots {
				filled, _ := fill(root)
				out = append(out, Run{Code: "rm -rf -- " + Join(filled), Shell: true})
			}
			negated = false
		default:
			negated = false
		}
	}
	return out
}

// findTest reports whether word is a find test matching a name, path or regex.
func findTest(word string) bool {
	_, ok := findTests[word]
	return ok
}

// findMatches reports whether the starting point root can pass find test (-name, -path, -regex and their case-folded forms) with
// pattern. A pattern the reader cannot evaluate counts as a match.
func findMatches(test, pattern, root string) bool {
	fold := findTests[test]
	subject := root
	if test == "-name" || test == "-iname" {
		subject = path.Base(strings.TrimRight(root, "/"))
		if strings.Trim(root, "/") == "" {
			subject = "/"
		}
	}
	if fold {
		subject, pattern = strings.ToLower(subject), strings.ToLower(pattern)
	}
	if test == "-regex" || test == "-iregex" {
		re, err := regexp.Compile(`\A(?:` + pattern + `)\z`)
		return err != nil || re.MatchString(subject)
	}
	matched, err := path.Match(pattern, subject)
	return err != nil || matched
}

// GNU parallel separators between the command and its arguments.
var parallelSeparators = strs.Set(":::", "::::", ":::+", "::::+")

// parallelRuns parses GNU parallel (quoting each argument after ':::' onto the command words, or running each argument directly when no
// command words precede ':::') and moreutils parallel (splitting command and arguments at '--'). File ('::::') and stdin inputs are unknown,
// so only the command words are inspected.
func parallelRuns(_ Lexer, args []string, r reading) []Run {
	at := r.rest
	sep := slices.IndexFunc(args[at:], func(word string) bool { return parallelSeparators[word] })
	if sep < 0 {
		if r.rest > 0 && args[r.rest-1] == "--" {
			return parallelArgs(nil, args[r.rest:], true)
		}
		if dash := slices.Index(args[at:], "--"); dash >= 0 {
			return parallelArgs(args[at:at+dash], args[at+dash+1:], true)
		}
		if at < len(args) {
			return []Run{{Code: strings.Join(args[at:], " "), Shell: true}}
		}
		return nil
	}
	return parallelArgs(args[at:at+sep], args[at+sep+1:], false)
}

// parallelArgs returns one shell run per argument value: the command words with the value appended, or the value alone.
func parallelArgs(command, values []string, guess bool) []Run {
	var out []Run
	joined := strings.Join(command, " ")
	for _, value := range values {
		if parallelSeparators[value] {
			continue
		}
		code := value
		if len(command) > 0 {
			code = joined + " " + Join(value)
		}
		out = append(out, Run{Code: code, Shell: true, Guess: guess})
	}
	if len(out) == 0 && len(command) > 0 {
		out = append(out, Run{Code: joined, Shell: true, Guess: guess})
	}
	return out
}

// tmux commands that run a shell command, by full name and alias, with their option letters as a getopt string.
var tmuxCommands = map[string]string{
	"new-session": "AdDEPXc:e:f:F:n:s:t:x:y:", "new-window": "abdkPSc:e:F:n:t:", "split-window": "bdfhIvPZc:e:l:p:t:F:",
	"respawn-pane": "kc:e:t:", "respawn-window": "kc:e:t:", "run-shell": "bCc:d:t:", "display-popup": "BCEkNb:c:d:e:h:s:S:t:T:w:x:y:",
	"pipe-pane": "IOot:", "if-shell": "bFt:", "send-keys": "FHKlMRXN:c:t:",
}

// tmux command aliases.
var tmuxAliases = map[string]string{"new": "new-session", "neww": "new-window", "splitw": "split-window", "respawnp": "respawn-pane",
	"respawnw": "respawn-window", "run": "run-shell", "popup": "display-popup", "pipep": "pipe-pane", "if": "if-shell", "send": "send-keys"}

// tmux subcommands that do not execute shell commands, tracked so shared prefixes stay ambiguous as in tmux.
var tmuxOthers = []string{"attach-session", "bind-key", "break-pane", "capture-pane", "choose-buffer", "choose-client", "choose-tree",
	"clear-history", "clock-mode", "command-prompt", "confirm-before", "copy-mode", "customize-mode", "delete-buffer", "detach-client",
	"display-menu", "display-message", "display-panes", "find-window", "has-session", "join-pane", "kill-pane", "kill-server",
	"kill-session", "kill-window", "last-pane", "last-window", "link-window", "list-buffers", "list-clients", "list-commands", "list-keys",
	"list-panes", "list-sessions", "list-windows", "load-buffer", "lock-client", "lock-server", "lock-session", "move-pane", "move-window",
	"next-layout", "next-window", "paste-buffer", "previous-layout", "previous-window", "refresh-client", "rename-session",
	"rename-window", "resize-pane", "resize-window", "rotate-window", "save-buffer", "select-layout", "select-pane", "select-window",
	"send-prefix", "server-access", "set-buffer", "set-environment", "set-hook", "set-option", "set-window-option", "show-buffer",
	"show-environment", "show-hooks", "show-messages", "show-options", "show-prompt-history", "show-window-options", "source-file",
	"start-server", "suspend-client", "swap-pane", "swap-window", "switch-client", "unbind-key", "unlink-window", "wait-for"}

// tmuxCommand resolves a tmux subcommand by alias, full name, or unique prefix, returning its option string and whether it executes shell commands.
func tmuxCommand(name string) (string, string, bool) {
	if full, ok := tmuxAliases[name]; ok {
		name = full
	}
	if spec, ok := tmuxCommands[name]; ok {
		return name, spec, true
	}
	hit := ""
	for full := range tmuxCommands {
		if strings.HasPrefix(full, name) {
			if hit != "" {
				return "", "", false
			}
			hit = full
		}
	}
	if hit == "" || slices.ContainsFunc(tmuxOthers, func(other string) bool { return strings.HasPrefix(other, name) }) {
		return "", "", false
	}
	return hit, tmuxCommands[hit], true
}

// tmuxRuns parses tmux invocations: -c passes a string to the default shell, and ';' separates subcommands that execute trailing words in
// a shell. For if-shell, the first operand is the shell command and subsequent operands are nested tmux commands.
func tmuxRuns(l Lexer, args []string, r reading) []Run {
	var out []Run
	for _, code := range r.values("-c") {
		out = append(out, Run{Code: code, Shell: true})
	}
	return append(out, tmuxCommandRuns(l, args[r.rest:], 0, map[string]bool{})...)
}

// Maximum if-shell nesting read in one tmux command line.
const maxTmuxNesting = 4

// tmuxCommandRuns extracts shell commands from a tmux command sequence, deduplicating nested if-shell strings across readings.
// Strings nested beyond maxTmuxNesting are emitted directly as raw shell runs so approval floors still inspect them.
func tmuxCommandRuns(l Lexer, words []string, depth int, seen map[string]bool) []Run {
	var out []Run
	var nested []string
	for len(words) > 0 {
		end := slices.Index(words, ";")
		if end < 0 {
			end = len(words)
		}
		command := words[:end]
		words = words[min(end+1, len(words)):]
		if len(command) == 0 {
			continue
		}
		name, spec, ok := tmuxCommand(command[0])
		if !ok {
			continue
		}
		w := wrapper{short: "+" + spec}
		for _, r := range w.readings(l, command[1:]) {
			operands := command[1+r.rest:]
			if len(operands) == 0 {
				continue
			}
			switch name {
			case "if-shell":
				out = append(out, Run{Code: operands[0], Shell: true, Guess: r.guess})
				for _, text := range operands[1:] {
					if !seen[text] {
						seen[text] = true
						nested = append(nested, text)
					}
				}
			case "send-keys":
				// Keys typed into a pane run as a command in the shell there.
				out = append(out, Run{Code: strings.Join(operands, " "), Shell: true, Guess: true})
			default:
				out = append(out, Run{Code: strings.Join(operands, " "), Shell: true, Guess: r.guess})
			}
		}
	}
	for _, text := range nested {
		if depth >= maxTmuxNesting {
			out = append(out, Run{Code: text, Shell: true, Guess: true})
			continue
		}
		if nestedWords, err := SplitPunct(text, "", false); err == nil {
			out = append(out, tmuxCommandRuns(l, nestedWords, depth+1, seen)...)
		}
	}
	return out
}

// ssh -o options that execute commands: RemoteCommand runs remotely, while ProxyCommand, LocalCommand, and KnownHostsCommand run locally.
var sshCommandOptions = map[string]bool{"remotecommand": true, "proxycommand": false, "localcommand": false, "knownhostscommand": false}

// sshSettings extracts command runs from -o options in an ssh, scp, or sftp invocation.
func sshSettings(values []string) []Run {
	var out []Run
	for _, value := range values {
		key, command, ok := strings.Cut(value, "=")
		if !ok {
			key, command, ok = strings.Cut(strings.TrimSpace(value), " ")
		}
		command = strings.TrimSpace(command)
		if remote, known := sshCommandOptions[strings.ToLower(strings.TrimSpace(key))]; ok && known && command != "" &&
			!strings.EqualFold(command, "none") {
			out = append(out, Run{Code: command, Shell: true, Remote: remote})
		}
	}
	return out
}

// sshRuns parses `ssh [options] destination [options] [command [argument...]]`, joining remote command words for the remote shell.
// -o RemoteCommand also runs remotely, while -o ProxyCommand, LocalCommand, and KnownHostsCommand run locally. Candidate command starts
// after destination are evaluated once per position.
func sshRuns(l Lexer, args []string, r reading) []Run {
	out := sshSettings(r.values("-o"))
	if r.rest >= len(args) {
		return out
	}
	host := args[r.rest]
	for i := range out {
		if out[i].Remote {
			out[i].Host = host
		}
	}
	rest := args[r.rest+1:]
	again := sshOptions.readings(l, rest)
	if r.rest > 0 && args[r.rest-1] == "--" {
		again = []reading{{}}
	}
	joined := map[int]bool{}
	for _, more := range again {
		if sshOptions.queried(more) {
			continue
		}
		for _, run := range sshSettings(more.values("-o")) {
			if run.Remote {
				run.Host = host
			}
			out = append(out, run)
		}
		// -N opens the connection (so a proxy command runs) without running a remote command.
		if more.rest < len(rest) && !r.has("-N") && !more.has("-N") && !joined[more.rest] {
			joined[more.rest] = true
			l.spend(len(rest) - more.rest)
			out = append(out, Run{Code: strings.Join(rest[more.rest:], " "), Shell: true, Remote: true, Host: host, Guess: more.guess})
		}
	}
	return out
}

// copyRuns reads scp and sftp: -S PROGRAM runs a program in place of ssh on this machine, and -o carries the ssh settings that run a
// command.
func copyRuns(_ Lexer, args []string, _ reading) []Run {
	var out []Run
	var settings []string
	for i := 0; i < len(args); i++ {
		word := args[i]
		if word == "--" || !strings.HasPrefix(word, "-") || len(word) < 2 {
			continue
		}
		for k := 1; k < len(word); k++ {
			if strings.IndexByte("cDFiJlPoSXRsbB", word[k]) < 0 {
				continue
			}
			value := word[k+1:]
			if value == "" && i+1 < len(args) {
				value = args[i+1]
				i++
			}
			switch word[k] {
			case 'S':
				out = append(out, Run{Code: value, Shell: true})
			case 'o':
				settings = append(settings, value)
			}
			break
		}
	}
	return append(out, sshSettings(settings)...)
}

// docker global options, and the options of exec and run, each as a pflag table: short letters as a getopt string and long names.
var (
	dockerGlobal = wrapper{short: "+c:DH:l:v", long: longs("config:", "context:", "debug", "host:", "log-level:", "tls", "tlscacert:",
		"tlscert:", "tlskey:", "tlsverify", "version", "help"), exact: true}
	dockerExec = wrapper{short: "+de:itu:w:", long: longs("detach", "detach-keys:", "env:", "env-file:", "interactive", "privileged",
		"tty", "user:", "workdir:"), exact: true}
	dockerRun = wrapper{short: "+a:c:de:h:il:m:p:Ptu:v:w:", long: longs("add-host:", "annotation:", "attach:", "blkio-weight:",
		"blkio-weight-device:", "cap-add:", "cap-drop:", "cgroup-parent:", "cgroupns:", "cidfile:", "cpu-period:", "cpu-quota:",
		"cpu-rt-period:", "cpu-rt-runtime:", "cpu-shares:", "cpus:", "cpuset-cpus:", "cpuset-mems:", "detach", "detach-keys:", "device:",
		"device-cgroup-rule:", "device-read-bps:", "device-read-iops:", "device-write-bps:", "device-write-iops:", "disable-content-trust",
		"dns:", "dns-option:", "dns-search:", "domainname:", "entrypoint:", "env:", "env-file:", "expose:", "gpus:", "group-add:",
		"health-cmd:", "health-interval:", "health-retries:", "health-start-interval:", "health-start-period:", "health-timeout:", "help",
		"hostname:", "init", "interactive", "ip:", "ip6:", "ipc:", "isolation:", "kernel-memory:", "label:", "label-file:", "link:",
		"link-local-ip:", "log-driver:", "log-opt:", "mac-address:", "memory:", "memory-reservation:", "memory-swap:", "memory-swappiness:",
		"mount:", "name:", "network:", "network-alias:", "no-healthcheck", "oom-kill-disable", "oom-score-adj:", "pid:", "pids-limit:",
		"platform:", "privileged", "publish:", "publish-all", "pull:", "quiet", "read-only", "restart:", "rm", "runtime:", "security-opt:",
		"shm-size:", "sig-proxy", "stop-signal:", "stop-timeout:", "storage-opt:", "sysctl:", "tmpfs:", "tty", "ulimit:", "user:",
		"userns:", "uts:", "volume:", "volume-driver:", "volumes-from:", "workdir:", "pod:", "replace", "systemd:", "arch:", "os:",
		"userns-remap:", "uidmap:", "gidmap:", "subuidname:", "subgidname:", "authfile:", "creds:", "decryption-key:", "tls-verify"), exact: true}
	// Global docker compose options combined with exec and run options.
	composeGlobal = wrapper{short: "+f:p:", long: longs("file:", "project-name:", "profile:", "env-file:", "project-directory:", "ansi:",
		"progress:", "parallel:", "compatibility", "dry-run", "all-resources", "verbose", "version", "help"), exact: true}
	composeExec = wrapper{short: "+de:Tu:w:", long: longs("detach", "env:", "index:", "no-TTY", "privileged", "user:", "workdir:",
		"dry-run"), exact: true}
	composeRun = wrapper{short: "+de:il:p:Tu:v:w:", long: longs("build", "cap-add:", "cap-drop:", "detach", "entrypoint:", "env:",
		"env-from-file:", "interactive", "label:", "name:", "no-TTY", "no-deps", "publish:", "pull:", "quiet", "quiet-pull",
		"remove-orphans", "rm", "service-ports", "use-aliases", "user:", "volume:", "workdir:", "dry-run"), exact: true}
)

// readsThrough applies each reading of w to args and calls next with the words after its options, collecting the runs, each marked as a
// guess when the reading was.
func readsThrough(l Lexer, w wrapper, args []string, next func(rest []string, r reading) []Run) []Run {
	var out []Run
	for _, r := range w.readings(l, args) {
		if w.queried(r) {
			continue
		}
		for _, run := range next(args[r.rest:], r) {
			run.Guess = run.Guess || r.guess
			if !run.Shell {
				run.At, run.End = run.At+r.rest, run.End+r.rest
			}
			out = append(out, run)
		}
	}
	return out
}

// dockerRuns reads docker, podman and nerdctl: global options, then exec CONTAINER COMMAND..., run IMAGE [COMMAND...] (container exec and
// container run too), and compose. The command runs in the container.
func dockerRuns(l Lexer, args []string, _ reading) []Run {
	return readsThrough(l, dockerGlobal, args, func(rest []string, _ reading) []Run {
		if len(rest) > 0 && rest[0] == "container" {
			rest = rest[1:]
			return shiftRuns(dockerSubcommand(l, rest), 1)
		}
		if len(rest) > 0 && rest[0] == "compose" {
			return shiftRuns(composeRuns(l, rest[1:], reading{}), 1)
		}
		return dockerSubcommand(l, rest)
	})
}

// dockerSubcommand reads a docker exec, run or create after the global options.
func dockerSubcommand(l Lexer, rest []string) []Run {
	if len(rest) == 0 {
		return nil
	}
	var w wrapper
	switch rest[0] {
	case "exec":
		w = dockerExec
	case "run", "create":
		w = dockerRun
	default:
		return nil
	}
	return shiftRuns(readsThrough(l, w, rest[1:], containerRuns), 1)
}

// containerRuns parses container exec/run operands (container, image, or service followed by the command or --entrypoint with arguments)
// and attaches host bind mounts from -v/--volume and --mount so guards know which local host directories are exposed.
func containerRuns(operands []string, r reading) []Run {
	mounts := containerMounts(r)
	var out []Run
	if entry, ok := r.value("--entrypoint"); ok && entry != "" {
		code := entry
		if len(operands) > 1 {
			code += " " + Join(operands[1:]...)
		}
		out = append(out, Run{Code: code, Shell: true, Remote: true, Mounts: mounts})
	}
	if len(operands) >= 2 {
		out = append(out, Run{At: 1, End: len(operands), Remote: true, Mounts: mounts})
	}
	// An image run without an explicit command executes the image's default entrypoint, so retain its mounts on a wordless run for mount checks.
	if len(out) == 0 && len(operands) == 1 && len(mounts) > 0 {
		out = append(out, Run{At: 1, End: 1, Remote: true, Mounts: mounts})
	}
	return out
}

// containerMounts parses host bind mounts from -v/--volume SOURCE:TARGET[:MODE] (including Windows drive paths like C:\Users\...:/s) and
// --mount source/target fields, tracking read-only status and skipping named container volumes.
func containerMounts(r reading) []Mount {
	var out []Mount
	for _, value := range r.values("-v", "--volume") {
		if from, to, mode, ok := splitVolumeSpec(value); ok && hostSource(from) {
			out = append(out, Mount{From: from, To: to, ReadOnly: slices.Contains(strings.Split(mode, ","), "ro")})
		}
	}
	for _, value := range r.values("--mount") {
		var from, to string
		volume, readOnly := false, false
		for _, field := range strings.Split(value, ",") {
			key, v, set := strings.Cut(field, "=")
			switch key {
			case "type":
				volume = v == "volume" || v == "tmpfs"
			case "source", "src":
				from = v
			case "target", "dst", "destination":
				to = v
			case "readonly", "ro":
				readOnly = !set || v == "true" || v == "1"
			}
		}
		if !volume && hostSource(from) && to != "" {
			out = append(out, Mount{From: from, To: to, ReadOnly: readOnly})
		}
	}
	return out
}

// hasDrivePrefix reports whether s starts with a Windows drive prefix such as C:\ or C:/.
func hasDrivePrefix(s string) bool {
	return len(s) >= 3 && (s[0] >= 'A' && s[0] <= 'Z' || s[0] >= 'a' && s[0] <= 'z') && s[1] == ':' && (s[2] == '\\' || s[2] == '/')
}

// splitVolumeSpec splits a Docker/Podman -v SOURCE:TARGET[:MODE] argument without splitting at a Windows drive colon (C:\...).
func splitVolumeSpec(value string) (from, to, mode string, ok bool) {
	start := 0
	if hasDrivePrefix(value) {
		start = 2
	}
	sep := strings.IndexByte(value[start:], ':')
	if sep < 0 {
		return "", "", "", false
	}
	from = value[:start+sep]
	rest := value[start+sep+1:]
	if from == "" || rest == "" {
		return "", "", "", false
	}
	mStart := 0
	if hasDrivePrefix(rest) {
		mStart = 2
	}
	if mSep := strings.IndexByte(rest[mStart:], ':'); mSep >= 0 {
		to, mode = rest[:mStart+mSep], rest[mStart+mSep+1:]
	} else {
		to = rest
	}
	return from, to, mode, to != ""
}

// hostSource reports whether a container mount source refers to a host path (POSIX absolute, Windows drive/UNC, shell expansion ~/$//`,
// or relative dot path) rather than a named volume.
func hostSource(from string) bool {
	return strings.HasPrefix(from, "/") || strings.HasPrefix(from, "~") || strings.HasPrefix(from, ".") ||
		strings.ContainsAny(from, "$`") || hasDrivePrefix(from) || strings.HasPrefix(from, `\\`)
}

// composeRuns reads docker compose (or docker-compose): global options, then exec SERVICE COMMAND... or run SERVICE [COMMAND...].
func composeRuns(l Lexer, args []string, _ reading) []Run {
	return readsThrough(l, composeGlobal, args, func(rest []string, _ reading) []Run {
		if len(rest) == 0 {
			return nil
		}
		var w wrapper
		switch rest[0] {
		case "exec":
			w = composeExec
		case "run":
			w = composeRun
		default:
			return nil
		}
		return shiftRuns(readsThrough(l, w, rest[1:], containerRuns), 1)
	})
}

// shiftRuns moves argument-vector runs read from args[n:] onto args.
func shiftRuns(runs []Run, n int) []Run {
	for i := range runs {
		if !runs[i].Shell {
			runs[i].At, runs[i].End = runs[i].At+n, runs[i].End+n
		}
	}
	return runs
}

// kubectl subcommands that run a command in a container, after --.
var kubectlCommands = strs.Set("exec", "run", "debug")

// kubectlRuns parses kubectl exec, run, and debug where commands follow '--', plus legacy `kubectl exec POD COMMAND` guessed at every operand after pod.
func kubectlRuns(_ Lexer, args []string, _ reading) []Run {
	dash := slices.Index(args, "--")
	sub := slices.IndexFunc(args, func(word string) bool { return kubectlCommands[word] })
	if sub < 0 || dash >= 0 && dash < sub {
		return nil
	}
	if dash >= 0 {
		if dash+1 < len(args) {
			return []Run{{At: dash + 1, End: len(args), Remote: true}}
		}
		return nil
	}
	if args[sub] != "exec" {
		return nil
	}
	var out []Run
	for at := sub + 2; at < len(args); at++ {
		if !strings.HasPrefix(args[at], "-") {
			out = append(out, Run{At: at, End: len(args), Remote: true, Guess: true})
		}
	}
	return out
}

// wslRuns reads wsl.exe: -e or --exec runs the words after its options as a command, while without it, or after --, the words are a
// command line for the distribution's default shell.
func wslRuns(_ Lexer, args []string, r reading) []Run {
	if r.rest >= len(args) {
		return nil
	}
	if r.has("-e", "--exec") {
		return []Run{{At: r.rest, End: len(args)}}
	}
	return []Run{{Code: strings.Join(args[r.rest:], " "), Shell: true}}
}
