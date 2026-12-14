package approvals

import (
	"cmp"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/approvals/detect"
	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Guard commands and file writes against modifying user-locked skills or the lock record; when the record is unreadable, treat every skill in the profile as locked.

// recordRefusal is returned when a command or file write modifies skills/.usage.json while any skill is locked.
const recordRefusal = "skills/.usage.json stores skill locks, so the agent cannot modify it while any skill is locked."

// unlockRefusal is returned when a command tries to run `icebath curator unlock`.
const unlockRefusal = "Only the user can unlock a skill. Ask them to unlock it themselves on the Curator screen (/curator unlock <skill>)."

var (
	writesEveryOperand = strs.Set("rm", "rmdir", "unlink", "truncate", "shred", "touch", "chmod", "chown", "chgrp", "chattr", "setfacl", "mkdir", "mv",
		"patch", "dos2unix", "unix2dos", "xattr", "ed", "ex", "vi", "vim", "nvim", "nano", "emacs")
	writesLastOperand = strs.Set("cp", "install", "ln", "rsync", "scp")
	recursiveVerbs    = strs.Set("rm", "mv", "chmod", "chown", "chgrp", "chattr", "setfacl", "rsync", "find")
	inplaceEditors    = strs.Set("sed", "perl", "ruby")
	gitWrites         = strs.Set("add", "am", "apply", "checkout", "clean", "commit", "merge", "mv", "pull", "rebase", "reset", "restore", "revert", "rm",
		"stash", "switch", "cherry-pick")
	codeInterpreters = regexp.MustCompile(`^(?:python[0-9.]*|node|nodejs|deno|bun|ruby|perl|php|bash|sh|zsh|dash|ksh|pwsh|powershell)$`)
	lockWrappers     = strs.Set("sudo", "env", "command", "builtin", "exec", "nohup", "setsid", "time", "nice", "xargs")
	writeishCode     = regexp.MustCompile(`(?i)open\s*\([^)]*['"][rbt]*[wax+][^'"]*['"]|\.write(?:_text|_bytes|lines)?\s*\(|` +
		`\b(?:unlink|rmtree|removedirs|remove|rmdir|rename|truncate|chmod|chown|mkdir|makedirs|symlink|copyfile|copytree|copy2?|move|touch)\s*\(|` +
		`\bos\.replace\s*\(|\.replace\s*\(\s*(?:Path|['"]/)|(?:write|append)File(?:Sync)?|(?:rm|unlink|rename|mkdir|copyFile|cp)Sync|` +
		`(?:^|[\s;|&])>{1,2}|\bsed\s+-i|\b(?:mv|rm|cp|tee|touch)\s`)
	shellVar        = regexp.MustCompile(`\$\{(\w+)\}|\$(\w+)`)
	shellAssignment = regexp.MustCompile(`(?s)^([A-Za-z_][A-Za-z0-9_]*)=(.*)$`)
	recursiveCopy   = regexp.MustCompile(`^(?:-[A-Za-z]*[rRa][A-Za-z]*|--recursive|--archive)$`)
	xargsArgOptions = strs.Set("-n", "-I", "-L", "-P", "-d", "-E", "-s", "-a")
	findExecOpeners = strs.Set("-exec", "-execdir", "-ok", "-okdir")
	codeFlags       = strs.Set("-c", "-e", "-E", "--eval", "-Command", "-r")
)

// Reach levels from a locked skill: inside only, any ancestor directory, or an ancestor directory under a skills root.
const (
	insideOnly = ""
	anyAbove   = "any"
	skillsOnly = "skills"
)

type lockedSkill struct {
	name, root string
}

// lockScope stores resolved lock targets, skills roots, and active shell environment variables for a check.
type lockScope struct {
	locked []lockedSkill
	record string
	roots  []string
	skills string
	home   string
	// Current walk env and initial env baseline for subcommand resets.
	env, base map[string]string
}

// hitPath returns a refusal if path targets the lock record or a locked skill within reach, excluding filesystem roots.
func (s *lockScope) hitPath(path, reach string) string {
	real := fsx.Resolved(path)
	top := real == filepath.VolumeName(real)+string(os.PathSeparator)
	if real == s.record || reach == anyAbove && !top && fsx.Within(s.record, real) {
		return recordRefusal
	}
	for _, l := range s.locked {
		if fsx.Within(real, l.root) {
			return skills.LockRefusal(l.name)
		}
		if reach == insideOnly || top || !fsx.Within(l.root, real) {
			continue
		}
		if reach == anyAbove || slices.ContainsFunc(s.roots, func(root string) bool { return fsx.Within(real, root) }) {
			return skills.LockRefusal(l.name)
		}
	}
	return ""
}

// expandVars substitutes known shell variables in word and leaves unknown references intact.
func (s *lockScope) expandVars(word string) string {
	return shellVar.ReplaceAllStringFunc(word, func(m string) string {
		sub := shellVar.FindStringSubmatch(m)
		if value, ok := s.env[cmp.Or(sub[1], sub[2])]; ok {
			return value
		}
		return m
	})
}

// expand resolves variables, tilde prefixes, cwd-relative paths, and on-disk globs for word.
func (s *lockScope) expand(word, cwd string) []string {
	word = fsx.Expand(s.expandVars(word), s.env["HOME"])
	path := filepath.Clean(word)
	if !filepath.IsAbs(word) {
		path = filepath.Clean(filepath.Join(cwd, word))
	}
	if !strings.ContainsAny(word, "*?[") {
		return []string{path}
	}
	if found := glob(path); len(found) > 0 {
		return found
	}
	cut := len(path)
	if i := strings.IndexAny(path, "*?["); i >= 0 {
		cut = i
	}
	prefix := path[:cut]
	sep := string(os.PathSeparator)
	if i := strings.LastIndex(prefix, sep); i >= 0 {
		prefix = prefix[:i]
	}
	if prefix == "" {
		prefix = sep
	}
	return []string{prefix}
}

// glob matches pattern on disk while skipping hidden entries unless the pattern starts with a dot.
func glob(pattern string) []string {
	found, err := filepath.Glob(pattern)
	if err != nil {
		return nil
	}
	sep := string(os.PathSeparator)
	parts := strings.Split(pattern, sep)
	var out []string
	for _, m := range found {
		hidden := false
		for i, part := range strings.Split(m, sep) {
			if i < len(parts) && strings.ContainsAny(parts[i], "*?[") && !strings.HasPrefix(parts[i], ".") && strings.HasPrefix(part, ".") {
				hidden = true
				break
			}
		}
		if !hidden {
			out = append(out, m)
		}
	}
	return out
}

func (s *lockScope) hit(word, cwd, reach string) string {
	for _, path := range s.expand(word, cwd) {
		if refusal := s.hitPath(path, reach); refusal != "" {
			return refusal
		}
	}
	return ""
}

func (s *lockScope) firstHit(words []string, cwd, reach string) string {
	for _, word := range words {
		if refusal := s.hit(word, cwd, reach); refusal != "" {
			return refusal
		}
	}
	return ""
}

// lockTokens splits a command into shell tokens, handling backslash escapes, converting unquoted newlines and backticks to semicolons,
// and falling back to Fields on unclosed quotes.
func lockTokens(command string) []string {
	var b strings.Builder
	var quote byte
	for i := 0; i < len(command); i++ {
		ch := command[i]
		if ch == '\\' && quote != '\'' {
			if i+1 < len(command) {
				b.WriteByte(ch)
				b.WriteByte(command[i+1])
				i++
				continue
			}
		}
		switch {
		case quote != 0:
			if ch == quote {
				quote = 0
			}
		case ch == '\'' || ch == '"':
			quote = ch
		case ch == '\n' || ch == '`':
			ch = ';'
		}
		b.WriteByte(ch)
	}
	tokens, err := shell.SplitPunct(b.String(), ";&|<>()`", false)
	if err != nil {
		return strings.Fields(command)
	}
	return tokens
}

// simple represents one parsed simple command with its output redirect targets and trailing separator.
type simple struct {
	argv, targets []string
	separator     string
}

func only(token, chars string) bool {
	return strings.Trim(token, chars) == ""
}

// simples groups shell tokens into simple commands, extracting output redirect targets and skipping input redirects.
func simples(tokens []string) []simple {
	var out []simple
	var argv, targets []string
	for i := 0; i < len(tokens); i++ {
		token := tokens[i]
		switch {
		case strings.Contains(token, ">") && only(token, "&>|0123456789"):
			if !strings.HasSuffix(token, "&") {
				target := ""
				if i+1 < len(tokens) {
					i++
					target = tokens[i]
				}
				if target != "" && !strings.HasPrefix(target, "&") && target != "/dev/null" {
					targets = append(targets, target)
				}
			}
		case token == "<" || token == "<<" || token == "<<<" || token == "<<-":
			if i+1 < len(tokens) {
				i++
			}
		case token != "" && only(token, ";&|()`"):
			out = append(out, simple{argv, targets, token})
			argv, targets = nil, nil
		default:
			argv = append(argv, token)
		}
	}
	return append(out, simple{argv, targets, ""})
}

// stripWrappers removes leading env assignments and known wrapper commands with their flags.
func stripWrappers(argv []string) []string {
	for len(argv) > 0 {
		if shell.Assigns(argv[0]) {
			argv = argv[1:]
			continue
		}
		head := filepath.Base(argv[0])
		if !lockWrappers[head] {
			break
		}
		values := detect.WrapperOptions[head]
		if head == "xargs" {
			values = xargsArgOptions
		}
		for argv = argv[1:]; len(argv) > 0 && strings.HasPrefix(argv[0], "-"); {
			switch {
			case values[argv[0]] && len(argv) > 1:
				argv = argv[2:]
			case values[argv[0]]:
				argv = nil
			default:
				argv = argv[1:]
			}
		}
	}
	return argv
}

func operands(args []string) []string {
	var out []string
	for _, arg := range args {
		if arg != "" && !strings.HasPrefix(arg, "-") {
			out = append(out, arg)
		}
	}
	return out
}

// targetDirectory extracts a -t / --target-directory destination for cp, mv, install, and ln, returning remaining args.
func targetDirectory(args []string) (string, bool, []string) {
	without := func(i, n int) []string { return append(slices.Clone(args[:i]), args[i+n:]...) }
	for i, arg := range args {
		switch {
		case strings.HasPrefix(arg, "--target-directory="):
			return strings.SplitN(arg, "=", 2)[1], true, without(i, 1)
		case (arg == "-t" || arg == "--target-directory") && i+1 < len(args):
			return args[i+1], true, without(i, 2)
		case strings.HasPrefix(arg, "-t") && len(arg) > 2 && !strings.HasPrefix(arg, "--"):
			return arg[2:], true, without(i, 1)
		}
	}
	return "", false, slices.Clone(args)
}

// unlock refuses direct or profile-aliased `icebath curator unlock` invocations.
func (s *lockScope) unlock(verb string, args []string) string {
	at := slices.Index(args, "curator")
	if at < 0 || !slices.Contains(args[at:], "unlock") {
		return ""
	}
	program := strings.TrimSuffix(strings.ToLower(verb), ".exe")
	if program == "icebath" || at <= 2 && !shell.DataSinks[program] {
		return unlockRefusal
	}
	return ""
}

func (s *lockScope) fileVerbs(verb string, args []string, cwd string) string {
	if writesEveryOperand[verb] || verb == "tee" {
		reach := insideOnly
		if recursiveVerbs[verb] {
			reach = anyAbove
		}
		return s.firstHit(operands(args), cwd, reach)
	}
	if !writesLastOperand[verb] {
		return ""
	}
	dest, has, rest := targetDirectory(args)
	if !has {
		ops := operands(rest)
		if len(ops) == 0 {
			return ""
		}
		dest = ops[len(ops)-1]
	}
	reach := insideOnly
	if verb == "rsync" || slices.ContainsFunc(rest, recursiveCopy.MatchString) {
		reach = skillsOnly
	}
	return s.hit(dest, cwd, reach)
}

func (s *lockScope) inplace(verb string, args []string, cwd string) string {
	if !inplaceEditors[verb] {
		return ""
	}
	if slices.ContainsFunc(args, func(arg string) bool {
		return strings.HasPrefix(arg, "--in-place") || strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.Contains(arg, "i")
	}) {
		return s.firstHit(operands(args), cwd, insideOnly)
	}
	return ""
}

// findCommands extracts command slices passed to find -exec/-execdir/-ok/-okdir.
func findCommands(args []string) [][]string {
	var out [][]string
	var group []string
	open := false
	for _, arg := range args {
		switch {
		case findExecOpeners[arg]:
			group, open = []string{}, true
		case open && (arg == ";" || arg == "+"):
			out = append(out, group)
			group, open = nil, false
		case open:
			group = append(group, arg)
		}
	}
	if len(group) > 0 {
		out = append(out, group)
	}
	return out
}

func (s *lockScope) find(verb string, args []string, cwd string, depth int) string {
	if verb != "find" {
		return ""
	}
	var starts []string
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			break
		}
		starts = append(starts, arg)
	}
	if len(starts) == 0 {
		starts = []string{"."}
	}
	writes := slices.Contains(args, "-delete")
	// Evaluate each embedded command as if {} pointed to a locked skill file (or the lock record if the record is unreadable).
	target := s.record
	if len(s.locked) > 0 {
		target = filepath.Join(s.locked[0].root, "SKILL.md")
	}
	for _, command := range findCommands(args) {
		probe := make([]string, len(command))
		for i, word := range command {
			if word == "{}" {
				word = target
			}
			probe[i] = word
		}
		writes = writes || len(probe) > 0 && s.argv(probe, cwd, depth) != ""
	}
	if !writes {
		return ""
	}
	return s.firstHit(starts, cwd, anyAbove)
}

func (s *lockScope) git(verb string, args []string, cwd string) string {
	if verb != "git" {
		return ""
	}
	where, rest := cwd, slices.Clone(args)
	for len(rest) > 0 && strings.HasPrefix(rest[0], "-") {
		flag := rest[0]
		rest = rest[1:]
		switch {
		case flag == "-C" && len(rest) > 0:
			where, rest = s.expand(rest[0], cwd)[0], rest[1:]
		case (flag == "-c" || flag == "--git-dir" || flag == "--work-tree") && len(rest) > 0:
			rest = rest[1:]
		}
	}
	if len(rest) > 0 && gitWrites[rest[0]] {
		return s.hitPath(where, anyAbove)
	}
	return ""
}

func (s *lockScope) extract(verb string, args []string, cwd string) string {
	if verb != "tar" && verb != "unzip" && verb != "bsdtar" {
		return ""
	}
	dest := cwd
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-C" || args[i] == "--directory" || args[i] == "-d" {
			dest = s.expand(args[i+1], cwd)[0]
		}
	}
	extracting := verb == "unzip" || len(args) > 0 && !strings.HasPrefix(args[0], "-") && strings.Contains(args[0], "x") ||
		slices.ContainsFunc(args, func(arg string) bool {
			return arg == "--extract" || strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.Contains(arg, "x")
		})
	if !extracting {
		return ""
	}
	return s.hitPath(dest, skillsOnly)
}

func isCodeFlag(arg string, isShell bool) bool {
	if codeFlags[arg] {
		return true
	}
	if !strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, "--") || len(arg) <= 2 {
		return false
	}
	letters := arg[1:]
	if isShell {
		return strings.Contains(letters, "c")
	}
	return strings.ContainsAny(letters, "ceE")
}

func (s *lockScope) interpreter(verb string, args []string, cwd string, depth int) string {
	if !codeInterpreters.MatchString(verb) {
		return ""
	}
	isShell := shell.Shells[verb]
	for i := 0; i < len(args); i++ {
		if value, ok := strings.CutPrefix(args[i], "--command="); isShell && ok {
			if depth < 4 {
				if refusal := s.command(value, cwd, depth+1); refusal != "" {
					return refusal
				}
			} else if refusal := s.code(value, cwd); refusal != "" {
				return refusal
			}
			continue
		}
		if value, ok := strings.CutPrefix(args[i], "--eval="); ok {
			if refusal := s.code(value, cwd); refusal != "" {
				return refusal
			}
			continue
		}
		if i+1 >= len(args) || !isCodeFlag(args[i], isShell) {
			continue
		}
		code := args[i+1]
		refusal := ""
		if isShell && depth < 4 {
			refusal = s.command(code, cwd, depth+1)
		} else {
			refusal = s.code(code, cwd)
		}
		if refusal != "" {
			return refusal
		}
	}
	return ""
}

// argv runs all skill-lock checks against one simple command and returns the first refusal.
func (s *lockScope) argv(argv []string, cwd string, depth int) string {
	verb, args := filepath.Base(argv[0]), argv[1:]
	for _, refusal := range []func() string{
		func() string { return s.unlock(verb, args) },
		func() string { return s.fileVerbs(verb, args, cwd) },
		func() string { return s.inplace(verb, args, cwd) },
		func() string { return s.find(verb, args, cwd, depth) },
		func() string { return s.git(verb, args, cwd) },
		func() string { return s.extract(verb, args, cwd) },
		func() string { return s.interpreter(verb, args, cwd, depth) },
	} {
		if text := refusal(); text != "" {
			return text
		}
	}
	return ""
}

// code refuses inline scripts that perform file writes targeting the lock record or a locked skill.
func (s *lockScope) code(code, cwd string) string {
	if !writeishCode.MatchString(code) {
		return ""
	}
	if cwd != "" {
		if refusal := s.hitPath(cwd, insideOnly); refusal != "" {
			return refusal
		}
	}
	text := strings.ReplaceAll(code, "$ICEBATH_HOME", s.home)
	text = codePath(strings.ReplaceAll(text, "~", fsx.ExpandHome("~")))
	if strings.Contains(text, ".usage.json") {
		return recordRefusal
	}
	for _, l := range s.locked {
		rel := ""
		if s.skills != "" && fsx.Within(l.root, s.skills) {
			rel, _ = filepath.Rel(s.skills, l.root)
		}
		root, rel, base := codePath(l.root), codePath(rel), codePath(filepath.Base(l.root))
		if strings.Contains(text, root) || rel != "" && strings.Contains(text, "skills/"+rel) || strings.Contains(text, "skills/"+base) {
			return skills.LockRefusal(l.name)
		}
	}
	return ""
}

// codePath normalizes inline script paths to forward slashes and lowercases them on Windows.
func codePath(text string) string {
	text = filepath.ToSlash(text)
	if runtime.GOOS == "windows" {
		return strings.ToLower(text)
	}
	return text
}

// command walks a shell command string, tracking variable assignments, cd/pushd changes, substitutions, and subshell scopes.
func (s *lockScope) command(command, cwd string, depth int) string {
	command = shell.ExpandANSIC(shell.JoinContinuations(command))
	saved := s.env
	s.env = maps.Clone(s.base)
	defer func() { s.env = saved }()
	if strings.Contains(command, "<<") {
		if refusal := s.code(command, cwd); refusal != "" {
			return refusal
		}
	}
	startCwd := cwd
	var subshells []string
	for _, seg := range simples(lockTokens(command)) {
		if refusal := s.checkSegment(seg, &cwd, depth); refusal != "" {
			return refusal
		}
		for _, ch := range seg.separator {
			switch {
			case ch == '(':
				subshells = append(subshells, cwd)
			case ch == ')' && len(subshells) > 0:
				cwd, subshells = subshells[len(subshells)-1], subshells[:len(subshells)-1]
			}
		}
	}
	if depth >= 4 {
		return ""
	}
	// Inspect command substitutions (including double-quoted $(...) and `...`) and lexer-discovered command spans.
	l := shell.New(command)
	var refusal string
	_ = l.Run(func() {
		for st := range l.Scan(command, 0, len(command), shell.Options{Unquoted: true, Quoted: true, StopUnclosed: true, Comments: true}) {
			if st.Kind != shell.Subst {
				continue
			}
			innerStart := st.I + 2
			if command[st.I] == '`' {
				innerStart = st.I + 1
			}
			innerEnd := len(command)
			if st.J > innerStart {
				innerEnd = st.J - 1
			}
			if innerStart < innerEnd {
				sub := command[innerStart:innerEnd]
				for _, dir := range []string{cwd, startCwd} {
					savedBase := s.base
					s.base = maps.Clone(s.env)
					refusal = s.command(sub, dir, depth+1)
					s.base = savedBase
					if refusal != "" {
						return
					}
				}
			}
		}
		spanCwd := startCwd
		for start := range l.Starts(command) {
			span := l.CommandAt(command, start)
			if span == "" {
				continue
			}
			for _, seg := range simples(lockTokens(span)) {
				if refusal = s.checkSegment(seg, &spanCwd, depth+1); refusal != "" {
					return
				}
			}
		}
	})
	return refusal
}

func (s *lockScope) checkSegment(seg simple, cwd *string, depth int) string {
	argv := seg.argv
	words := argv
	if len(argv) > 0 && argv[0] == "export" {
		words = argv[1:]
	}
	if len(words) > 0 && !slices.ContainsFunc(words, func(w string) bool { return !shellAssignment.MatchString(w) }) {
		for _, word := range words {
			m := shellAssignment.FindStringSubmatch(word)
			s.env[m[1]] = s.expandVars(m[2])
		}
		argv = nil
	}
	for _, target := range seg.targets {
		for _, path := range s.expand(target, *cwd) {
			if refusal := s.hitPath(path, insideOnly); refusal != "" {
				return refusal
			}
		}
	}
	argv = stripWrappers(argv)
	switch {
	case len(argv) > 1 && (argv[0] == "cd" || argv[0] == "pushd"):
		*cwd = s.expand(argv[1], *cwd)[0]
	case len(argv) > 0:
		if refusal := s.argv(argv, *cwd, depth); refusal != "" {
			return refusal
		}
	}
	return ""
}

// lockState returns locked skill directories or falls back to all profile skills with a non-empty error when the lock record is unreadable.
func lockState(scope *skills.Scope) (locked map[string]string, unreadable string) {
	dirs, err := scope.LockedDirs()
	if err == nil {
		return dirs, ""
	}
	return scope.SkillDirs(), cmp.Or(err.Error(), "Cannot read skill locks from the lock record.")
}

// newLockScope builds a lockScope from resolved skill directories and scope configuration.
func newLockScope(scope *skills.Scope, dirs map[string]string) *lockScope {
	home := scope.Config.Dir()
	if prof := scope.Config.Profile(); prof != "" {
		home = scope.Config.ProfileDir(prof)
	}
	s := &lockScope{record: fsx.Resolved(filepath.Join(scope.Dir(), ".usage.json")), skills: fsx.Resolved(scope.Dir()),
		home: home, base: map[string]string{}}
	for name, root := range dirs {
		s.locked = append(s.locked, lockedSkill{name, fsx.Resolved(root)})
	}
	sort.Slice(s.locked, func(i, j int) bool { return s.locked[i].name < s.locked[j].name })
	for _, dir := range scope.Dirs() {
		s.roots = append(s.roots, fsx.Resolved(dir))
	}
	return s
}

// SkillLock returns a refusal if command modifies a locked skill or the lock record, or unlocks a skill; falls back to an unreadable-record refusal when the record is corrupt.
func SkillLock(scope *skills.Scope, command, cwd string) string {
	dirs, unreadable := lockState(scope)
	if len(dirs) == 0 && unreadable == "" {
		return ""
	}
	s := newLockScope(scope, dirs)
	maps.Copy(s.base, scope.Config.Environ())
	s.base["HOME"], s.base["ICEBATH_HOME"] = fsx.ExpandHome("~"), s.home
	s.env = s.base
	// Default empty command cwd to the session directory rather than the server process directory.
	refusal := s.command(command, cmp.Or(cwd, scope.Cwd), 0)
	if refusal != "" && unreadable != "" {
		return skills.UnreadableRefusal(unreadable)
	}
	return refusal
}

// SkillPaths returns a refusal if any target path lies inside a locked skill or targets the lock record.
func SkillPaths(scope *skills.Scope, paths []string) string {
	dirs, unreadable := lockState(scope)
	if len(dirs) == 0 && unreadable == "" {
		return ""
	}
	s := newLockScope(scope, dirs)
	for _, path := range paths {
		if path == "" {
			continue
		}
		if refusal := s.hitPath(path, insideOnly); refusal != "" {
			if unreadable != "" {
				return skills.UnreadableRefusal(unreadable)
			}
			return refusal
		}
	}
	return ""
}
