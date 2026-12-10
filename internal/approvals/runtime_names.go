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

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Whether text names icebath's own program, for text sent to a process whose line editing the floor can't follow: a line may then run as
// any text an edit makes of what was sent, so text that names the program is refused. And what the floor reads of the process beside the
// text: the names a completion may finish as, the history it may recall, the key bindings its line editor reads, and where a line a
// program reading the terminal ate the start of runs from

// Most bytes of one history file or inputrc the floor reads, past which it is read as one that names the program
const maxHistory = 16 << 20

// Lines of the history files the floor reads as commands, the newest, past which an older line counts when it holds a name of the program
const maxHistoryLines = 1 << 17

// Most bytes of the lines of all the history files the floor reads for one recall
const maxHistories = 64 << 20

// Most inputrc files one $include chain reads
const maxIncludes = 8

// Text as the system compares names: case folded where its file systems ignore case
func folded(text string) string {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(text)
	}
	return text
}

// Whether a text sent to a process names icebath's own program, the folder holding it, its process, the service that runs it or its package,
// in a spelling the floor reads: a word that, spelled, is one of them or a folder holding one other than the root of a file system or a home,
// read from cwd and the process's own folder; a relative word whose path ends where the program's does, or its folder's in two parts or
// more, which some folder makes them; this process's id, $PPID, its group or a name a kill picks it by; its unit; its package in any spec.
// cut also counts text that holds one of those names anywhere as a whole name, not inside a longer word or path, for a line an edit the
// floor can't follow may cut down to one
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

// Whether a word of the text, each command's words, its redirections' targets, its here-strings and the code of its substitutions, names
// the program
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

// Whether one spelling of a word names the program, an option's or an assignment's value read too
func (rd *reading) namesWord(w *walk, s spelling) bool {
	candidates := []string{s.text}
	if _, value, ok := strings.Cut(s.text, "="); ok {
		candidates = append(candidates, value)
	}
	for _, text := range candidates {
		if text == "" {
			continue
		}
		// A package is named by a word that is no path, which the path reading below reads
		if namesProcess(text) || namesUnit(text) || !strings.ContainsAny(text, `/\`) && specNames(text) {
			return true
		}
		path := native(text)
		if wildcards(path) {
			// A pattern of wildcards alone names every file, so none of them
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

// Whether every part of a path is wildcards alone
func wildcards(path string) bool {
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' })
	return len(parts) > 0 && !slices.ContainsFunc(parts, func(part string) bool { return strings.Trim(part, "*?[]!.") != "" })
}

// Whether a path names the program: it, a link or bind mount of it, the unit file of its service, or a folder holding one, but not the root
// of a file system or a home folder, which hold everything a command names
func namesPath(path string) bool {
	return protects(path) && !commonFolder(path)
}

// Whether the path is the root of a file system or a home folder of the user or of the profile's commands
func commonFolder(path string) bool {
	key := canonical(path)
	if key == "" || filepath.Dir(key) == key {
		return true
	}
	return slices.ContainsFunc(homes(), func(home string) bool { return home != "" && canonical(home) == key })
}

// Home folders a command may name: the user's, HOME as this process has it, and ICEBATH_REAL_HOME
func homes() []string {
	home, _ := os.UserHomeDir()
	return unique(slices.DeleteFunc([]string{home, os.Getenv("HOME"), os.Getenv("ICEBATH_REAL_HOME")}, func(h string) bool { return h == "" }))
}

// Whether a pattern made whole matches the program, the unit file or a folder above one as it is spelled, other than the root of a file
// system or a home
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

// Whether a word names this process: its id, its id or group as kill -- reads a negative one, or a name a kill picks it by, a pattern of one
// that is not only wildcards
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

// Whether a word names the service that runs this process: its unit, the unit without .service, the windows service, the launchd property
// list
func namesUnit(text string) bool {
	sup := supervision()
	if sup.Name == "" {
		return false
	}
	base := filepath.Base(text)
	trimmed := strings.TrimSuffix(sup.Name, ".service")
	return text == sup.Name || text == trimmed || base == sup.Name || base == sup.Name+".plist" || strings.EqualFold(text, sup.Name)
}

// Whether a relative path may name the program or the folder holding it from some folder: its parts, past any leading . and .., are the
// last parts of the program's path, or of its folder's two parts or more, a pattern matching each, not every part a wildcard alone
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

// Names the program goes by in text, read once for the program: its path as it runs and as the floor compares it, its folder's, its file
// name without .exe, the unit of its service, and the packages it is held under
var named struct {
	sync.Mutex
	of    string
	names []string
}

// Names the program goes by in text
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

// Whether text holds a name of the program anywhere as a whole name, not inside a longer word or path, its process id as a whole number, or
// $PPID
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

// Whether the text from start to end stands as a name of its own: no character of a name before it, and after it none, nor a separator that
// goes on into a longer path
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

// This process's id as a whole number in text
var pidWord = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?:^|[^0-9])` + strconv.Itoa(os.Getpid()) + `(?:[^0-9]|$)`)
})

// Words a shell's completion may finish a word as that name icebath's program, its process, its service or its package: this process's
// id, the names a kill picks it by, its unit, its packages, a variable of the profile's commands whose value names the program or a folder
// holding it, and ~user of a home holding it. A file a completion finishes is read by the floor from the pattern of the word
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

// The history a process may recall that the floor never saw: the lines of the history files of the profile's shells and interpreters,
// oldest first, each once, the ones that name the program wherever they stand, and whether one of them run as it is acts on the program
type LoadedHistory struct {
	Lines, Named []string
	Acts         bool
}

// What the floor read of one history file as it stood: its size and time, and the lines it holds
type historyFile struct {
	size  int64
	mod   time.Time
	lines []string
}

// What the lines of the history come to read from one folder: the ones that name the program and whether one acts on it
type historyVerdict struct {
	named []string
	acts  bool
}

// History files read, by path, and what the lines read last came to, for the profile and the folder they were read from
var histories struct {
	sync.Mutex
	files   map[string]*historyFile
	profile string
	cwd     string
	lines   []string
	verdict historyVerdict
}

// Most history files the floor keeps what it read of
const maxHistoryFiles = 256

// History files the shells and interpreters of the profile's commands keep, a recall of which may bring back a line the floor never saw:
// each of bash, zsh, ksh, csh, fish, PowerShell, python, node, sqlite, psql, mysql, irb, redis and gdb in the homes the commands may have,
// the file HISTFILE names, and the files given, such as one a line had the shell read with history -r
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

// The history the profile's shells and interpreters keep, and the files given, as a recall in a process started in cwd may bring it back.
// A file larger than the floor reads, or past the lines it reads as commands, counts as acting on the program when it holds one of its
// names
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
			// More history than the floor reads in all, which it can't tell holds no act on the program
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

// What the lines come to read from the folder: the ones that name the program and whether one acts on it, kept while the same lines are
// read again for the profile from the folder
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

// The commands of a history file, oldest first, read again only when it changed: plain lines, bash's with its timestamps left out, zsh's
// extended lines with their stamps left out and metafied bytes read back, fish's cmd entries, PowerShell's and zsh's continued lines joined,
// and the \040 of psql and mysql read as a blank. false when the file can't be read whole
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

// Escapes psql and mysql write in their history
var octalEscape = regexp.MustCompile(`\\([0-7]{3})`)

// The commands of the text of a history file by its format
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
		// A line ended by a backslash, zsh's, or a backtick, PowerShell's, goes on in the next
		for (strings.HasSuffix(line, `\`) || strings.HasSuffix(line, "`")) && i+1 < len(raw) && !fish {
			i++
			line = line[:len(line)-1] + "\n" + raw[i]
		}
		if strings.Contains(path, "psql") || strings.Contains(path, "mysql") {
			line = octalEscape.ReplaceAllStringFunc(line, func(m string) string {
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

// The bytes zsh wrote metafied read back: a 0x83 marks the byte after it xor 32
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

// Inputrc files read, by the files of the chain and their state
var inputrcs struct {
	sync.Mutex
	key, text string
	whole     bool
}

// The key bindings readline reads at its start in a shell of the profile's commands: the file INPUTRC names, otherwise ~/.inputrc of each
// home the commands may have, otherwise /etc/inputrc, each $include put in its place. false when a file is larger than the floor reads or
// includes more files than it follows, which may bind any key to anything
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
			key.WriteString(path + "\x00" + strconv.FormatInt(info.Size(), 10) + "\x00" + info.ModTime().String() + "\x00")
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
			text.WriteString(line + "\n")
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

// Builtins and keywords whose run changes how the shell reads a later command: where it stands, what its variables, aliases and functions
// are, what it has run from a file, and what it takes its words to be
var settling = strs.Set("cd", "pushd", "popd", "alias", "unalias", "function", "source", ".", "eval", "set", "export", "declare", "typeset",
	"local", "readonly", "shopt", "setopt", "unsetopt", "enable", "hash", "unset", "builtin", "exec", "trap", "bind", "bindkey", "complete",
	"history", "fc", "umask", "read", "mapfile", "readarray", "getopts", "let", "shift", "dirs", "zle", "autoload", "emulate", "stty")

// Whether running the text in a shell leaves nothing a later command of it reads differently: no command of it moves the shell, sets a
// variable, an alias or a function, sources code or changes an option, so a command after it reads as it would alone
func Inert(text string) bool {
	if strings.ContainsAny(text, "=()`$") {
		return false
	}
	for _, words := range strings.FieldsFunc(text, func(r rune) bool { return strings.ContainsRune("\n;&|{}", r) }) {
		fields := strings.Fields(words)
		for len(fields) > 0 && strs.Set("if", "then", "else", "elif", "do", "while", "until", "!", "time", "command", "sudo", "nohup")[fields[0]] {
			fields = fields[1:]
		}
		if len(fields) > 0 && settling[strings.ToLower(fields[0])] {
			return false
		}
	}
	return true
}

// What a line runs as once a program that read the terminal ate its start: the line from each place inside it where a command the floor
// reads begins, such as rm after the q that quits a pager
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
		if readNames[name] || pythons.MatchString(name) || name == "xargs" || name == "crontab" || name == "at" || name == "batch" {
			out = append(out, line[i:])
		}
	}
	return out
}

// Whether a command word may start at the byte
func resumable(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '.' || c == '/' || c == '\\' || c == '_'
}
