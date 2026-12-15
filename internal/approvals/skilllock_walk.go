package approvals

import (
	"cmp"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

var (
	// Matches `alias name=value` operands.
	aliasDefinition = regexp.MustCompile(`(?s)^([^=/\s]+)=(.*)$`)
	// Builtins that change the shell's working directory or cd symlink behavior.
	movers = strs.Set("cd", "chdir", "pushd", "popd", "dirs", "set")
	// Shell keywords that wrap a following command or delimit compound syntax.
	reserved = strs.Set("!", "{", "}", "if", "then", "elif", "else", "fi", "do", "done", "while", "until", "esac", "coproc")
	// Shell keywords with header words that are not executed as commands.
	headers = strs.Set("for", "select", "case")
	// Builtins that assign variables from NAME=VALUE operands.
	lockDeclarers = strs.Set("export", "readonly", "declare", "typeset", "local")
	// Matches a directory-changing builtin word inside unparsed code text.
	folderWord = regexp.MustCompile(`(?:^|[\s;&|({` + "`" + `])(?:cd|chdir|pushd|popd)(?:$|[\s;&|)}` + "`" + `])`)
)

// simple represents one parsed simple command: unquoted argv, raw words, output redirections, lazy stdin/stdout readers, and any upstream
// pipeline producer command words.
type simple struct {
	argv      []string
	raw       []string
	redirects []shell.Word
	stdin     func() shell.Input
	stdout    func() shell.Input
	// Command words from the upstream command before `|`, or nil.
	producer []string
}

// written returns the target file path for an output or read-write redirection word, or "" for descriptor duplications, /dev/null,
// and process substitutions.
func written(word shell.Word) string {
	op := strings.TrimLeft(word.Op, "0123456789")
	switch {
	case word.Op == "" || word.Value == "" || word.Value == "/dev/null" || processSubstitution(word.Value):
		return ""
	case op == ">&" && (strings.Trim(word.Value, "0123456789") == "" || word.Value == "-"):
		return ""
	case strings.Contains(op, ">") || op == "<>":
		return word.Value
	}
	return ""
}

// processSubstitution reports whether word is a `<(...)` or `>(...)` process substitution.
func processSubstitution(word string) bool {
	return (strings.HasPrefix(word, "<(") || strings.HasPrefix(word, ">(")) && strings.HasSuffix(word, ")")
}

// stdoutRedirect reports whether word redirects stdout (fd 1) to its target, either truncating (`>`, `>|`, `1>`) or appending (`>>`, `1>>`).
func stdoutRedirect(word shell.Word) (replace, add bool) {
	op := strings.TrimPrefix(word.Op, "1")
	return op == ">" || op == ">|", op == ">>"
}

// separator reads the command separator at offset at (skipping horizontal whitespace and `#` comments) and returns it along with the
// next offset.
func separator(text string, at int) (string, int) {
	for at < len(text) && (text[at] == ' ' || text[at] == '\t' || text[at] == '\r') {
		at++
	}
	if at >= len(text) {
		return "", at
	}
	if shell.CommentAt(text, at) {
		end := strings.IndexByte(text[at:], '\n')
		if end < 0 {
			return "", len(text)
		}
		at += end
	}
	if text[at] == '\n' {
		return "\n", at + 1
	}
	for _, sep := range []string{";;&", ";;", ";&", "&&", "||", "|&", ";", "&", "|", "(", ")"} {
		if strings.HasPrefix(text[at:], sep) {
			return sep, at + len(sep)
		}
	}
	return text[at : at+1], at + 1
}

// heredocs advances past pending here-document bodies starting at offset at and returns bodies with unquoted delimiters
// (where the shell expands substitutions).
func heredocs(text string, at int, pending []shell.Word) (int, []string) {
	var expanded []string
	for _, w := range pending {
		tabs := strings.HasSuffix(w.Op, "-")
		start := at
		body := ""
		for at <= len(text) {
			end := strings.IndexByte(text[at:], '\n')
			line, next := text[at:], len(text)
			if end >= 0 {
				line, next = text[at:at+end], at+end+1
			}
			if check := line; tabs && strings.TrimLeft(check, "\t") == w.Value || check == w.Value {
				body = text[start:at]
				at = next
				break
			}
			if end < 0 {
				body, at = text[start:], len(text)
				break
			}
			at = next
		}
		if !strings.ContainsAny(w.Raw[len(w.Op):], `'"\`) {
			expanded = append(expanded, body)
		}
	}
	return at, expanded
}

// Maximum inner commands expanded through wrapper chains on one simple command.
const maxWrapped = 32

// stripWrappers strips leading variable assignments from argv and expands wrapper commands (env, sudo, xargs, parallel, docker, sed,
// awk, vim, etc.) through shell.Lexer.Runs into the inner commands, typed-stdin runs, and container mounts to check.
func (s *lockScope) stripWrappers(argv []string) []wrapped {
	for len(argv) > 0 && shell.Assigns(argv[0]) {
		argv = argv[1:]
	}
	if len(argv) == 0 {
		return nil
	}
	out := []wrapped{{argv: argv}}
	for k := 0; k < len(out) && k < maxWrapped; k++ {
		current := out[k].argv
		wrapper, rest := filepath.Base(current[0]), current[1:]
		for _, run := range s.lex.Runs(current[0], rest) {
			next := wrapped{}
			switch {
			case run.Remote:
				// Commands inside a container or on a remote host do not run locally, but host bind mounts still expose host folders.
				out[k].mounts = append(out[k].mounts, run.Mounts...)
				continue
			case run.Executes():
				out[k].typed = append(out[k].typed, run)
				continue
			case run.Unknown != "":
				if !s.inFile {
					s.lex.Unread(run.Unknown)
				}
				continue
			case run.Feed == shell.FeedMakefile:
				next.argv = []string{"make", "-f", "/dev/stdin"}
			case wrapper == "parallel" || wrapper == "sem":
				// Without ::: or ::::, GNU parallel appends stdin items to its command words.
				words, err := shell.SplitPunct(run.Code, "", false)
				if !run.Shell || err != nil || slices.ContainsFunc(rest, func(word string) bool { return strings.HasPrefix(word, ":::") }) {
					next.argv = []string{"sh", "-c", run.Code}
					break
				}
				next.argv, next.args = words, words
				next.feed = &shell.Run{End: len(words), Feed: shell.FeedItems}
			case run.Shell:
				next.argv = []string{"sh", "-c", run.Code}
			default:
				next.argv = run.Argv(rest)
				if run.Feed == shell.FeedItems || wrapper == "xargs" {
					feed := run
					next.feed, next.args = &feed, rest
					next.from = xargsFile(rest)
				}
			}
			if len(next.argv) > 0 && !slices.ContainsFunc(out, func(o wrapped) bool { return slices.Equal(o.argv, next.argv) }) {
				out = append(out, next)
			}
		}
	}
	return out
}

// wrapped describes one command reached directly or through wrappers, along with any stdin item feeder (xargs/parallel), typed-stdin
// executor (sed e, awk system($0), vim/ex), or container bind mounts.
type wrapped struct {
	argv   []string
	feed   *shell.Run
	args   []string
	from   string
	typed  []shell.Run
	mounts []shell.Mount
}

// lockMount returns the refusal for a container command given a writable bind mount for from.
func lockMount(from string, known bool) string {
	what := "a folder containing locked skills or their records (" + from + ")"
	if !known {
		what = "a folder icebath cannot resolve (" + from + ") that may contain locked skills"
	}
	return "This command gives a container a writable mount for " + what + ", and icebath cannot inspect or undo what a container " +
		"writes there. Mount it read-only (:ro), mount only the folders the command needs, or ask the user to unlock the skills first."
}

// mounted refuses any writable container bind mount if its source path cannot be resolved or overlaps a locked skill or skills record.
func (s *lockScope) mounted(mounts []shell.Mount, w *where) string {
	for _, m := range mounts {
		if m.ReadOnly {
			continue
		}
		unresolved := slices.ContainsFunc(s.forms(m.From, w), func(form string) bool {
			return strings.ContainsAny(form, "$`")
		})
		paths, known := s.expand(m.From, w)
		if !known || unresolved || s.referencesOpaque(m.From) {
			if refusal := s.unsure(lockMount(m.From, false)); refusal != "" {
				return refusal
			}
			continue
		}
		if slices.ContainsFunc(paths, func(p string) bool { return s.hitPath(p, anyAbove) != "" }) {
			return lockMount(m.From, true)
		}
	}
	return ""
}

// typed checks stdin executed by run (sed e, awk system($0), vim/ex commands or keys), refusing unseen input while any skill is locked.
func (s *lockScope) typed(run shell.Run, seg *simple, w *where, depth int) string {
	if _, known, fed := s.input(seg, w); !known && !fed {
		if run.Unknown != "" && !s.inFile {
			s.lex.Unread(run.Unknown)
		}
		return ""
	}
	return s.stdinScript(seg, w, func(text string) string {
		if run.Feed != shell.FeedCommands {
			if refusal := s.mentions(text, w); refusal != "" {
				return refusal
			}
		}
		commands, unknown := run.Typed(text)
		if unknown != "" && !s.inFile {
			s.lex.Unread(unknown)
		}
		for _, command := range commands {
			if refusal := s.nested(command, w, depth, nil); refusal != "" {
				return refusal
			}
		}
		return ""
	})
}

// command checks text executed by a child shell starting in w's directory without mutating the caller's directories or variables.
func (s *lockScope) command(text string, w where, depth int) string {
	return s.child(text, w, depth, nil)
}

// child checks text executed by a child shell with optional positional parameters params ($0 first), isolating directory and env changes.
func (s *lockScope) child(text string, w where, depth int, params []string) string {
	saved := s.env
	savedOpaque := s.opaque
	s.env = maps.Clone(s.env)
	s.opaque = maps.Clone(s.opaque)
	defer func() {
		s.env = saved
		s.opaque = savedOpaque
	}()
	if params != nil {
		for name := range s.env {
			if _, err := strconv.Atoi(name); err == nil {
				delete(s.env, name)
			}
		}
		for i, param := range params {
			s.env[strconv.Itoa(i)] = param
		}
	}
	w = w.clone()
	w.stack, w.physical = nil, false
	s.track(&w)
	return s.run(text, &w, depth)
}

// nested checks text run by a child shell up to deepest nesting, falling back to static code inspection past the depth limit.
func (s *lockScope) nested(text string, w *where, depth int, params []string) string {
	if depth < deepest {
		return s.child(text, *w, depth+1, params)
	}
	return s.code(text, w)
}

// fromFile runs check with s.inFile set so unfollowable constructs inside an on-disk script defer to post-command seal verification.
func (s *lockScope) fromFile(check func() string) string {
	saved := s.inFile
	s.inFile = true
	refusal := check()
	s.inFile = saved
	if slices.Contains(unchecked, refusal) {
		return ""
	}
	return refusal
}

// run walks shell command text in w, tracking variables, functions, aliases, directory changes, and subshell boundaries.
func (s *lockScope) run(command string, w *where, depth int) string {
	command, refusal := s.define(shell.ExpandANSIC(shell.JoinContinuations(command)), w, depth)
	if refusal != "" {
		return refusal
	}
	l := shell.New(command)
	saved := s.lex
	s.lex = l
	defer func() { s.lex = saved }()
	if err := l.Run(func() { refusal = s.walk(l, command, w, depth) }); err != nil {
		return s.unsure(lockTooComplex)
	}
	if refusal == "" && l.Incomplete() != "" {
		return s.unsure(lockTooComplex)
	}
	return refusal
}

// walk iterates over simple commands in text using l, checking substitutions, heredocs, subshell scopes, and each command segment.
func (s *lockScope) walk(l shell.Lexer, text string, w *where, depth int) string {
	var scopes []where
	var pending []shell.Word
	var last []string
	cases, pattern, prev := 0, false, ""
	for pos := 0; pos < len(text); {
		words, ok := l.Words(text, pos)
		if !ok {
			return s.unsure(lockTooComplex)
		}
		start, end := pos, pos
		if len(words) > 0 {
			start, end = words[0].Start, words[len(words)-1].End
		}
		sep, next := separator(text, end)
		seg := simple{stdin: func() shell.Input { return l.Input(text, start) }, stdout: func() shell.Input { return l.Output(text, start) }}
		for _, word := range words {
			switch {
			case word.Op == "":
				seg.argv, seg.raw = append(seg.argv, word.Value), append(seg.raw, word.Raw)
			case written(word) != "":
				seg.redirects = append(seg.redirects, word)
			}
		}
		if prev == "|" || prev == "|&" {
			seg.producer = last
		}
		last = seg.argv
		for len(last) > 0 && (reserved[last[0]] || shellAssignment.MatchString(last[0])) {
			last = last[1:]
		}
		for _, word := range words {
			if word.Heredoc() && word.Op != "<<<" && !strings.HasSuffix(word.Op, "<<<") {
				pending = append(pending, word)
			}
			if refusal := s.substitutions(l, word, *w, depth); refusal != "" {
				return refusal
			}
		}
		if cases > 0 && len(seg.argv) > 0 && seg.argv[0] == "esac" {
			cases, pattern = cases-1, false
		}
		head := seg.argv
		for len(head) > 0 && reserved[head[0]] {
			head = head[1:]
		}
		if len(head) > 0 && head[0] == "case" {
			cases, pattern = cases+1, true
		}
		before := w.dirs
		switch {
		case pattern:
			// Case pattern words are not executed; their `(` and `)` delimiters do not open or close subshells.
			if sep == ")" {
				pattern = false
			}
			if sep == ")" || sep == "(" {
				sep = ""
			}
		default:
			if refusal := s.segment(&seg, w, depth); refusal != "" {
				return refusal
			}
			if cases > 0 && (sep == ";;" || sep == ";&" || sep == ";;&") {
				pattern = true
			}
		}
		if uncertain(prev, sep) && !slices.Equal(before, w.dirs) {
			w.dirs = merged(before, w.dirs)
			s.track(w)
		}
		switch {
		case sep == "(":
			scopes = append(scopes, w.clone())
		case sep == ")" && len(scopes) > 0:
			*w, scopes = scopes[len(scopes)-1], scopes[:len(scopes)-1]
			s.track(w)
		case sep == "\n" && len(pending) > 0:
			var bodies []string
			next, bodies = heredocs(text, next, pending)
			pending = nil
			for _, body := range bodies {
				// Quotes inside an unquoted here-document body are literal characters, so substitutions still run after `'`.
				body = strings.NewReplacer("'", " ", `"`, " ").Replace(body)
				if refusal := s.substitutions(l, shell.Word{Raw: body, Value: body}, *w, depth); refusal != "" {
					return refusal
				}
			}
		}
		prev, pos = sep, next
	}
	return ""
}

// substitutions checks command substitutions (`$(...)`, backticks) and process substitutions (`<(...)`, `>(...)`) inside word.
func (s *lockScope) substitutions(l shell.Lexer, word shell.Word, w where, depth int) string {
	var inner []string
	raw := word.Raw
	switch {
	case word.Op == "" && processSubstitution(raw):
		inner = append(inner, raw[2:len(raw)-1])
	case word.Op != "" && processSubstitution(word.Value):
		inner = append(inner, word.Value[2:len(word.Value)-1])
	case strings.Contains(raw, "$(") || strings.Contains(raw, "`"):
		for st := range l.Scan(raw, 0, -1, shell.Options{Unquoted: true, Quoted: true, StopUnclosed: true}) {
			if st.Kind != shell.Subst {
				continue
			}
			if st.J < 0 {
				return s.unsure(lockTooComplex)
			}
			from, to := st.I+2, st.J-1
			if raw[st.I] == '`' {
				from = st.I + 1
			}
			if from < to {
				inner = append(inner, raw[from:to])
			}
		}
	}
	for _, text := range inner {
		refusal := ""
		if depth < deepest {
			refusal = s.command(text, w, depth+1)
		} else {
			refusal = s.code(text, &w)
		}
		if refusal != "" {
			return refusal
		}
	}
	return ""
}

// uncertain reports whether a directory change between separators prev and next might not persist into the following command (pipeline,
// background job, or left side of `||`).
func uncertain(prev, next string) bool {
	return strings.Contains(next, "|") || strings.Contains(strings.ReplaceAll(next, "&&", ""), "&") ||
		strings.Contains(strings.ReplaceAll(prev, "||", ""), "|")
}

// track keeps PWD and OLDPWD synchronized with w when each resolves to a single known directory.
func (s *lockScope) track(w *where) {
	for name, dirs := range map[string][]string{"PWD": w.dirs, "OLDPWD": w.old} {
		if len(dirs) == 1 && dirs[0] != "" {
			s.env[name] = dirs[0]
		} else {
			delete(s.env, name)
		}
	}
}

// define records function definitions in text, checks each function body once at its definition site, and blanks the definition spans so
// the main walk does not execute them prematurely.
func (s *lockScope) define(text string, w *where, depth int) (string, string) {
	fns := shell.Functions(text)
	if len(fns) == 0 {
		return text, ""
	}
	blanked := []byte(text)
	for _, f := range fns {
		from, to, sub, ok := definition(text, f)
		if !ok {
			continue
		}
		if s.funcs == nil {
			s.funcs = map[string]function{}
		}
		s.funcs[f.Name] = function{f.Body, sub}
		if depth < deepest {
			if refusal := s.command(f.Body, *w, depth+1); refusal != "" {
				return text, refusal
			}
		}
		for i := from; i < to; i++ {
			if blanked[i] != '\n' {
				blanked[i] = ' '
			}
		}
	}
	return string(blanked), ""
}

// definition locates the byte span [from, to) of function definition f in text and reports whether its body is a subshell `( ... )`.
func definition(text string, f shell.Function) (from, to int, subshell, ok bool) {
	blank := func(i int, newlines bool) int {
		for i < len(text) && (text[i] == ' ' || text[i] == '\t' || newlines && (text[i] == '\n' || text[i] == '\r')) {
			i++
		}
		return i
	}
	i := f.At
	for i < len(text) && !strings.HasPrefix(text[i:], f.Name) && !strings.HasPrefix(text[i:], "function") {
		i++
	}
	from = i
	if rest, ok := strings.CutPrefix(text[i:], "function"); ok && rest != "" && (rest[0] == ' ' || rest[0] == '\t') {
		i = blank(i+len("function"), false)
	}
	if !strings.HasPrefix(text[i:], f.Name) {
		return 0, 0, false, false
	}
	i = blank(i+len(f.Name), false)
	if i < len(text) && text[i] == '(' {
		if i = blank(i+1, true); i >= len(text) || text[i] != ')' {
			return 0, 0, false, false
		}
		i++
	}
	i = blank(i, true)
	if i >= len(text) || text[i] != '{' && text[i] != '(' {
		return 0, 0, false, false
	}
	end := shell.Closing(text, i)
	if end < 0 {
		return 0, 0, false, false
	}
	return from, end + 1, text[i] == '(', true
}

// segment checks one simple command in w and applies its state effects (variable assignments, directory changes, eval, aliases,
// functions, sourced scripts, and output redirections).
func (s *lockScope) segment(seg *simple, w *where, depth int) string {
	argv, raw := seg.argv, seg.raw
	for len(argv) > 0 && reserved[argv[0]] {
		argv, raw = argv[1:], raw[1:]
	}
	// Expand compound aliases (containing ;, &&, |, >, etc.) inline before evaluating redirections so `alias c='cd /dir && echo x'; c > f`
	// runs the directory change before resolving the redirection target.
	if len(argv) > 0 && !shellAssignment.MatchString(argv[0]) && raw[0] == argv[0] {
		if text, defined := s.aliases[argv[0]]; defined && strings.ContainsAny(text, ";|&<>()\n`") {
			name := argv[0]
			delete(s.aliases, name)
			defer func() { s.aliases[name] = text }()
			var b strings.Builder
			b.WriteString(text)
			for _, arg := range raw[1:] {
				b.WriteByte(' ')
				b.WriteString(arg)
			}
			for _, rd := range seg.redirects {
				b.WriteByte(' ')
				b.WriteString(rd.Raw)
			}
			return s.inline(b.String(), w, depth, false)
		}
	}
	for _, word := range seg.redirects {
		target := written(word)
		if refusal := s.hit(target, w, insideOnly); refusal != "" {
			return refusal
		}
		s.wroteTo(word, target, seg, w)
		if s.isStartupFile(target, w) {
			if text, ok := s.printed(seg, w); ok {
				if refusal := s.nested(text, w, depth, nil); refusal != "" {
					return refusal
				}
			}
		}
	}
	if len(argv) == 0 || headers[argv[0]] {
		return ""
	}
	k := 0
	for k < len(argv) && shellAssignment.MatchString(argv[k]) {
		k++
	}
	if k == len(argv) {
		s.assign(argv, w)
		return ""
	}
	prefix, rest := argv[:k], peeled(argv[k:])
	argv, raw = rest, raw[len(raw)-len(rest):]
	if words, alias, ok := s.spelled(argv, raw, w); ok {
		if alias != "" {
			text := s.aliases[alias]
			delete(s.aliases, alias)
			defer func() { s.aliases[alias] = text }()
		}
		next := *seg
		next.argv = append(slices.Clone(prefix), words...)
		next.raw, next.redirects = slices.Clone(next.argv), nil
		if depth >= deepest {
			return s.code(strings.Join(next.argv, " "), w)
		}
		return s.segment(&next, w, depth+1)
	}
	switch {
	case lockDeclarers[argv[0]]:
		s.assign(argv[1:], w)
		return ""
	case argv[0] == "unset":
		funcsOnly, varsOnly := false, false
		for _, arg := range argv[1:] {
			switch arg {
			case "-f":
				funcsOnly = true
				continue
			case "-v":
				varsOnly = true
				continue
			case "--":
				continue
			}
			if !funcsOnly {
				delete(s.env, arg)
				delete(s.opaque, arg)
				if arg == "OLDPWD" {
					w.old = nil
				}
			}
			if !varsOnly {
				delete(s.funcs, arg)
			}
		}
		return ""
	case argv[0] == "unalias":
		for _, arg := range argv[1:] {
			if arg == "-a" {
				clear(s.aliases)
				break
			}
			if arg != "--" {
				delete(s.aliases, arg)
			}
		}
		return ""
	case movers[argv[0]]:
		// Prefix assignments apply for the duration of the builtin (e.g. CDPATH=x cd y).
		saved := s.env
		savedOpaque := s.opaque
		if len(prefix) > 0 {
			s.env = maps.Clone(s.env)
			s.opaque = maps.Clone(s.opaque)
			s.assign(prefix, w)
		}
		s.move(argv, w)
		s.env = saved
		s.opaque = savedOpaque
		s.track(w)
		return ""
	case argv[0] == "eval":
		return s.inline(strings.Join(argv[1:], " "), w, depth, false)
	case argv[0] == "alias":
		return s.alias(argv[1:], w, depth)
	case argv[0] == "source" || argv[0] == ".":
		return s.sourced(argv[1:], w, depth, seg)
	}
	if f, ok := s.funcs[argv[0]]; ok {
		return s.callFunc(f, argv[1:], w, depth)
	}
	switch {
	case s.dynamic(raw[0]):
		if s.referencesOpaque(raw[0]) && !s.inFile {
			s.lex.Unread("an opaque variable in command position")
		}
		if refusal := s.unknownWord(argv[1:], seg, w, depth); refusal != "" {
			return refusal
		}
	case s.commandGlob(raw[0]) && !s.inFile:
		s.lex.Unread("a glob in command position, which picks the program from the files it matches")
	}
	for _, run := range s.stripWrappers(argv) {
		if refusal := s.mounted(run.mounts, w); refusal != "" {
			return refusal
		}
		if refusal := s.argv(run.argv, w, depth, seg, prefix); refusal != "" {
			return refusal
		}
		for _, reading := range run.typed {
			if refusal := s.typed(reading, seg, w, depth); refusal != "" {
				return refusal
			}
		}
		if run.feed != nil && (len(s.locked) > 0 || s.damaged) {
			if refusal := s.fed(run, seg, w, depth); refusal != "" {
				return refusal
			}
		}
	}
	return ""
}

// spelled expands simple aliases, brace expressions, and known dynamic command words into replacement command words.
func (s *lockScope) spelled(argv, raw []string, w *where) (words []string, alias string, ok bool) {
	if text, defined := s.aliases[argv[0]]; defined && raw[0] == argv[0] {
		if words, err := shell.SplitPunct(text, "", false); err == nil && len(words) > 0 {
			return append(words, argv[1:]...), argv[0], true
		}
	}
	if spread, braced := s.lex.BraceWords(raw[0]); braced && len(spread) > 0 {
		return append(spread, argv[1:]...), "", true
	}
	if !s.dynamic(raw[0]) {
		return nil, "", false
	}
	values := s.forms(argv[0], w)
	if len(values) != 1 || strings.ContainsAny(values[0], "$`") {
		return nil, "", false
	}
	words = []string{values[0]}
	if !strings.ContainsAny(raw[0], `"'`) {
		words = strings.Fields(values[0])
	}
	return append(words, argv[1:]...), "", len(words) > 0 || len(argv) > 1
}

// dynamic reports whether raw contains an unquoted or double-quoted `$` or backtick expansion.
func (s *lockScope) dynamic(raw string) bool {
	if !strings.ContainsAny(raw, "$`") {
		return false
	}
	for st := range s.lex.Scan(raw, 0, -1, shell.Options{Unquoted: true, Quoted: true}) {
		if st.Quote != '\'' && (st.Kind == shell.Subst || st.Kind == shell.Char && (raw[st.I] == '$' || raw[st.I] == '`')) {
			return true
		}
	}
	return false
}

// commandGlob reports whether raw contains an unquoted glob metacharacter in command position (excluding `[` and `[[`).
func (s *lockScope) commandGlob(raw string) bool {
	if raw == "[" || raw == "[[" || !strings.ContainsAny(raw, "*?[") {
		return false
	}
	for st := range s.lex.Scan(raw, 0, -1, shell.Options{Unquoted: true, Quoted: true, Brace: true}) {
		if st.Kind == shell.Char && st.Quote == 0 && strings.IndexByte("*?[", raw[st.I]) >= 0 {
			return true
		}
	}
	return false
}

// unknownWord checks arguments following a dynamic command word both as shell `-c` invocations and as wrapped commands.
func (s *lockScope) unknownWord(args []string, seg *simple, w *where, depth int) string {
	for _, call := range s.lex.Calls("sh", args) {
		if call.Command && call.Has {
			if refusal := s.nested(call.Code, w, depth, args[min(call.Operand+1, len(args)):]); refusal != "" {
				return refusal
			}
		}
	}
	if len(args) == 0 {
		return ""
	}
	for _, run := range s.stripWrappers(args) {
		if refusal := s.mounted(run.mounts, w); refusal != "" {
			return refusal
		}
		if refusal := s.argv(run.argv, w, depth, seg, nil); refusal != "" {
			return refusal
		}
		for _, reading := range run.typed {
			if refusal := s.typed(reading, seg, w, depth); refusal != "" {
				return refusal
			}
		}
	}
	return ""
}

// wroteTo records files written by an output redirection and captures known stdout text when replacing or appending to known content.
func (s *lockScope) wroteTo(word shell.Word, target string, seg *simple, w *where) {
	paths, known := s.expand(target, w)
	if !known {
		return
	}
	replace, add := stdoutRedirect(word)
	text, ok := "", false
	if replace || add {
		text, ok = s.printed(seg, w)
	}
	for _, p := range paths {
		before, had := s.texts[s.landing(p)]
		switch {
		case replace:
			s.noted(p, text, ok)
		case add && ok && had:
			s.noted(p, before+text, true)
		default:
			s.noted(p, "", false)
		}
	}
}

// printed returns the statically known stdout of seg (literal output or concatenated files from `cat`).
func (s *lockScope) printed(seg *simple, w *where) (string, bool) {
	if seg.stdout != nil {
		if out := seg.stdout(); out.Known {
			return out.Text, true
		}
	}
	argv := seg.argv
	for len(argv) > 0 && (reserved[argv[0]] || shellAssignment.MatchString(argv[0])) {
		argv = argv[1:]
	}
	files := operands(argv[min(1, len(argv)):])
	if len(argv) == 0 || verbOf(argv[0]) != "cat" || len(files) == 0 {
		return "", false
	}
	var b strings.Builder
	for _, file := range files {
		part, ok := s.script(file, w)
		if !ok {
			return "", false
		}
		b.WriteString(part)
	}
	return b.String(), true
}

// inline walks text running in the current shell (eval, function body, sourced script, or expanded compound alias), preserving directory
// changes unless subshell is true.
func (s *lockScope) inline(text string, w *where, depth int, subshell bool) string {
	switch {
	case depth >= deepest:
		if folderWord.MatchString(text) && !subshell {
			w.dirs = merged(w.dirs, []string{""})
		}
		return s.code(text, w)
	case subshell:
		return s.command(text, *w, depth+1)
	}
	return s.run(text, w, depth+1)
}

// callFunc invokes shell function f with positional arguments args, binding $1..$N and expanding $@/$*/$# while preserving non-positional
// variable changes when f is not a subshell function.
func (s *lockScope) callFunc(f function, args []string, w *where, depth int) string {
	resolved := make([]string, len(args))
	for i, arg := range args {
		if forms := s.forms(arg, w); len(forms) == 1 {
			resolved[i] = forms[0]
		} else {
			resolved[i] = arg
		}
	}
	// Save and restore only positional keys ("1", "2", ...) so variable assignments inside a non-subshell function persist.
	savedPos := map[string]string{}
	for name, val := range s.env {
		if n, err := strconv.Atoi(name); err == nil && n > 0 {
			savedPos[name] = val
			delete(s.env, name)
		}
	}
	for i, val := range resolved {
		s.env[strconv.Itoa(i+1)] = val
	}
	defer func() {
		for name := range s.env {
			if n, err := strconv.Atoi(name); err == nil && n > 0 {
				delete(s.env, name)
			}
		}
		maps.Copy(s.env, savedPos)
	}()
	return s.inline(expandPositional(f.body, resolved), w, depth, f.subshell)
}

// expandPositional expands $@, $*, and $# (and braced forms) outside single quotes in a shell function body.
func expandPositional(body string, args []string) string {
	if !strings.ContainsRune(body, '$') {
		return body
	}
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = strs.Quote(a)
	}
	quotedAll := strings.Join(quoted, " ")
	joinedAll := strings.Join(args, " ")
	count := strconv.Itoa(len(args))

	var b strings.Builder
	b.Grow(len(body))
	var quote byte
	for i := 0; i < len(body); {
		c := body[i]
		if quote == '\'' {
			b.WriteByte(c)
			if c == '\'' {
				quote = 0
			}
			i++
			continue
		}
		if c == '\\' && i+1 < len(body) {
			b.WriteString(body[i : i+2])
			i += 2
			continue
		}
		if quote == 0 && c == '"' {
			// Replace standalone "$@" or "${@}" directly with separately quoted arguments.
			switch {
			case strings.HasPrefix(body[i:], `"$@"`):
				b.WriteString(quotedAll)
				i += 4
				continue
			case strings.HasPrefix(body[i:], `"${@}"`):
				b.WriteString(quotedAll)
				i += 6
				continue
			}
			quote = '"'
			b.WriteByte(c)
			i++
			continue
		}
		if quote == '"' && c == '"' {
			quote = 0
			b.WriteByte(c)
			i++
			continue
		}
		if quote == 0 && c == '\'' {
			quote = '\''
			b.WriteByte(c)
			i++
			continue
		}
		if c == '$' {
			rest := body[i+1:]
			switch {
			case strings.HasPrefix(rest, "@") || strings.HasPrefix(rest, "*"):
				if quote == '"' {
					b.WriteString(joinedAll)
				} else {
					b.WriteString(quotedAll)
				}
				i += 2
				continue
			case strings.HasPrefix(rest, "{@}") || strings.HasPrefix(rest, "{*}"):
				if quote == '"' {
					b.WriteString(joinedAll)
				} else {
					b.WriteString(quotedAll)
				}
				i += 4
				continue
			case strings.HasPrefix(rest, "#"):
				b.WriteString(count)
				i += 2
				continue
			case strings.HasPrefix(rest, "{#}"):
				b.WriteString(count)
				i += 4
				continue
			}
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

// peeled strips leading `command` and `builtin` prefixes when they invoke a tracked shell builtin (ignoring `command -v`/`-V`).
func peeled(argv []string) []string {
	out := argv
	for len(out) > 1 && (out[0] == "command" || out[0] == "builtin") {
		out = out[1:]
		for len(out) > 1 && strings.HasPrefix(out[0], "-") && out[0] != "-" {
			if strings.ContainsAny(out[0], "vV") {
				return argv
			}
			out = out[1:]
		}
	}
	if movers[out[0]] || lockDeclarers[out[0]] || slices.Contains([]string{"eval", "unset", "unalias", "source", ".", "alias"}, out[0]) {
		return out
	}
	return argv
}

// alias records `alias name=text` definitions and checks each alias body at its definition site.
func (s *lockScope) alias(args []string, w *where, depth int) string {
	for _, arg := range args {
		m := aliasDefinition.FindStringSubmatch(arg)
		if m == nil {
			continue
		}
		if s.aliases == nil {
			s.aliases = map[string]string{}
		}
		s.aliases[m[1]] = m[2]
		if depth < deepest {
			if refusal := s.command(m[2], *w, depth+1); refusal != "" {
				return refusal
			}
		}
	}
	return ""
}

// recorded captures statically known content written by `tee` so subsequent script reads see the written content.
func (s *lockScope) recorded(verb string, args []string, w *where, seg *simple) {
	if verb != "tee" {
		return
	}
	text, known, _ := s.input(seg, w)
	appends := slices.ContainsFunc(args, func(arg string) bool { return flagged(arg, 'a', "", "append", 2) })
	for _, word := range operands(args) {
		if paths, ok := s.expand(word, w); ok {
			for _, p := range paths {
				s.noted(p, text, known && !appends)
			}
		}
	}
}

// argv runs every skill-lock check on one simple command and records command-created symlinks (`ln -s`) and `tee` outputs.
func (s *lockScope) argv(argv []string, w *where, depth int, seg *simple, assignments []string) string {
	verb, args := verbOf(argv[0]), argv[1:]
	if !readOnly(verb, args) {
		for _, word := range assignments {
			if name, value, ok := strings.Cut(word, "="); ok && (name == "BASH_ENV" || name == "ENV") {
				if refusal := s.checkStartup(s.expandVars(value), w, depth); refusal != "" {
					return refusal
				}
			}
		}
	}
	for _, refusal := range []func() string{
		func() string { return s.cli(verb, args) },
		func() string { return s.assigned(verb, args, assignments, w) },
		func() string { return s.fileVerbs(verb, args, w) },
		func() string { return s.editor(verb, args, w) },
		func() string { return s.inplace(verb, args, w) },
		func() string { return s.find(verb, args, w, depth) },
		func() string { return s.git(verb, args, w, assignments) },
		func() string { return s.extract(verb, args, w, seg) },
		func() string { return s.interpreter(verb, args, w, depth, seg, assignments) },
		func() string { return s.executable(argv[0], args, w, depth) },
		func() string { return s.writes(verb, args, w) },
	} {
		if text := refusal(); text != "" {
			return text
		}
	}
	if verb == "ln" && slices.ContainsFunc(args, func(arg string) bool { return flagged(arg, 's', "St", "symbolic", 2) }) {
		s.made(args, w)
	}
	s.recorded(verb, args, w, seg)
	return ""
}

// assign records NAME=VALUE assignments in s.env (propagating opacity when assigned from an opaque variable) and updates OLDPWD.
func (s *lockScope) assign(words []string, w *where) {
	for _, word := range words {
		m := shellAssignment.FindStringSubmatch(word)
		if m == nil {
			continue
		}
		if s.referencesOpaque(m[2]) {
			if s.opaque == nil {
				s.opaque = map[string]bool{}
			}
			s.opaque[m[1]] = true
			delete(s.env, m[1])
			continue
		}
		delete(s.opaque, m[1])
		value := s.expandVars(m[2])
		if values := s.substituted(value, w); len(values) == 1 {
			value = values[0]
		} else {
			value = "$" + m[1]
		}
		s.env[m[1]] = value
		if m[1] != "OLDPWD" {
			continue
		}
		w.old = nil
		if value != "" {
			for _, dir := range w.dirs {
				w.old = merged(w.old, []string{s.cleanPath(s.joinPath(dir, value))})
			}
		}
	}
}

// move applies cd, chdir, pushd, popd, dirs -c, and set -P/+P/-o physical to w.
func (s *lockScope) move(argv []string, w *where) {
	args := argv[1:]
	switch argv[0] {
	case "cd", "chdir":
		s.cd(args, w)
	case "pushd":
		s.pushd(args, w)
	case "popd":
		s.popd(args, w)
	case "dirs":
		if slices.ContainsFunc(args, func(arg string) bool { return flagged(arg, 'c', "", "", 0) }) {
			w.stack = nil
		}
	case "set":
		for i, arg := range args {
			if arg == "--" || len(arg) < 2 || arg[0] != '-' && arg[0] != '+' {
				return
			}
			switch on := arg[0] == '-'; {
			case arg[1:] == "o":
				if i+1 < len(args) && args[i+1] == "physical" {
					w.physical = on
				}
			case strings.ContainsRune(arg[1:], 'P'):
				w.physical = on
			}
		}
	}
}

// enter updates w.dirs to dirs and saves the previous directories in w.old for `cd -`.
func (s *lockScope) enter(w *where, dirs []string) {
	w.old, w.dirs = w.dirs, dirs
}

// cd updates w for a `cd` or `chdir` builtin call.
func (s *lockScope) cd(args []string, w *where) {
	physical, ops := w.physical, args
	for len(ops) > 0 && len(ops[0]) > 1 && ops[0][0] == '-' {
		if ops[0] == "--" {
			ops = ops[1:]
			break
		}
		for _, c := range ops[0][1:] {
			switch c {
			case 'P':
				physical = true
			case 'L':
				physical = false
			}
		}
		ops = ops[1:]
	}
	switch {
	case len(ops) > 1:
		s.enter(w, merged(w.dirs, []string{""}))
	case len(ops) == 0:
		var to []string
		for _, home := range s.homeDirs() {
			if s.env["HOME"] != "" || s.box != nil {
				to = merged(to, s.entered(home, w, physical, false))
			}
		}
		if len(to) > 0 {
			s.enter(w, to)
		}
	case ops[0] == "-":
		if w.old != nil {
			s.enter(w, w.old)
		}
	default:
		s.enter(w, s.entered(ops[0], w, physical, true))
	}
}

// entered computes every candidate directory `cd word` can leave the shell in, honoring CDPATH and logical vs physical symlink handling.
func (s *lockScope) entered(word string, w *where, physical, search bool) []string {
	if s.referencesOpaque(word) {
		return merged(w.dirs, []string{""})
	}
	var out []string
	for _, form := range s.forms(word, w) {
		if strings.ContainsAny(form, "$`*?[") {
			return merged(w.dirs, []string{""})
		}
		for _, dir := range w.dirs {
			var bases []string
			switch {
			case s.fromRootPath(form):
				bases = []string{dir}
			case dir == "":
				out = append(out, "")
				continue
			case search && s.env["CDPATH"] != "" && !dotted(form):
				for _, entry := range strings.Split(s.env["CDPATH"], ":") {
					bases = append(bases, s.joinPath(dir, cmp.Or(entry, ".")))
				}
				bases = append(bases, dir)
			default:
				bases = []string{dir}
			}
			moved := false
			for _, base := range bases {
				raw := s.joinPath(base, form)
				to := s.cleanPath(raw)
				if physical {
					to = s.physical(raw)
				}
				out = append(out, to)
				if s.enterable(to) {
					moved = true
					break
				}
				if !physical {
					out = append(out, s.physical(raw))
				}
			}
			if !moved {
				out = append(out, dir)
			}
		}
	}
	return merged(nil, out)
}

// dotted reports whether form starts with `.` or `..`, which bypasses CDPATH lookup.
func dotted(form string) bool {
	name, _, _ := strings.Cut(filepath.ToSlash(form), "/")
	return name == "." || name == ".."
}

// enterable reports whether dir currently exists as a searchable directory.
func (s *lockScope) enterable(dir string) bool {
	if len(s.links) > 0 {
		dir = s.virtual(dir)
	}
	sep := s.sep()
	info, err := s.stat(strings.TrimRight(dir, "/"+sep) + sep + ".")
	return err == nil && info.IsDir()
}

// stackIndex parses a pushd/popd +N or -N stack index against a stack of size entries, returning -1 if out of bounds.
func stackIndex(word string, size int) (int, bool) {
	if len(word) < 2 || word[0] != '+' && word[0] != '-' {
		return 0, false
	}
	n, err := strconv.Atoi(word[1:])
	switch {
	case err != nil || n < 0:
		return 0, false
	case n >= size:
		return -1, true
	case word[0] == '-':
		n = size - 1 - n
	}
	return n, true
}

// pushd updates w for a `pushd` builtin call.
func (s *lockScope) pushd(args []string, w *where) {
	keep, ops := false, args
	for len(ops) > 0 && ops[0] == "-n" {
		keep, ops = true, ops[1:]
	}
	if len(ops) > 0 && ops[0] == "--" {
		ops = ops[1:]
	}
	full := append([][]string{w.dirs}, w.stack...)
	if len(ops) == 0 {
		if len(w.stack) == 0 || keep {
			return
		}
		top := w.stack[0]
		w.stack = append([][]string{w.dirs}, w.stack[1:]...)
		s.enter(w, top)
		return
	}
	if at, ok := stackIndex(ops[0], len(full)); ok {
		if at < 0 {
			return
		}
		rotated := append(slices.Clone(full[at:]), full[:at]...)
		if keep {
			var held []string
			for _, dirs := range full {
				held = merged(held, dirs)
			}
			w.stack = slices.Clone(w.stack)
			for i := range w.stack {
				w.stack[i] = held
			}
			return
		}
		w.stack = rotated[1:]
		s.enter(w, rotated[0])
		return
	}
	to := w.old
	if ops[0] != "-" {
		to = s.entered(ops[0], w, w.physical, true)
	} else if to == nil {
		return
	}
	if keep {
		w.stack = append([][]string{to}, w.stack...)
		return
	}
	w.stack = append([][]string{w.dirs}, w.stack...)
	s.enter(w, to)
}

// popd updates w for a `popd` builtin call.
func (s *lockScope) popd(args []string, w *where) {
	full := append([][]string{w.dirs}, w.stack...)
	keep, at := false, 0
	for _, arg := range args {
		if arg == "-n" {
			keep = true
			continue
		}
		if i, ok := stackIndex(arg, len(full)); ok {
			if i < 0 {
				return
			}
			at = i
		}
	}
	switch {
	case len(w.stack) == 0:
	case at > 0:
		w.stack = slices.Delete(slices.Clone(w.stack), at-1, at)
	case keep:
		w.stack = w.stack[1:]
	default:
		top := w.stack[0]
		w.stack = w.stack[1:]
		s.enter(w, top)
	}
}
