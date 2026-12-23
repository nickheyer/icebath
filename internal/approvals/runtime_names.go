package approvals

import (
	"cmp"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Detect references to icebath's own binary, process, service, or package in text sent to line-editing processes, completions, command history, and inputrc bindings.

// Maximum bytes read from a single history or inputrc file; larger files are treated as referencing icebath.
const maxHistory = 16 << 20

// Maximum recent history lines parsed as commands; older lines are still scanned for icebath identifier mentions.
const maxHistoryLines = 1 << 17

// Maximum combined bytes of history lines returned for a single recall check.
const maxHistories = 64 << 20

// Maximum inputrc files traversed along a single $include chain.
const maxIncludes = 8

// foldedName normalizes case on case-insensitive filesystems.
func folded(text string) string {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(text)
	}
	return text
}

// textNamesRuntime reports whether text sent to a process references icebath's binary, parent directories, PID/PGID/PPID, kill targets,
// service, or package (or contains any identifier standalone when cut is true, where line-editing may trim surrounding characters).
func NamesRuntime(cfg *config.Config, cwd string, cut bool, texts ...string) bool {
	if program == "" {
		return false
	}
	env := commandEnv(cfg)
	for _, text := range texts {
		if strings.TrimSpace(text) == "" {
			continue
		}
		if cut && holdsName(text) {
			return true
		}
		l := shell.New(text)
		named := false
		if err := l.Run(func() { named = namesIn(newReading(l, false, env, text), walkFrom(cwd), text, 0) }); err != nil {
			named = namesIn(newReading(shell.Lexer{}, true, env, text), walkFrom(cwd), text, 0)
		}
		if named {
			return true
		}
	}
	return false
}

// segmentNamesRuntime reports whether any command word, redirect target, here-string, or substitution payload references icebath.
func namesIn(rd *reading, w *walk, text string, depth int) bool {
	for _, part := range lineParts(shell.JoinContinuations(text)) {
		segment := shell.ExpandANSIC(part.segment)
		words, writes, here := rd.tokens(segment)
		for _, word := range slices.Concat(words, writes, []string{here}) {
			if word == "" {
				continue
			}
			for _, s := range rd.spell(word, depth) {
				if rd.namesWord(w, s) {
					return true
				}
			}
			if depth < maxDepth {
				for _, code := range substitutions(word) {
					if namesIn(rd, w, code, depth+1) {
						return true
					}
				}
			}
		}
	}
	return false
}

// spellingNamesRuntime checks whether a word spelling (or option/assignment value) references icebath.
func (rd *reading) namesWord(w *walk, s spelling) bool {
	candidates := []string{s.text}
	if _, value, ok := strings.Cut(s.text, "="); ok {
		candidates = append(candidates, value)
	}
	for _, text := range candidates {
		if text == "" {
			continue
		}
		// Packages are named by bare words rather than paths, so skip path handling below.
		if namesProcess(text) || namesUnit(text) || !strings.ContainsAny(text, `/\`) && specNames(text) {
			return true
		}
		path := native(text)
		if wildcards(path) {
			// Wildcard-only patterns match arbitrary files, so ignore them here.
			continue
		}
		bases := w.bases()
		if !relative(path) {
			bases = []string{""}
		}
		for _, base := range bases {
			full := under(base, path)
			if namesPath(full) || s.glob && (patternNames(full) || rd.globGuards(full, namesPath)) {
				return true
			}
		}
		if relative(path) && endsAsProgram(path) {
			return true
		}
	}
	return false
}

// allWildcards reports whether every path segment consists solely of glob wildcards.
func wildcards(path string) bool {
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' })
	return len(parts) > 0 && !slices.ContainsFunc(parts, func(part string) bool { return strings.Trim(part, "*?[]!.") != "" })
}

// isRuntimeOrParentPath reports whether path resolves to the icebath binary, symlink/bind mount, service unit, or an ancestor directory (excluding filesystem roots and homes).
func namesPath(path string) bool {
	return protects(path) && !commonFolder(path)
}

// rootOrHome reports whether path is a filesystem root or configured home directory.
func commonFolder(path string) bool {
	key := canonical(path)
	if key == "" || filepath.Dir(key) == key {
		return true
	}
	return slices.ContainsFunc(homes(), func(home string) bool { return home != "" && canonical(home) == key })
}

// commandHomes returns candidate home directories for the user, HOME, and ICEBATH_REAL_HOME.
func homes() []string {
	home, _ := os.UserHomeDir()
	return unique(slices.DeleteFunc([]string{home, os.Getenv("HOME"), os.Getenv("ICEBATH_REAL_HOME")}, func(h string) bool { return h == "" }))
}

// patternNamesRuntime reports whether pattern matches the icebath binary, service file, or a non-root/non-home ancestor directory.
func patternNames(pattern string) bool {
	if abs, err := filepath.Abs(pattern); err == nil {
		pattern = abs
	}
	pattern = fsx.Fold(pattern)
	for _, g := range guardedPaths() {
		for p := g.path; ; p = filepath.Dir(p) {
			if ok, err := filepath.Match(pattern, p); err == nil && ok && !commonFolder(p) {
				return true
			}
			if filepath.Dir(p) == p {
				break
			}
		}
	}
	return false
}

// wordNamesProcess reports whether word targets this process by PID, PPID, negative PGID/PID, or process name pattern.
func namesProcess(text string) bool {
	me := own()
	pid := strconv.Itoa(me.pid)
	if text == pid || text == "-"+pid || me.group > 1 && text == "-"+strconv.Itoa(me.group) {
		return true
	}
	if strings.Trim(text, "*?[]") == "" {
		return false
	}
	return namesMatch(text, me, runtime.GOOS == "windows")
}

// wordNamesService reports whether word matches the active systemd unit, Windows service, or launchd plist.
func namesUnit(text string) bool {
	sup := supervision()
	if sup.Name == "" {
		return false
	}
	base := filepath.Base(text)
	trimmed := strings.TrimSuffix(sup.Name, ".service")
	return text == sup.Name || text == trimmed || base == sup.Name || base == sup.Name+".plist" || strings.EqualFold(text, sup.Name)
}

// relativeSuffixMatchesRuntime reports whether a relative path (after stripping leading . and ..) matches a trailing suffix of the runtime binary or parent path.
func endsAsProgram(path string) bool {
	parts := strings.FieldsFunc(folded(filepath.ToSlash(path)), func(r rune) bool { return r == '/' })
	for len(parts) > 0 && (parts[0] == "." || parts[0] == "..") {
		parts = parts[1:]
	}
	if len(parts) == 0 || slices.ContainsFunc(parts, func(part string) bool { return part == ".." || part == "." }) ||
		!slices.ContainsFunc(parts, func(part string) bool { return strings.Trim(part, "*?[]!") != "" }) {
		return false
	}
	for i, target := range []string{program, filepath.Dir(program)} {
		targets := strings.FieldsFunc(filepath.ToSlash(target), func(r rune) bool { return r == '/' })
		if len(parts) > len(targets) || i == 1 && len(parts) < 2 {
			continue
		}
		tail := targets[len(targets)-len(parts):]
		if slices.EqualFunc(parts, tail, func(part, t string) bool {
			ok, err := filepath.Match(part, t)
			return part == t || err == nil && ok
		}) {
			return true
		}
	}
	return false
}

// Cache of derived bare runtime identifier strings keyed by executable path.
var named struct {
	sync.Mutex
	of    string
	names []string
}

// runtimeNames returns cached identifier strings associated with the current icebath executable, process, service, and package.
func runtimeNames() []string {
	named.Lock()
	defer named.Unlock()
	if named.names != nil && named.of == program {
		return named.names
	}
	var out []string
	add := func(name string) {
		if name = folded(strings.TrimSpace(name)); len(name) > 1 && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	add(program)
	add(filepath.Dir(program))
	if exe, err := os.Executable(); err == nil && canonical(exe) == program {
		add(exe)
		add(filepath.Dir(exe))
	}
	add(strings.TrimSuffix(filepath.Base(program), ".exe"))
	if sup := supervision(); sup.Name != "" {
		add(sup.Name)
		add(strings.TrimSuffix(sup.Name, ".service"))
	}
	names, _ := packageNames()
	for _, name := range names {
		add(name)
	}
	named.of, named.names = program, out
	return out
}

// containsBareRuntimeName reports whether text contains any standalone runtime name, PID, or $PPID outside longer identifiers or paths.
func holdsName(text string) bool {
	if strings.Contains(text, "PPID") {
		return true
	}
	lower := folded(text)
	if runtime.GOOS == "windows" {
		lower = strings.ReplaceAll(lower, "/", `\`)
	}
	for _, name := range runtimeNames() {
		for from := 0; ; {
			at := strings.Index(lower[from:], name)
			if at < 0 {
				break
			}
			at += from
			if wholeName(lower, at, at+len(name)) {
				return true
			}
			from = at + 1
		}
	}
	return pidWord().MatchString(text)
}

// standaloneSpan reports whether text[start:end] is bounded by non-identifier characters and does not continue into a longer path.
func wholeName(text string, start, end int) bool {
	part := func(c byte) bool {
		return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c >= 0x80
	}
	if start > 0 && (part(text[start-1]) || text[start-1] == '.' && start > 1 && part(text[start-2])) {
		return false
	}
	if end < len(text) {
		next := text[end]
		if part(next) || next == '.' && end+1 < len(text) && part(text[end+1]) {
			return false
		}
		if (next == '/' || next == '\\') && end+1 < len(text) && (part(text[end+1]) || text[end+1] == '.') {
			return false
		}
	}
	return true
}

// Process ID formatted as a decimal string.
var pidWord = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?:^|[^0-9])` + strconv.Itoa(os.Getpid()) + `(?:[^0-9]|$)`)
})

// completionNamesRuntime reports whether shell completion of word can expand to a runtime PID, process name, service, package, path variable, or user home.
func Completions(cfg *config.Config) []string {
	if program == "" {
		return nil
	}
	me := own()
	out := []string{strconv.Itoa(me.pid)}
	add := func(name string) {
		if name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	for _, name := range me.names {
		add(name)
	}
	if sup := supervision(); sup.Name != "" {
		add(sup.Name)
		add(strings.TrimSuffix(sup.Name, ".service"))
	}
	packages, _ := packageNames()
	for _, name := range packages {
		add(name)
	}
	env := cfg.Environ()
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if value := env[name]; value != "" && !strings.ContainsAny(value, string(filepath.ListSeparator)+"\n") && filepath.IsAbs(native(value)) &&
			protects(native(value)) {
			add("$" + name)
		}
	}
	if u, err := user.Current(); err == nil && u.HomeDir != "" && overlap(canonical(u.HomeDir), program) {
		add("~" + u.Username + "/")
	}
	return out
}

// unreadHistoryCommands scans shell and interpreter history files (oldest first, deduplicated) and reports matching runtime lines or actions.
type LoadedHistory struct {
	Lines, Named []string
	Acts         bool
}

// Cached parsed lines and file metadata for one history file.
type historyFile struct {
	size  int64
	mod   time.Time
	lines []string
}

// Cached evaluation result for history lines evaluated from a specific working directory.
type historyVerdict struct {
	named []string
	acts  bool
}

// Cache mapping history file paths to parsed entries and directory-scoped evaluations.
var histories struct {
	sync.Mutex
	files   map[string]*historyFile
	profile string
	cwd     string
	lines   []string
	verdict historyVerdict
}

// Maximum cached history files retained.
const maxHistoryFiles = 256

// historyFiles returns candidate shell and interpreter history paths from configured homes, HISTFILE, and explicit extras.
func historyFiles(cfg *config.Config, cwd string, extra []string) []string {
	env := commandEnv(cfg)
	var homes []string
	for _, home := range []string{env("HOME"), env("ICEBATH_REAL_HOME"), os.Getenv("HOME")} {
		if home != "" && !slices.Contains(homes, home) {
			homes = append(homes, home)
		}
	}
	if home, err := os.UserHomeDir(); err == nil && !slices.Contains(homes, home) {
		homes = append(homes, home)
	}
	names := []string{".bash_history", ".zsh_history", ".zhistory", ".histfile", ".sh_history", ".ksh_history", ".mksh_history", ".history",
		".local/share/fish/fish_history", ".config/fish/fish_history", ".local/share/powershell/PSReadLine/ConsoleHost_history.txt",
		".python_history", ".node_repl_history", ".sqlite_history", ".psql_history", ".mysql_history", ".irb_history", ".pry_history",
		".rediscli_history", ".dbshell", ".mongosh/mongosh_repl_history", ".gdb_history", ".Rhistory", ".julia/logs/repl_history.jl",
		".scala_history", ".guile_history", ".lua_history", ".ghc/ghci_history", ".cache/zsh/history", ".local/state/zsh/history",
		".config/zsh/.zsh_history", ".local/share/zsh/history"}
	var out []string
	add := func(path string) {
		if path != "" && !slices.Contains(out, path) {
			out = append(out, path)
		}
	}
	for _, home := range homes {
		for _, name := range names {
			add(filepath.Join(home, filepath.FromSlash(name)))
		}
		for _, folder := range []string{".bash_sessions", ".zsh_sessions"} {
			matches, _ := filepath.Glob(filepath.Join(home, folder, "*"))
			for _, match := range matches[:min(len(matches), maxHistoryFiles)] {
				add(match)
			}
		}
	}
	for _, name := range []string{"HISTFILE", "ZDOTDIR", "XDG_DATA_HOME", "XDG_STATE_HOME", "APPDATA"} {
		for _, value := range []string{env(name), os.Getenv(name)} {
			switch {
			case value == "":
			case name == "HISTFILE":
				add(value)
			case name == "ZDOTDIR":
				add(filepath.Join(value, ".zsh_history"))
			case name == "APPDATA":
				matches, _ := filepath.Glob(filepath.Join(value, "Microsoft", "Windows", "PowerShell", "PSReadLine", "*_history.txt"))
				for _, match := range matches {
					add(match)
				}
			default:
				add(filepath.Join(value, "fish", "fish_history"))
				add(filepath.Join(value, "zsh", "history"))
			}
		}
	}
	for _, name := range extra {
		if !filepath.IsAbs(name) {
			name = filepath.Join(cmp.Or(cwd, "."), name)
		}
		add(name)
	}
	return out[:min(len(out), maxHistoryFiles)]
}

// historyFrom returns recent history lines from profile history files and extras; oversized or older matching files report an action.
func History(cfg *config.Config, cwd string, extra []string) LoadedHistory {
	var out LoadedHistory
	if program == "" {
		return out
	}
	seen := map[string]bool{}
	var all []string
	total := 0
	for _, path := range historyFiles(cfg, cwd, extra) {
		lines, ok := historyLines(path)
		if !ok {
			out.Acts = true
			continue
		}
		for _, line := range lines {
			total += len(line)
		}
		if total > maxHistories {
			// Total history volume exceeds maxHistoryBytes, so scan conservatively and treat matches as runtime hits.
			out.Acts = true
			break
		}
		for _, line := range lines {
			if !seen[line] {
				seen[line] = true
				all = append(all, line)
			}
		}
	}
	older := all[:max(len(all)-maxHistoryLines, 0)]
	recent := all[len(older):]
	if slices.ContainsFunc(older, holdsName) {
		out.Acts = true
	}
	verdict := judgedHistory(cfg, cwd, recent)
	out.Lines, out.Named, out.Acts = recent, verdict.named, out.Acts || verdict.acts
	return out
}

// cachedHistoryOutcome caches whether evaluated history lines match or act on icebath for a given profile and cwd.
func judgedHistory(cfg *config.Config, cwd string, lines []string) historyVerdict {
	histories.Lock()
	if histories.lines != nil && histories.profile == cfg.Profile() && histories.cwd == cwd && slices.Equal(histories.lines, lines) {
		defer histories.Unlock()
		return histories.verdict
	}
	histories.Unlock()
	var verdict historyVerdict
	for _, line := range lines {
		if !verdict.acts && deletesRuntime(cfg, line, cwd) != "" {
			verdict.acts = true
		}
		if NamesRuntime(cfg, cwd, false, line) {
			verdict.named = append(verdict.named, line)
		}
	}
	histories.Lock()
	histories.profile, histories.cwd, histories.lines, histories.verdict = cfg.Profile(), cwd, slices.Clip(lines), verdict
	histories.Unlock()
	return verdict
}

// readHistoryFile reads and parses commands from a history file (oldest first), returning false if oversized or unreadable.
func historyLines(path string) ([]string, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, true
	}
	if info.Size() > maxHistory {
		return nil, false
	}
	histories.Lock()
	if file, ok := histories.files[path]; ok && file.size == info.Size() && file.mod.Equal(info.ModTime()) {
		histories.Unlock()
		return file.lines, true
	}
	histories.Unlock()
	data, ok, big := readBounded(path, maxHistory)
	if big {
		return nil, false
	}
	if !ok {
		return nil, true
	}
	lines := parseHistory(path, data)
	histories.Lock()
	if histories.files == nil || len(histories.files) > maxHistoryFiles {
		histories.files = map[string]*historyFile{}
	}
	histories.files[path] = &historyFile{size: info.Size(), mod: info.ModTime(), lines: lines}
	histories.Unlock()
	return lines, true
}

// Octal space escape sequence written in psql and mysql history.
var octalEscape = lazyRegexp(`\\([0-7]{3})`)

// parseHistoryLines decodes commands from a history file according to its shell/interpreter format.
func parseHistory(path string, data []byte) []string {
	var text string
	if strings.Contains(path, "zsh") || strings.HasSuffix(path, ".zhistory") || strings.HasSuffix(path, ".histfile") {
		text = string(unmetafied(data))
	} else {
		text = string(data)
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	raw := strings.Split(text, "\n")
	fish := strings.Contains(path, "fish_history")
	var out []string
	for i := 0; i < len(raw); i++ {
		line := raw[i]
		switch {
		case fish:
			cmd, ok := strings.CutPrefix(line, "- cmd: ")
			if !ok {
				continue
			}
			line = strings.NewReplacer(`\n`, "\n", `\\`, `\`).Replace(cmd)
		case strings.HasPrefix(line, "#") && strings.Trim(line[1:], "0123456789") == "" && len(line) > 1:
			continue
		case strings.HasPrefix(line, ": ") && strings.Contains(line, ";"):
			_, line, _ = strings.Cut(line, ";")
		}
		// Join trailing backslash continuations (zsh) and backtick continuations (PowerShell).
		for (strings.HasSuffix(line, `\`) || strings.HasSuffix(line, "`")) && i+1 < len(raw) && !fish {
			i++
			line = line[:len(line)-1] + "\n" + raw[i]
		}
		if strings.Contains(path, "psql") || strings.Contains(path, "mysql") {
			line = octalEscape().ReplaceAllStringFunc(line, func(m string) string {
				n, _ := strconv.ParseInt(m[1:], 8, 32)
				return string(rune(n))
			})
		}
		if strings.HasSuffix(path, ".jl") {
			if strings.HasPrefix(line, "# ") {
				continue
			}
			line = strings.TrimPrefix(line, "\t")
		}
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

// unmetaZsh decodes zsh metafied bytes (0x83 marker followed by byte XOR 0x20).
func unmetafied(data []byte) []byte {
	out := make([]byte, 0, len(data))
	for i := 0; i < len(data); i++ {
		if data[i] == 0x83 && i+1 < len(data) {
			i++
			out = append(out, data[i]^32)
			continue
		}
		out = append(out, data[i])
	}
	return out
}

// Cache mapping resolved inputrc $include chains to parsed line slices.
var inputrcs struct {
	sync.Mutex
	key, text string
	whole     bool
}

// inputrcLines resolves readline key binding files starting from INPUTRC, ~/.inputrc, or /etc/inputrc along $include directives; returns false if oversized or too deep.
func Inputrc(cfg *config.Config) (string, bool) {
	env := commandEnv(cfg)
	var files []string
	if path := cmp.Or(env("INPUTRC"), os.Getenv("INPUTRC")); path != "" {
		files = append(files, fsx.ExpandFrom(path, env))
	}
	found := false
	for _, home := range unique(slices.DeleteFunc([]string{env("HOME"), env("ICEBATH_REAL_HOME"), os.Getenv("HOME")}, func(h string) bool {
		return h == ""
	})) {
		path := filepath.Join(home, ".inputrc")
		if fsx.IsFile(path) {
			files, found = append(files, path), true
		}
	}
	if !found && runtime.GOOS != "windows" {
		files = append(files, "/etc/inputrc")
	}
	var key strings.Builder
	for _, path := range files {
		if info, err := os.Stat(path); err == nil {
			for _, part := range []string{path, strconv.FormatInt(info.Size(), 10), info.ModTime().String()} {
				key.WriteString(part)
				key.WriteByte(0)
			}
		}
	}
	inputrcs.Lock()
	if inputrcs.key == key.String() && inputrcs.key != "" {
		defer inputrcs.Unlock()
		return inputrcs.text, inputrcs.whole
	}
	inputrcs.Unlock()
	var text strings.Builder
	read, whole := 0, true
	var include func(path string, level int)
	include = func(path string, level int) {
		if level > maxIncludes {
			whole = false
			return
		}
		data, ok, big := readBounded(path, int64(maxHistory-read))
		if big {
			whole = false
			return
		}
		if !ok {
			return
		}
		read += len(data)
		for _, line := range strings.Split(string(data), "\n") {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "$include"); ok {
				next := fsx.ExpandFrom(strings.TrimSpace(rest), env)
				if !filepath.IsAbs(next) {
					next = filepath.Join(filepath.Dir(path), next)
				}
				include(next, level+1)
				continue
			}
			text.WriteString(line)
			text.WriteByte('\n')
		}
	}
	for _, path := range files {
		include(path, 0)
	}
	inputrcs.Lock()
	inputrcs.key, inputrcs.text, inputrcs.whole = key.String(), text.String(), whole
	inputrcs.Unlock()
	return text.String(), whole
}

// Shell builtins and keywords that alter working directory, environment, aliases, functions, or execution state for subsequent commands.
var settling = strs.Set("cd", "pushd", "popd", "alias", "unalias", "function", "source", ".", "eval", "set", "export", "declare", "typeset",
	"local", "readonly", "shopt", "setopt", "unsetopt", "enable", "hash", "unset", "builtin", "exec", "trap", "bind", "bindkey", "complete",
	"history", "fc", "umask", "read", "mapfile", "readarray", "getopts", "let", "shift", "dirs", "zle", "autoload", "emulate", "stty")

// sideEffectFree reports whether text contains no commands that alter directory, variables, aliases, functions, sourced state, or shell options.
func Inert(text string) bool {
	if strings.ContainsAny(text, "=()`$") {
		return false
	}
	for _, words := range strings.FieldsFunc(text, func(r rune) bool { return strings.ContainsRune("\n;&|{}", r) }) {
		fields := strings.Fields(words)
		// Keywords, and the wrappers the shell package's table reads as running their next word as a command.
		for len(fields) > 0 && (strs.Set("if", "then", "else", "elif", "do", "while", "until", "!")[fields[0]] || shell.Prefix(fields[0])) {
			fields = fields[1:]
		}
		if len(fields) > 0 && settling[strings.ToLower(fields[0])] {
			return false
		}
	}
	return true
}

// pagerFragments yields suffixes starting at each token boundary where a command can begin after an interactive program consumes earlier bytes.
func Resumes(line string) []string {
	var out []string
	for i := 1; i < len(line); i++ {
		if !resumable(line[i]) {
			continue
		}
		end := i
		for end < len(line) && end-i < 64 && !strings.ContainsRune(" \t\n;&|<>(){}`'\"", rune(line[end])) {
			end++
		}
		name := commandName(line[i:end])
		if readNames[name] || isShell(name) || pythons().MatchString(name) || name == "xargs" || name == "crontab" || name == "at" || name == "batch" {
			out = append(out, line[i:])
		}
	}
	return out
}

// isWordStart reports whether index i in text begins a shell command token.
func resumable(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '.' || c == '/' || c == '\\' || c == '_'
}
