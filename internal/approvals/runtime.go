package approvals

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/internal/config"
	installer "github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Deleting, replacing, stopping or uninstalling icebath's own program through the shell: every command of the line read wherever it starts,
// through the wrappers, shells, evals and scripts that run it, each word as the shell spells it, a relative word read from every folder an
// earlier cd, pushd or popd of the line may have moved the shell to

var (
	// Separators between the commands of a line, kept, as how a cd is joined to the command after it decides where that command runs
	runtimeSeparators = regexp.MustCompile(`\n|&&|\|\||[;|]`)
	// Words before a command that run the rest of the words as a command of their own, where the lexer could not read the line
	runtimePrefixes = strs.Set("sudo", "command", "nohup", "exec", "env", "nice", "time")
	posixDrive      = regexp.MustCompile(`^/(?:(mnt)/)?([a-zA-Z])/([^\n]+)\n?$`)
	// A # that starts a comment, which can hide the separators around a cd
	runtimeComment = regexp.MustCompile(`(?:^|[` + strs.SpaceClass + `;&|()])#`)
	// HOME named anywhere in the line, so a ~ a cd goes to may not be the home the profile's commands get
	homeNamed = regexp.MustCompile(`\bHOME\b`)
	// Names of the shell's own commands that move it
	directoryWords = regexp.MustCompile(`cd|pushd|popd`)
	// cmd's own options of cd, such as /d
	driveOption = regexp.MustCompile(`^/[A-Za-z]$`)
)

const (
	// Most folders the walk keeps as where a command may run: past it the folder only the shell knows and the newest half
	maxCwds = 8
	// Levels of command strings, scripts, substitutions, functions and aliases read inside one another, past which what would run is unread
	maxDepth = 3
	// Spellings one word is read as, past which the rest are unread
	maxSpellings = 1024
	// Levels of braces read inside one another
	maxBraces = 8
	// Bytes of a script, or of a file a substitution prints, that are read: a larger one is unread
	maxScript = 1 << 20
)

// What a command does to icebath's own program, as the refusal names it
const (
	// Deleted
	runtimeTarget = "this runtime's own icebath binary"
	// Moved, overwritten, hard linked or made unrunnable
	runtimeReplaced = "this runtime's own icebath binary through a move, overwrite, link or permission change"
	// Its process killed, or the service that runs it stopped, disabled or edited
	runtimeStopped = "this runtime's own icebath process or the service that runs it"
	// Removed or replaced by the package manager that installed it
	runtimeUninstalled = "this runtime's own icebath binary through the package manager that installed it"
	// Reached, for all the floor can tell, by a command it can't read whole: code nested deeper, a script or list larger, or a word with more
	// spellings than it reads, or a file or lock a package manager installs into the program's tree from that it can't read
	runtimeUnread = "this runtime's own icebath binary, for all icebath can tell, by a command it can't read whole"
)

// What the refusal of an act on icebath's own program says, the rule a dry run names and what it tells of it
func runtimeVerdict(target string) (description, rule, detail string) {
	switch target {
	case runtimeUnread:
		return "a command that may delete, replace or stop " + runtimeUnread, "may reach " + runtimeUnread,
			"It runs code, a script, a list of words or an install source larger or more deeply nested than the floor reads whole, so it may " +
				"delete, replace or stop icebath's own program, which is always blocked. Run it in smaller pieces the floor can read."
	case runtimeReplaced:
		return "a move, overwrite, link or permission change of " + runtimeTarget, "replaces " + runtimeTarget,
			"It moves, overwrites, links or changes the permissions of icebath's own program, which is always blocked."
	case runtimeStopped:
		return "a stop of " + runtimeStopped, "stops " + runtimeStopped,
			"It kills icebath's own process or stops, disables or changes the service that runs it, which is always blocked."
	case runtimeUninstalled:
		return "a package manager removal or replacement of " + runtimeTarget, "uninstalls " + runtimeTarget,
			"It has the package manager that installed icebath remove or replace its program, which is always blocked."
	}
	return "recursive/any delete targeting " + runtimeTarget, "deletes " + runtimeTarget, "It deletes icebath's own program, which is always blocked."
}

// Path as windows spells it, for a path a shell there may write the git bash or WSL way, /c/x or /mnt/c/x, or with forward slashes. As it
// is on other systems
func native(path string) string {
	if runtime.GOOS != "windows" {
		return path
	}
	if m := posixDrive.FindStringSubmatch(path); m != nil {
		path = m[2] + `:\` + m[3]
	}
	return strings.ReplaceAll(path, "/", `\`)
}

// One form of a path for comparing with icebath's own program: made whole against the process's folder, links followed, and case folded
// where the system ignores it, the same way the file tools fold it
func canonical(path string) string {
	if path == "" {
		return ""
	}
	return fsx.Fold(fsx.Resolved(path))
}

// Program icebath runs from, in its canonical form
var program = func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return canonical(exe)
}()

// Whether either path is the other or lies under it
func overlap(a, b string) bool {
	return a != "" && b != "" && (fsx.Within(a, b) || fsx.Within(b, a))
}

// A path the floor keeps from every command: in its canonical form, and as found on the disk, itself then each folder above it, so a hard
// link, a bind mount or another spelling of the path or of a folder above it names it too
type guarded struct {
	path  string
	files []os.FileInfo
}

// The paths the floor keeps, read again when program or the service that runs it changes
var guards struct {
	sync.Mutex
	of  string
	sup installer.Supervisor
	all []guarded
}

// The service that runs this process
var supervision = installer.Supervised

// icebath's program and the unit file of the service that runs it, each with the files of it and of every folder above it
func guardedPaths() []guarded {
	guards.Lock()
	defer guards.Unlock()
	sup := supervision()
	if guards.all != nil && guards.of == program && guards.sup == sup {
		return guards.all
	}
	all := []guarded{}
	for _, path := range slices.Concat([]string{program}, unitFiles()) {
		if path == "" {
			continue
		}
		g := guarded{path: canonical(path)}
		for dir := path; ; dir = filepath.Dir(dir) {
			if info, err := os.Stat(dir); err == nil {
				g.files = append(g.files, info)
			}
			if filepath.Dir(dir) == dir {
				break
			}
		}
		all = append(all, g)
	}
	guards.of, guards.sup, guards.all = program, sup, all
	return all
}

// Files that define the service running this process: a systemd unit and its drop-in folder, a launchd job's property list, the folder of
// a runit service. None when nothing runs it or it runs as a windows service, which keeps no file of its own
func unitFiles() []string {
	sup := supervision()
	if sup.Name == "" {
		return nil
	}
	home, _ := os.UserHomeDir()
	var candidates []string
	switch sup.Kind {
	case installer.Systemd:
		dirs := []string{"/etc/systemd/system", "/run/systemd/system", "/usr/local/lib/systemd/system", "/usr/lib/systemd/system", "/lib/systemd/system"}
		if sup.Scope == "user" {
			settings := cmp.Or(os.Getenv("XDG_CONFIG_HOME"), filepath.Join(home, ".config"))
			dirs = []string{filepath.Join(settings, "systemd", "user"), filepath.Join(home, ".local", "share", "systemd", "user"), "/etc/systemd/user",
				"/usr/local/lib/systemd/user", "/usr/lib/systemd/user", "/lib/systemd/user"}
		}
		for _, dir := range dirs {
			candidates = append(candidates, filepath.Join(dir, sup.Name), filepath.Join(dir, sup.Name+".d"))
		}
	case installer.Launchd:
		for _, dir := range []string{filepath.Join(home, "Library", "LaunchAgents"), "/Library/LaunchAgents", "/Library/LaunchDaemons"} {
			candidates = append(candidates, filepath.Join(dir, sup.Name+".plist"))
		}
	case installer.Runit:
		if sup.Scope != "" {
			candidates = append(candidates, filepath.Join(sup.Scope, sup.Name))
		}
	}
	var found []string
	for _, path := range candidates {
		if _, err := os.Lstat(path); err == nil {
			found = append(found, path)
		}
	}
	return found
}

// Whether the path, made whole against the process's folder, is icebath's own program, the unit file of the service that runs it, a folder
// holding one or a path inside a guarded folder: through its links, in any case where the system ignores case, and through a hard link or
// bind mount of any of them
func protects(path string) bool {
	if path == "" {
		return false
	}
	if abs, err := filepath.Abs(path); err == nil && !filepath.IsAbs(path) {
		path = abs
	}
	all := guardedPaths()
	key := canonical(path)
	for _, g := range all {
		if overlap(key, g.path) {
			return true
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	for _, g := range all {
		if slices.ContainsFunc(g.files, func(f os.FileInfo) bool { return os.SameFile(f, info) }) {
			return true
		}
	}
	// A path inside a guarded folder, reached through another spelling of a folder above it
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if above, err := os.Stat(dir); err == nil {
			for _, g := range all {
				if len(g.files) > 0 && g.files[0].IsDir() && os.SameFile(g.files[0], above) {
					return true
				}
			}
		}
		if filepath.Dir(dir) == dir {
			return false
		}
	}
}

// Whether a path of this machine is icebath's own program, the unit file of the service that runs it, or a folder holding one, through its
// links, its case and any hard link or bind mount: what no tool may write, move or delete. A relative path is read from the process's folder
func Protects(path string) bool {
	return protects(path)
}

// Whether windows reads the path from the root of a drive it does not name, \x or /x. Never on other systems, where such a path is absolute
func rooted(path string) bool {
	return runtime.GOOS == "windows" && path != "" && (path[0] == '\\' || path[0] == '/') && !filepath.IsAbs(path)
}

// Whether the path is read from the folder the shell is in
func relative(path string) bool {
	return path != "" && !filepath.IsAbs(path) && !rooted(path)
}

// Folder a cd target names from the folder, cleaned as cd reads it: an absolute target as it is, on windows one rooted without a drive on
// the drive of the folder. Empty for an empty target and for a relative one from a folder only the shell knows
func toward(cwd, target string) string {
	switch {
	case target == "":
		return ""
	case filepath.IsAbs(target):
		return filepath.Clean(target)
	case rooted(target):
		return filepath.Clean(filepath.VolumeName(cwd) + target)
	case cwd == "":
		return ""
	}
	return filepath.Join(cwd, target)
}

// Path a word of a command names from the folder, as the system reads it: under the folder, its .. left for the links to decide, on windows
// one rooted without a drive on the drive of the folder. The word alone for no folder, which the process's own folder then reads
func under(base, path string) string {
	switch {
	case base == "" || filepath.IsAbs(path):
		return path
	case rooted(path):
		return filepath.VolumeName(base) + path
	}
	return strings.TrimRight(base, "/"+string(filepath.Separator)) + string(filepath.Separator) + path
}

// Variable of the environment the profile's commands run in, read once something asks: the home the terminal gives them and the user's
// own beside it in ICEBATH_REAL_HOME, otherwise the profile's own variables
func commandEnv(cfg *config.Config) func(string) string {
	homes := sync.OnceValue(func() [2]string {
		env := cfg.Environ()
		return [2]string{terminal.SubprocessHome(cfg, env), terminal.RealHome(cfg, env)}
	})
	return func(name string) string {
		switch {
		case name == "HOME" && homes()[0] != "":
			return homes()[0]
		case name == "ICEBATH_REAL_HOME" && homes()[1] != "":
			return homes()[1]
		}
		return cfg.Getenv(name)
	}
}

// Variables a part of a command sets for the parts after it, such as X=dir or export X=dir. nil for a part that does anything else
func assignments(words []string) map[string]string {
	if len(words) > 0 && declarers[words[0]] {
		words = words[1:]
	}
	if len(words) == 0 {
		return nil
	}
	out := map[string]string{}
	for _, word := range words {
		if !shell.Assigns(word) {
			return nil
		}
		name, value, _ := strings.Cut(word, "=")
		out[name] = value
	}
	return out
}

// Builtins that set the variables named after them
var declarers = strs.Set("export", "readonly", "declare", "typeset", "local")

// Words of the command a part runs, the prefix words that run the rest and the assignments before it left out
func unprefixed(words []string) []string {
	for len(words) > 0 && (runtimePrefixes[words[0]] || !strings.HasPrefix(words[0], "-") && !strings.HasPrefix(words[0], "/") &&
		shell.Assigns(words[0])) {
		words = words[1:]
	}
	return words
}

// Whether the part is the shell's own cd, pushd or popd, which moves the shell: sudo cd, env cd, FOO=1 cd and /usr/bin/cd run something
// else, and so does CD outside windows
func moves(words []string) bool {
	name := words[0]
	if runtime.GOOS == "windows" {
		name = strings.ToLower(name)
	}
	return name == "cd" || name == "pushd" || name == "popd"
}

// Whether the text names cd, pushd or popd on its own, not inside a longer name or a path, as builtin cd, { cd ..; } or eval 'cd ..' do
func mentionsDirectoryChange(text string) bool {
	for _, at := range directoryWords.FindAllStringIndex(text, -1) {
		before, _ := utf8.DecodeLastRuneInString(text[:at[0]])
		after, _ := utf8.DecodeRuneInString(text[at[1]:])
		if !pathRune(before) && !pathRune(after) {
			return true
		}
	}
	return false
}

// Whether the character can be part of a name or a path: a letter, a digit, _, ., / or -
func pathRune(r rune) bool {
	return r != utf8.RuneError && (unicode.IsLetter(r) || unicode.IsNumber(r) || strings.ContainsRune("_./-", r))
}

// Where a cd, pushd or popd moves the shell
type change struct {
	// Folder, absolute or from the shell's own, empty when only the shell knows it
	target string
	// Folder a target only the shell expands likely names, from the variables known, read beside the folder only the shell knows. None
	// when nothing can be guessed
	guess string
	// At most one operand and no option bash may refuse: the shell moves when the target can be entered
	plain bool
	// -P: the shell follows the links, so a later .. may leave the path the walk keeps, and the folder only the shell knows is kept too
	physical bool
}

// Where the words of a cd, pushd or popd move the shell. Only the shell knows for popd, a pushd that rotates the stack or stays, cd -, a word
// after --, a target whose quotes survived the split, a target the shell globs or substitutes into, and a ~ that may not be the home, a
// target whose only expansions are variables guessed from the variables known. A bare cd goes home
func directoryChange(words []string, segment string, homeKnown bool, getenv func(string) string) change {
	name := strings.ToLower(words[0])
	if name == "popd" {
		return change{}
	}
	if name == "pushd" && (len(words) != 2 || words[1] == "" || strings.HasPrefix(words[1], "+") || strings.HasPrefix(words[1], "-")) {
		return change{}
	}
	var options, operands []string
	for _, word := range words[1:] {
		switch {
		case word == "-" || word == "--":
			return change{}
		case strings.HasPrefix(word, "-") && len(operands) == 0:
			options = append(options, word)
		case runtime.GOOS == "windows" && driveOption.MatchString(word):
			options = append(options, word)
		default:
			operands = append(operands, word)
		}
	}
	target := "~"
	if len(operands) > 0 {
		target = operands[0]
	}
	if strings.ContainsAny(target, `'"`+"`%*?[") {
		return change{}
	}
	if strings.Contains(target, "$") {
		return change{guess: guessed(target, getenv)}
	}
	expanded := fsx.ExpandFrom(target, getenv)
	if strings.HasPrefix(target, "~") {
		switch {
		case strings.HasPrefix(expanded, "~") || strings.ContainsAny(segment, `"'\`):
			// ~+, ~-, a user the home of which is not known, or a ~ quoted or escaped, which names a folder called ~
			return change{}
		case !homeKnown:
			return change{guess: native(expanded)}
		}
	}
	return change{target: native(expanded), plain: len(operands) <= 1 && !slices.ContainsFunc(options, func(o string) bool { return o != "-L" }),
		physical: slices.ContainsFunc(options, func(o string) bool { return strings.HasPrefix(o, "-") && strings.Contains(o, "P") })}
}

// Folder a cd target names once the variables known are put in, none when one of them is not known or what is left still needs the shell
func guessed(target string, getenv func(string) string) string {
	missing := false
	expanded := os.Expand(fsx.ExpandFrom(target, getenv), func(name string) string {
		value := getenv(name)
		missing = missing || value == ""
		return value
	})
	if missing || expanded == "" || strings.ContainsAny(expanded, "$`(") {
		return ""
	}
	return native(expanded)
}

// Folders the shell may be in as the walk goes over the commands of a line, "" standing for the folder only the shell knows
type walk struct {
	// Where the command at hand may run, and every folder seen since its and-or list began: a failure anywhere in an && chain skips the rest
	// of it, and a later ||, ; or newline command then runs wherever the shell had got to
	cwds, seen []string
	// Folders a word relative to the folder only the shell knows is read from: the one the walk started in and the process's own
	unknown []string
	// Every command of the list surely succeeded, and a || earlier in the list can skip a later cd
	certain, or bool
	// Nothing ran yet that could make or remove a folder
	trusted bool
	// CDPATH makes a relative cd target unknowable, and a comment can hide the separators around a cd
	cdpath, commented bool
	// Separator before the command at hand
	joiner string
	// What the command before a | prints into it, nil after any other separator
	piped *printed
}

// Walk that starts in the folder, the process's own when empty
func walkFrom(cwd string) *walk {
	process, err := os.Getwd()
	if err != nil {
		process = ""
	}
	if cwd != "" {
		if abs, err := filepath.Abs(cwd); err == nil {
			cwd = abs
		}
	}
	first := cmp.Or(cwd, process)
	unknown := unique(slices.DeleteFunc([]string{first, process}, func(dir string) bool { return dir == "" }))
	if len(unknown) == 0 {
		unknown = []string{""}
	}
	return &walk{cwds: []string{first}, seen: []string{first}, unknown: unknown, certain: true, trusted: true}
}

// Walk of a command string run from where this one is, such as the code of sh -c or eval: it starts in every folder the shell may be in
func (w *walk) nested(text string) *walk {
	return &walk{cwds: slices.Clone(w.cwds), seen: slices.Clone(w.cwds), unknown: w.unknown, certain: true, trusted: w.trusted, cdpath: w.cdpath,
		commented: runtimeComment.MatchString(text)}
}

// Folders the shell may be in once the change ran, and whether it surely moved
func (w *walk) after(c change) ([]string, bool) {
	moved := make([]string, 0, 2*len(w.cwds)+1)
	for _, cwd := range w.cwds {
		moved = append(moved, toward(cwd, c.target))
	}
	if c.guess != "" {
		for _, cwd := range w.cwds {
			if guess := toward(cwd, c.guess); guess != "" {
				moved = append(moved, guess)
			}
		}
	}
	if c.physical {
		moved = append(moved, "")
	}
	if w.cdpath && (relative(c.target) || relative(c.guess)) {
		return capped(slices.Concat(w.cwds, moved, []string{""})), false
	}
	reachable := moved
	if w.trusted {
		// Nothing ran yet that could make a folder, so a cd into one that is not there fails and leaves the shell where it was, which the
		// list already holds. When none can be entered from here the shell may still be elsewhere, so the folder only it knows stays
		reachable = slices.DeleteFunc(slices.Clone(moved), func(dir string) bool { return dir != "" && !enterable(dir) })
		if len(reachable) == 0 {
			reachable = []string{""}
		}
	}
	if w.or || w.commented {
		return capped(slices.Concat(w.cwds, reachable)), false
	}
	certain := w.trusted && c.plain && len(moved) > 0 && !slices.Contains(moved, "") && slices.Equal(reachable, moved)
	return capped(reachable), certain
}

// Moves the walk past a command, after it the folders the shell may then be in and whether the command surely did what moved it there
func (w *walk) step(after []string, certain bool, joiner string) {
	w.certain = w.certain && certain
	w.seen = capped(slices.Concat(w.seen, after))
	switch joiner {
	case "&&", "|":
		w.cwds = after
	case "||":
		w.cwds = w.seen
		w.or = true
	default:
		if w.certain {
			w.cwds = after
		} else {
			w.cwds = w.seen
		}
		w.seen, w.certain, w.or = w.cwds, true, false
	}
	w.joiner = joiner
}

// Folders the shell may be in, the folder only the shell knows read as the folders the walk started from
func (w *walk) bases() []string {
	var out []string
	for _, cwd := range w.cwds {
		if cwd == "" {
			out = append(out, w.unknown...)
		} else {
			out = append(out, cwd)
		}
	}
	return unique(out)
}

// Folders without repeats in their order, past maxCwds the folder only the shell knows and the newest half
func capped(cwds []string) []string {
	kept := unique(cwds)
	if len(kept) <= maxCwds {
		return kept
	}
	return unique(slices.Concat([]string{""}, kept[len(kept)-maxCwds/2:]))
}

// Folders with each one kept once, at its first place
func unique(dirs []string) []string {
	out := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		if !slices.Contains(out, dir) {
			out = append(out, dir)
		}
	}
	return out
}

// One command of a line and the separator after it, empty for the last
type linePart struct{ segment, joiner string }

// Commands of a line with the separators between them
func lineParts(command string) []linePart {
	var parts []linePart
	at := 0
	for _, separator := range runtimeSeparators.FindAllStringIndex(command, -1) {
		parts = append(parts, linePart{command[at:separator[0]], command[separator[0]:separator[1]]})
		at = separator[1]
	}
	return append(parts, linePart{command[at:], ""})
}

// What of icebath's own program the command would delete, replace, stop or uninstall, empty when nothing: its words spelled as the shell of
// the profile's commands spells them, with the variables, functions and aliases the command sets before them, a relative word read from
// every folder the shell may be in by then. The shell starts in cwd, the process's own folder when empty. A line too complex for the lexer's
// budget is read part by part by its words alone, each word read as the start of a command, and a command one of the floor's bounds keeps
// it from reading whole is runtimeUnread
func deletesRuntime(cfg *config.Config, command, cwd string) string {
	if strings.TrimSpace(command) == "" || program == "" {
		return ""
	}
	env := commandEnv(cfg)
	read := func(l shell.Lexer, coarse bool) string {
		rd := newReading(l, coarse, env, command)
		w := walkFrom(cwd)
		w.cdpath = strings.Contains(command, "CDPATH") || env("CDPATH") != ""
		w.commented = runtimeComment.MatchString(command)
		if found := rd.line(w, command, 0); found != "" {
			return found
		}
		// What a bound of the reading left unread counts only when it names the program: in the command, in a file it reads, or in code
		// handed to a program the floor can't read
		if rd.unread && (rd.naming || unreadNames(cfg, cwd, command) || slices.ContainsFunc(rd.bigFiles, func(path string) bool {
			return bigNames(path, maxBig)
		})) {
			return runtimeUnread
		}
		return ""
	}
	l := shell.New(command)
	found := ""
	if err := l.Run(func() { found = read(l, false) }); err != nil {
		found = read(shell.Lexer{}, true)
	}
	return found
}

// Most bytes of a file larger than the floor reads whole that it reads for a name of the program, past which the file counts as naming it
const maxBig = 64 << 20

// Most words one brace expression of a command left unread is read out to for a name of the program, past which it counts as naming it
const maxBraced = 1 << 20

// Whether a command the floor left part of unread names the program: in any spelling its words have, in its text as a whole name, with the
// quotes a shell takes off taken off, or in any word its braces expand to
func unreadNames(cfg *config.Config, cwd, command string) bool {
	return NamesRuntime(cfg, cwd, true, command) || holdsName(unquoted(command)) || bracedNames(command)
}

// Whether a word some brace expression of the text expands to holds a name of the program, the expressions read out a word at a time up to
// maxBraced, past which it counts as one
func bracedNames(text string) bool {
	if !strings.Contains(text, "{") {
		return false
	}
	count := 0
	var walk func(word string, level int) bool
	walk = func(word string, level int) bool {
		open, end, items := braceAt(word)
		if open < 0 {
			count++
			return holdsName(word) || holdsName(unquoted(word))
		}
		if level > maxBraces*4 {
			return true
		}
		for _, item := range items {
			if count > maxBraced {
				return true
			}
			if walk(word[:open]+item+word[end+1:], level+1) {
				return true
			}
		}
		return false
	}
	for _, field := range strings.FieldsFunc(text, func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune(`;&|()<>'"`+"`", r) }) {
		if strings.Contains(field, "{") && walk(field, 0) {
			return true
		}
	}
	return false
}

// A reading of the command for the floor
func newReading(l shell.Lexer, coarse bool, env func(string) string, command string) *reading {
	return &reading{l: l, coarse: coarse, env: env, set: map[string]string{}, lists: map[string][]string{}, listsCut: map[string]bool{},
		functions: map[string]string{}, aliases: map[string]string{}, homeKnown: !homeNamed.MatchString(command), written: map[string]*string{}}
}

// One reading of a command line for the floor
type reading struct {
	l shell.Lexer
	// The lexer ran out of its budget, so each part is read by its words alone and no lexer is used
	coarse bool
	env    func(string) string
	// Variables the line sets for the commands after them, the words a for loop sets one to in turn, and whether the words of a list were
	// more than the reading reads
	set      map[string]string
	lists    map[string][]string
	listsCut map[string]bool
	// Functions the line defines, by name, with their bodies, and aliases with what they stand for
	functions, aliases map[string]string
	// Words a function the reading is in was called with, which $1, $@ and $* stand for
	params []string
	// HOME is not named in the line, so a ~ is the home of the profile's commands
	homeKnown bool
	// Folders the command at hand may run in, which pwd prints
	here []string
	// Shells the code at hand runs in below the one this process starts, as in sh -c or a script
	shells int
	// Times a bound of the reading left part of a word, a substitution or a listing unread, of them the times spell left spellings past
	// maxSpellings, and whether a command that acts on files, processes, services or packages, or runs code, was left unread by one
	cuts, truncations int
	unread            bool
	// Something left unread was found to name the program, such as code handed to an interpreter, and files too large to read whole
	naming   bool
	bigFiles []string
	// Files an earlier command of the line wrote, by their canonical path, with what it wrote, nil when the floor can't tell
	written map[string]*string
}

// Variable as the command at hand reads it: one the line set, the parent of the shell this process starts, which is this process, or the
// profile's
func (rd *reading) getenv(name string) string {
	if value, ok := rd.set[name]; ok {
		return value
	}
	if name == "PPID" && rd.shells == 0 {
		return strconv.Itoa(os.Getpid())
	}
	return rd.env(name)
}

// Values the variable may hold: each word of the list a for loop takes it through, otherwise the one it holds. A positional parameter holds
// the word a function or set gave it, and $@ and $* each of them and all of them joined
func (rd *reading) values(name string) []string {
	switch {
	case name == "@" || name == "*":
		if len(rd.params) == 0 {
			return []string{""}
		}
		return unique(append(slices.Clone(rd.params), strings.Join(rd.params, " ")))
	case name != "" && strings.Trim(name, "0123456789") == "":
		n, err := strconv.Atoi(name)
		if err != nil || n < 1 || n > len(rd.params) {
			return []string{""}
		}
		return []string{rd.params[n-1]}
	}
	if list, ok := rd.lists[name]; ok {
		if rd.listsCut[name] {
			rd.cuts++
		}
		return list
	}
	return []string{rd.getenv(name)}
}

// A function definition: name () or function name, then the compound command that is its body
var functionDefinition = regexp.MustCompile(`(?:^|[\s;&|(){}` + "`" + `])(?:function[ \t]+([A-Za-z_][A-Za-z0-9_.:-]*)(?:[ \t]*\(\s*\))?|` +
	`([A-Za-z_][A-Za-z0-9_.:-]*)[ \t]*\(\s*\))\s*[{(]`)

// Records the functions the text defines with their bodies, so a call of one reads its body, wherever in the text the call stands
func (rd *reading) define(text string) []string {
	if !strings.Contains(text, "(") && !strings.Contains(text, "function") {
		return nil
	}
	var bodies []string
	for _, m := range functionDefinition.FindAllStringSubmatchIndex(text, -1) {
		name := ""
		switch {
		case m[2] >= 0:
			name = text[m[2]:m[3]]
		case m[4] >= 0:
			name = text[m[4]:m[5]]
		}
		open := m[1] - 1
		end := closing(text, open)
		if name == "" || end < 0 {
			continue
		}
		if _, known := rd.functions[name]; !known {
			bodies = append(bodies, text[open+1:end])
		}
		rd.functions[name] = text[open+1 : end]
	}
	return bodies
}

// The act on icebath's own program the line does, read part by part as the walk goes, empty when none. A function it defines is read as
// run where it is defined, as a trap, a hook, command_not_found_handle or a later line may run it unnamed
func (rd *reading) line(w *walk, command string, depth int) string {
	// A backslash before a newline joins the lines into one, so a word split across them is one word
	command = shell.JoinContinuations(command)
	for _, body := range rd.define(command) {
		if found, _ := rd.inline(w, body, []string{}, depth); found != "" {
			return found
		}
	}
	for _, part := range lineParts(command) {
		segment := shell.ExpandANSIC(part.segment)
		raw, err := shell.SplitPunct(segment, "", false)
		if err != nil {
			raw = strings.Fields(segment)
		}
		if len(raw) == 0 || len(raw) == 1 && raw[0] == `\` {
			// After a | a newline or a lone \ still leaves the next command in the pipeline
			if w.joiner != "|" {
				w.joiner = part.joiner
			}
			continue
		}
		if assigned := assignments(raw); assigned != nil {
			for name, value := range assigned {
				rd.set[name] = rd.first(value, depth)
			}
		}
		if found := rd.assigned(w, raw, depth); found != "" {
			return found
		}
		if (raw[0] == "for" || raw[0] == "select") && len(raw) > 2 && raw[2] == "in" {
			var list []string
			before := rd.cuts
			for _, word := range raw[3:] {
				for _, s := range rd.spell(word, depth) {
					list = append(list, s.text)
				}
			}
			rd.lists[raw[1]], rd.listsCut[raw[1]] = list, rd.cuts > before
		}
		words := unprefixed(raw)
		if len(words) == 0 {
			// Assignments alone still run, so a || after them skips what follows
			w.trusted = false
			w.step(w.cwds, false, part.joiner)
			continue
		}
		// A cd in a pipeline runs in a subshell of its own
		cd := moves(raw) && w.joiner != "|" && part.joiner != "|"
		found, reached, more := rd.part(w, segment, raw, cd, depth)
		if found != "" {
			return found
		}
		if cd {
			c := directoryChange(raw, segment, rd.homeKnown, rd.getenv)
			// Another command shares the part, as after a &, so the cd may run in the background
			c.plain = c.plain && !more
			moved, certain := w.after(c)
			guesses := rd.destinations(w, raw)
			w.step(capped(slices.Concat(moved, guesses, reached)), certain && len(guesses) == 0 && len(reached) == 0, part.joiner)
		} else {
			// The command may have made or removed folders, and a cd the walk does not follow, as in builtin cd or { cd ..; }, may have
			// moved the shell to where it leads or to a folder only the shell knows
			w.trusted = false
			next := w.cwds
			if len(reached) > 0 || mentionsDirectoryChange(part.segment) {
				next = capped(slices.Concat(w.cwds, reached, []string{""}))
			}
			w.step(next, false, part.joiner)
		}
		if part.joiner != "|" {
			w.piped = nil
		}
	}
	return ""
}

// Folders a cd, pushd or popd whose target only the shell expands may lead to, its target spelled with the variables, parameter forms and
// substitutions the reading works out, from each folder the shell may be in
func (rd *reading) destinations(w *walk, words []string) []string {
	if len(words) < 2 || !moves(words) || strings.ToLower(words[0]) == "popd" {
		return nil
	}
	target := words[len(words)-1]
	if !strings.ContainsAny(target, "$`") {
		return nil
	}
	var out []string
	for _, s := range rd.spell(target, 0) {
		if s.text == "" || strings.HasPrefix(s.text, "-") {
			continue
		}
		for _, cwd := range w.cwds {
			if dir := toward(cwd, native(s.text)); dir != "" {
				out = append(out, dir)
			}
		}
	}
	return out
}

// Reads every command of the part, wherever it starts: after &, inside ( ), { }, $( ) and backquotes, after then, do, else and !. The first
// one that acts on icebath's own program is the answer. reached: where a cd among them that the walk does not follow, or the code of an eval
// or a sourced script, leaves the shell. more: the part runs more than one command
func (rd *reading) part(w *walk, segment string, raw []string, cd bool, depth int) (found string, reached []string, more bool) {
	piped := w.piped
	w.piped = nil
	rd.here = w.bases()
	if rd.coarse {
		return rd.coarsePart(w, segment, cd, piped, depth)
	}
	first := true
	for start := range rd.l.Starts(segment) {
		command := rd.l.CommandAt(segment, start)
		if command == "" || command[0] == '(' || command[0] == '{' {
			continue
		}
		top := first
		more = more || !first
		first = false
		var wrappers []int
		at := rd.l.WrapperEnd(command, 0, &wrappers)
		plain, err := shell.SplitPunct(command[at:], "", false)
		if err != nil {
			plain = strings.Fields(command[at:])
		}
		if len(plain) > 0 && moves(plain) {
			if top && cd {
				// The walk follows it
				continue
			}
			// A cd the walk does not follow, in a subshell, a pipeline, a group, after a &, or behind builtin or command: where it leads,
			// from every folder the shell may be in
			c := directoryChange(plain, command[at:], rd.homeKnown, rd.getenv)
			for _, cwd := range w.cwds {
				reached = append(reached, toward(cwd, c.target))
				if c.guess != "" {
					reached = append(reached, toward(cwd, c.guess))
				}
			}
			reached = append(reached, rd.destinations(w, plain)...)
			continue
		}
		words, writes, here := rd.tokens(command)
		if len(words) == 0 && len(writes) == 0 {
			continue
		}
		xargs := false
		for _, offset := range wrappers {
			_, _, word := rd.l.ReadWord(command, offset)
			xargs = xargs || commandName(rd.first(word, depth)) == "xargs"
		}
		if at > 0 {
			words, _, _ = rd.tokens(command[at:])
		}
		found, left, out := rd.act(w, words, writes, here, xargs, piped, depth)
		if found != "" {
			return found, nil, more
		}
		if found := rd.redirected(w, command, writes, out, depth); found != "" {
			return found, nil, more
		}
		reached = append(reached, left...)
		w.piped = out
	}
	return "", reached, more
}

// What the files a command's redirections write hold once it ran, for a later command of the line that runs one: what it prints, or what
// the floor can't tell. A file a shell, git or cron runs by itself later, a startup file, a hook or a crontab, is read as the code it holds
func (rd *reading) redirected(w *walk, command string, writes []string, out *printed, depth int) string {
	if len(writes) == 0 {
		return ""
	}
	var text *string
	if out != nil {
		_, printedText := out.read(rd)
		text = &printedText
	}
	for _, target := range writes {
		spelled := rd.first(target, depth)
		rd.wrote(w, spelled, text, strings.Contains(command, ">>"))
		if text == nil || !rd.runsLater(w, spelled) {
			continue
		}
		if found := rd.code(w, *text, depth); found != "" {
			return found
		}
	}
	return ""
}

// Startup files of shells and the files of hooks and cron, which run what they hold without being named again, by the parts of their path
var runsLater = regexp.MustCompile(`(?i)(^|/)(\.bashrc|\.bash_profile|\.bash_login|\.bash_logout|\.profile|\.zshrc|\.zshenv|\.zprofile|\.zlogin|` +
	`\.zlogout|\.kshrc|\.mkshrc|\.cshrc|\.tcshrc|\.login|\.logout|\.envrc|bash\.bashrc|profile(\.d/[^/]+)?|config\.fish|conf\.d/[^/]+\.fish|` +
	`[^/]*profile\.ps1|\.git/hooks/[^/]+|cron\.(d|daily|hourly|weekly|monthly)/[^/]+|crontab|spool/cron/.+|crontabs/.+)$`)

// Whether a path is a file a shell, git or cron runs what it holds from by itself, or the file BASH_ENV or ENV names
func (rd *reading) runsLater(w *walk, target string) bool {
	path := filepath.ToSlash(native(target))
	if runsLater.MatchString(path) {
		return true
	}
	for _, name := range []string{"BASH_ENV", "ENV"} {
		if value := rd.getenv(name); value != "" && canonical(value) == canonical(under(w.bases()[0], native(target))) {
			return true
		}
	}
	return false
}

// The act of code a file or a setting holds that runs later, read as a command line of a shell of its own
func (rd *reading) code(w *walk, text string, depth int) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	if depth >= maxDepth {
		rd.unread = true
		return ""
	}
	found := ""
	rd.shells++
	rd.apart(func() { found = rd.line(w.nested(text), text, depth+1) })
	rd.shells--
	return found
}

// Characters that start or end a command inside a part, which the word reading of a line too complex for the lexer splits at
const coarseBreaks = "&()`{}"

// Reads a part of a line too complex for the lexer's budget by its words alone: without the lexer the reading can't tell where a command
// starts after &, inside ( ), { }, $( ) or backquotes, or after a keyword, so every word is read as the start of one, the text inside a
// substitution a quoted word holds read as a line of its own, and the redirections of the part as written by its first
func (rd *reading) coarsePart(w *walk, segment string, cd bool, piped *printed, depth int) (string, []string, bool) {
	all, err := shell.SplitPunct(segment, coarseBreaks+"<>", false)
	if err != nil {
		all = strings.Fields(segment)
	}
	words, writes, here := rd.tokens(segment)
	for i, word := range all {
		if strings.Trim(word, coarseBreaks+"<>") == "" || i > 0 && strings.Trim(all[i-1], "<>") == "" && strings.ContainsAny(all[i-1], "<>") {
			continue
		}
		if cd && i == 0 {
			continue
		}
		run := slices.DeleteFunc(slices.Clone(all[i:]), func(word string) bool { return strings.Trim(word, "<>") == "" })
		if at := slices.IndexFunc(run, func(word string) bool { return strings.Trim(word, coarseBreaks) == "" }); at >= 0 {
			run = run[:at]
		}
		for len(run) > 0 && !strings.HasPrefix(run[0], "-") && shell.Assigns(run[0]) {
			run = run[1:]
		}
		if len(run) == 0 {
			continue
		}
		in, inHere, inPiped := []string(nil), "", (*printed)(nil)
		if i == 0 {
			in, inHere, inPiped = writes, here, piped
		}
		found, _, out := rd.act(w, run, in, inHere, false, inPiped, depth)
		if found != "" {
			return found, nil, false
		}
		if i == 0 {
			w.piped = out
		}
	}
	// A substitution inside a quoted word still runs
	for _, word := range words {
		for _, code := range substitutions(word) {
			if depth >= maxDepth {
				rd.unread = true
				continue
			}
			found := ""
			rd.apart(func() { found = rd.line(w.nested(code), code, depth+1) })
			if found != "" {
				return found, nil, false
			}
		}
	}
	return "", nil, false
}

// Code of the $( ) and backquote substitutions a word holds, outside single quotes
func substitutions(word string) []string {
	var out []string
	for i := 0; i < len(word); i++ {
		switch c := word[i]; {
		case c == '\\':
			i++
		case c == '\'':
			if j := strings.IndexByte(word[i+1:], '\''); j >= 0 {
				i += j + 1
			}
		case c == '$' && i+1 < len(word) && word[i+1] == '(':
			if end := closing(word, i+1); end > 0 {
				out = append(out, word[i+2:end])
				i = end
			}
		case c == '`':
			if end := strings.IndexByte(word[i+1:], '`'); end >= 0 {
				out = append(out, word[i+1:i+1+end])
				i += end + 1
			}
		}
	}
	return out
}

// Words of a command as written, without its redirections, the paths its redirections write and the text a here-string hands it
func (rd *reading) tokens(command string) (words, writes []string, here string) {
	if rd.coarse {
		all, err := shell.SplitPunct(command, "<>", false)
		if err != nil {
			all = strings.Fields(command)
		}
		for i := 0; i < len(all); i++ {
			token := all[i]
			if strings.Trim(token, "<>") != "" {
				words = append(words, token)
				continue
			}
			if i+1 < len(all) {
				switch {
				case token == "<<<":
					here = all[i+1]
				case strings.Contains(token, ">") || token == "<>":
					writes = append(writes, all[i+1])
				}
				i++
			}
		}
		return words, writes, here
	}
	pos := 0
	for pos < len(command) {
		r, size := utf8.DecodeRuneInString(command[pos:])
		if strs.Space(r) {
			pos += size
			continue
		}
		digits := pos
		for digits < len(command) && command[digits] >= '0' && command[digits] <= '9' {
			digits++
		}
		operator := ""
		for _, candidate := range []string{"&>>", "&>", ">>", ">|", ">&", "<<<", "<<-", "<<", "<>", "<&", ">", "<"} {
			if strings.HasPrefix(command[digits:], candidate) && (digits == pos || candidate[0] != '&') {
				operator = candidate
				break
			}
		}
		if operator == "" {
			start, end, word := rd.l.ReadWord(command, pos)
			if start == end {
				pos += size
				continue
			}
			words = append(words, word)
			pos = end
			continue
		}
		start, end, target := rd.l.ReadWord(command, digits+len(operator))
		pos = max(end, digits+len(operator))
		if start == end {
			continue
		}
		switch operator {
		case "<<<":
			here = target
		case ">&":
			if strings.Trim(target, "0123456789") != "" && target != "-" {
				writes = append(writes, target)
			}
		case "&>>", "&>", ">>", ">|", ">", "<>":
			writes = append(writes, target)
		}
	}
	return words, writes, here
}

// Name a command word runs, as a shell finds it: the last part of its path, in lower case, without the .exe windows adds
func commandName(word string) string {
	word = strings.ReplaceAll(word, `\`, "/")
	return strings.TrimSuffix(strings.ToLower(word[strings.LastIndex(word, "/")+1:]), ".exe")
}

// What a command prints into the pipe after it, read only when a command after the pipe reads it: the paths xargs hands on as operands, and
// the text a shell reading its stdin runs
type printed struct {
	of func() (items []string, text string)
	// Part of what it prints was left unread by a bound of the reading
	cut bool
}

// What the command prints, the reading at hand counting a part left unread as its own
func (p *printed) read(rd *reading) ([]string, string) {
	items, text := p.of()
	if p.cut {
		rd.cuts++
	}
	return items, text
}

// What commands named so do to the paths their words name
const (
	// Each operand is deleted
	deletes = iota + 1
	// Each operand is rewritten in place, emptied, made a link, or changed so the system may not run it
	rewrites
	// Each source leaves its place, and the destination is replaced
	relocates
	// The destination is replaced or written into
	copies
	// As copies, and without -s each source gains a hard link through which a later write rewrites it
	links
)

var verbs = map[string]int{
	"rm": deletes, "rmdir": deletes, "rd": deletes, "del": deletes, "erase": deletes, "remove-item": deletes, "ri": deletes, "unlink": deletes,
	"shred": deletes, "srm": deletes, "wipe": deletes, "trash": deletes, "trash-put": deletes,
	"truncate": rewrites, "tee": rewrites, "chmod": rewrites, "chown": rewrites, "chgrp": rewrites, "chattr": rewrites, "chflags": rewrites,
	"setfacl": rewrites, "icacls": rewrites, "cacls": rewrites, "takeown": rewrites, "fallocate": rewrites, "set-content": rewrites,
	"add-content": rewrites, "clear-content": rewrites, "out-file": rewrites, "new-item": rewrites, "ni": rewrites, "mklink": rewrites,
	"mv": relocates, "move": relocates, "move-item": relocates, "mi": relocates, "ren": relocates, "rename": relocates, "rename-item": relocates,
	"rni": relocates,
	"cp":  copies, "copy": copies, "copy-item": copies, "cpi": copies, "install": copies, "rsync": copies, "xcopy": copies, "ditto": copies,
	"scp": copies,
	"ln":  links, "link": links,
}

// The coreutils verbs a g before the name also runs, as macOS names GNU's
var gnuPrefixed = strs.Set("rm", "rmdir", "unlink", "shred", "truncate", "tee", "chmod", "chown", "chgrp", "mv", "cp", "install", "ln", "link")

// The act one command does on icebath's own program, its service or its process, its words as written, the paths its redirections write, a
// here-string it reads, and whether xargs runs it with the items the command before the pipe prints. same: where the code of an eval or a
// sourced script leaves the shell. out: what it prints into a pipe after it
func (rd *reading) act(w *walk, words, writes []string, here string, xargs bool, piped *printed, depth int) (found string, same []string,
	out *printed) {
	for _, target := range writes {
		before := rd.cuts
		spelled := rd.spell(target, depth)
		if rd.hits(w, spelled) {
			return runtimeReplaced, nil, nil
		}
		if rd.cuts > before {
			// A file the command writes is past what the reading reads
			rd.unread = true
		}
	}
	if len(words) == 0 {
		return "", nil, nil
	}
	args := words[1:]
	// An alias the line defined stands for its text in front of the rest of the command, read in this shell
	if text, ok := rd.aliases[words[0]]; ok {
		delete(rd.aliases, words[0])
		defer func() { rd.aliases[words[0]] = text }()
		found, same := rd.inline(w, text+" "+strings.Join(args, " "), nil, depth)
		return found, same, nil
	}
	start := rd.cuts
	var extra []spelling
	if xargs && piped != nil {
		items, _ := piped.read(rd)
		for _, item := range items {
			extra = append(extra, spelling{text: item})
		}
	}
	before := rd.cuts
	names := rd.spell(words[0], depth)
	if rd.cuts > before {
		// The program the command runs is past what the reading reads
		rd.unread = true
	}
	for _, spelled := range names {
		name := commandName(spelled.text)
		if name == "" {
			continue
		}
		// A function the line defined runs its body in this shell with the words it is called with
		if body, ok := rd.functions[spelled.text]; ok {
			params := []string{}
			for _, arg := range args {
				params = append(params, rd.first(arg, depth))
			}
			found, same := rd.inline(w, body, params, depth)
			if found != "" || same != nil {
				return found, same, nil
			}
			continue
		}
		found, same, out = rd.named(w, name, spelled.text, args, extra, here, piped, depth)
		switch {
		case found != "" || rd.cuts == start:
		case printers[name]:
			// What it prints is cut, which counts for the command that reads it
			if out != nil {
				out.cut = true
			}
		case readNames[name] || pythons.MatchString(name):
			// A command the floor reads that one of its bounds kept from reading whole
			rd.unread = true
		}
		if found != "" || same != nil || out != nil {
			return found, same, out
		}
	}
	return "", nil, nil
}

// Runs a reading of code nested in the command at hand, whose own commands count what the bounds of the reading left unread of them, so
// the command around it does not count it again
func (rd *reading) apart(read func()) {
	cuts, truncations := rd.cuts, rd.truncations
	read()
	rd.cuts, rd.truncations = cuts, truncations
}

// Reads code that runs in the shell at hand, as an alias's text or a function's body, with the words a function was called with: the act
// it does, and where it leaves the shell. Past maxDepth it is unread
func (rd *reading) inline(w *walk, code string, params []string, depth int) (string, []string) {
	if depth >= maxDepth {
		if strings.TrimSpace(code) != "" {
			rd.unread = true
		}
		return "", nil
	}
	if params != nil {
		was := rd.params
		rd.params = params
		defer func() { rd.params = was }()
	}
	inner := w.nested(code)
	found := ""
	rd.apart(func() { found = rd.line(inner, code, depth+1) })
	if found != "" {
		return found, nil
	}
	return "", inner.cwds
}

// Commands whose words the floor reads for an act on icebath's own program or for code they run, so a word of theirs left unread leaves
// the command unread
var readNames = func() map[string]bool {
	out := strs.Set("find", "dd", "curl", "wget", "sed", "perl", "ruby", "gawk", "awk", "go", "robocopy", "fsutil", "kill", "pkill", "skill",
		"killall", "taskkill", "tskill", "stop-process", "spps", "wmic", "systemctl", "launchctl", "sc", "net", "stop-service", "restart-service",
		"suspend-service", "remove-service", "set-service", "sv", "service", "rc-service", "rc-update", "eval", "source", ".", "su", "runuser",
		"script", "sg", "env", "cmd", "powershell", "pwsh", "wsl", "alias", "set-alias", "new-alias", "sal", "nal", "set")
	for name := range verbs {
		out[name] = true
	}
	for name := range gnuPrefixed {
		out["g"+name] = true
	}
	for name := range shells {
		out[name] = true
	}
	for name := range runsRest {
		out[name] = true
	}
	for name := range managers {
		out[name] = true
	}
	for name := range killers {
		out[name] = true
	}
	for name := range stoppers {
		out[name] = true
	}
	for name := range interpreters {
		out[name] = true
	}
	for _, name := range []string{"git", "tar", "bsdtar", "gtar", "unzip", "cpio", "bsdcpio", "7z", "7za", "7zz", "ar", "unrar", "jar", "ssh",
		"sftp", "autossh", "slogin", "docker", "podman", "nerdctl", "make", "gmake", "bmake", "just", "crontab", "at", "batch", "trap",
		"complete", "compgen", "bind", "bindkey"} {
		out[name] = true
	}
	return out
}()

// Variables whose value a shell, git or another program runs as a command, or reads a file of commands from, BASH_ENV and ENV
var commandVariables = strs.Set("PROMPT_COMMAND", "PS0", "PS1", "PS2", "PS4", "PROMPT", "RPROMPT", "RPS1", "EDITOR", "VISUAL", "PAGER",
	"MANPAGER", "GIT_PAGER", "GIT_EDITOR", "GIT_SEQUENCE_EDITOR", "GIT_SSH_COMMAND", "GIT_SSH", "GIT_ASKPASS", "GIT_EXTERNAL_DIFF",
	"SSH_ASKPASS", "SUDO_ASKPASS", "LESSOPEN", "LESSCLOSE", "BROWSER", "FCEDIT", "SYSTEMD_EDITOR", "SYSTEMD_PAGER", "PSQL_EDITOR",
	"PSQL_PAGER", "BASH_ENV", "ENV")

// The act of what the assignments of a part set that a shell or a program runs: a command a variable holds, the substitutions of a prompt,
// the code of the file BASH_ENV or ENV names
func (rd *reading) assigned(w *walk, raw []string, depth int) string {
	for _, word := range raw {
		if !shell.Assigns(word) {
			if declarers[word] {
				continue
			}
			break
		}
		name, value, _ := strings.Cut(word, "=")
		if !commandVariables[name] {
			continue
		}
		value = rd.first(value, depth)
		code := strings.TrimPrefix(strings.TrimSpace(value), "|")
		switch {
		case name == "BASH_ENV" || name == "ENV":
			for _, text := range rd.files(w, value) {
				if found := rd.code(w, text, depth); found != "" {
					return found
				}
			}
			continue
		case strings.HasPrefix(name, "PS") || strings.Contains(name, "PROMPT") && name != "PROMPT_COMMAND" || name == "RPS1":
			// A prompt runs the substitutions its value holds each time it is shown, quoted as it was assigned or not
			code = strings.Join(substitutions(value), "\n")
		}
		if found := rd.code(w, code, depth); found != "" {
			return found
		}
	}
	return ""
}

// Commands that only print, whose words left unread leave what they print unread, which counts for the command that reads it
var printers = strs.Set("echo", "printf", "cat", "ls", "dir")

// The act of a command run by the name, the word it was spelled from, and its arguments as written
func (rd *reading) named(w *walk, name, word string, args []string, extra []spelling, here string, piped *printed, depth int) (string, []string,
	*printed) {
	verb := verbs[name]
	if verb == 0 && strings.HasPrefix(name, "g") && gnuPrefixed[name[1:]] {
		name = name[1:]
		verb = verbs[name]
	}
	switch verb {
	case deletes:
		if rd.hits(w, append(rd.operands(args, depth), extra...)) {
			return runtimeTarget, nil, nil
		}
		return "", nil, nil
	case rewrites:
		operands := rd.operands(args, depth)
		if rd.hits(w, append(operands, extra...)) {
			return runtimeReplaced, nil, nil
		}
		if name == "tee" {
			// tee writes what it reads into each file, which a later command of the line, or a shell by itself, may run
			var text *string
			if piped != nil {
				_, read := piped.read(rd)
				text = &read
			}
			appended := hasOption(args, 'a', "--append")
			for _, operand := range operands {
				rd.wrote(w, operand.text, text, appended)
				if text != nil && rd.runsLater(w, operand.text) {
					if found := rd.code(w, *text, depth); found != "" {
						return found, nil, nil
					}
				}
			}
		}
		return "", nil, nil
	case relocates, copies, links:
		if rd.transfers(w, name, verb, args, extra, depth) {
			return runtimeReplaced, nil, nil
		}
		if name != "rsync" && name != "scp" && name != "robocopy" {
			return rd.copied(w, args, depth), nil, nil
		}
		return "", nil, nil
	}
	switch name {
	case "find":
		roots := texts(rd.roots(args, depth))
		return rd.find(w, args, depth), nil, &printed{of: func() ([]string, string) { return roots, strings.Join(roots, "\n") }}
	case "dd":
		for _, arg := range args {
			for _, s := range rd.spell(arg, depth) {
				if target, ok := strings.CutPrefix(s.text, "of="); ok && rd.hits(w, []spelling{{text: target}}) {
					return runtimeReplaced, nil, nil
				}
			}
		}
		return "", nil, nil
	case "curl", "wget":
		downloads := rd.downloads(name, args, depth)
		if rd.hits(w, downloads) {
			return runtimeReplaced, nil, nil
		}
		// What a download writes the floor can't tell, so a later command of the line that runs it is unread
		for _, path := range downloads {
			rd.wrote(w, path.text, nil, false)
		}
		return "", nil, nil
	case "sed", "perl", "ruby", "gawk", "awk":
		if rd.inPlace(name, args, depth) && rd.hits(w, rd.operands(args, depth)) {
			return runtimeReplaced, nil, nil
		}
		return rd.interpreted(w, name, args, here, piped, depth)
	case "go":
		if rd.builds(w, args, depth) {
			return runtimeReplaced, nil, nil
		}
		return rd.interpreted(w, name, args, here, piped, depth)
	case "robocopy":
		if rd.robocopies(w, args, depth) {
			return runtimeReplaced, nil, nil
		}
		return "", nil, nil
	case "fsutil":
		if spelledAll := rd.operands(args, depth); slices.ContainsFunc(spelledAll, func(s spelling) bool { return strings.EqualFold(s.text, "hardlink") }) &&
			rd.hits(w, spelledAll) {
			return runtimeReplaced, nil, nil
		}
		return "", nil, nil
	case "echo", "printf":
		return "", nil, rd.prints(name, args, depth)
	case "cat":
		return "", nil, rd.catted(w, args, depth)
	case "ls", "dir":
		return "", nil, rd.listed(w, args, depth)
	}
	if rd.kills(name, args, depth) || rd.stopsService(name, args, depth) {
		return runtimeStopped, nil, nil
	}
	if rd.uninstalls(w, name, args, depth) {
		return runtimeUninstalled, nil, nil
	}
	return rd.carried(w, name, word, args, here, piped, depth)
}

// Spellings of the words the command reads as operands: every word but its options, every word after --
func (rd *reading) operands(args []string, depth int) []spelling {
	var out []spelling
	options := true
	for _, arg := range args {
		for _, s := range rd.spell(arg, depth) {
			switch {
			case options && s.text == "--":
				options = false
			case options && strings.HasPrefix(s.text, "-") && s.text != "-":
			default:
				out = append(out, s)
			}
		}
	}
	return out
}

// Texts of the spellings
func texts(spellings []spelling) []string {
	out := make([]string, len(spellings))
	for i, s := range spellings {
		out[i] = s.text
	}
	return out
}

// Whether a spelled path names a guarded path: an absolute one as it is, a relative one from every folder the shell may be in, a pattern
// also as each file it matches there
func (rd *reading) hits(w *walk, spellings []spelling) bool {
	bases := w.bases()
	for _, s := range spellings {
		path := native(s.text)
		if path == "" {
			continue
		}
		from := bases
		if filepath.IsAbs(path) {
			from = []string{""}
		}
		for _, base := range from {
			full := under(base, path)
			if protects(full) {
				return true
			}
			if s.glob && (patternGuards(full) || rd.globGuards(full, protects)) {
				return true
			}
		}
	}
	return false
}

// Entries of folders one glob reads, past which the rest of what it matches is left unread
const maxGlobbed = 1 << 18

// Every file a pattern matches, folder by folder, reading at most maxGlobbed entries of the folders it walks, and whether that is all of
// them. A folder is never waited on
func globbed(pattern string) ([]string, bool) {
	pattern = filepath.Clean(pattern)
	volume := filepath.VolumeName(pattern)
	rest := pattern[len(volume):]
	start := volume
	if strings.HasPrefix(rest, string(filepath.Separator)) {
		start += string(filepath.Separator)
	} else if start == "" {
		start = "."
	}
	parts := strings.FieldsFunc(rest, func(r rune) bool { return r == filepath.Separator })
	paths, read, whole := []string{start}, 0, true
	for _, part := range parts {
		var next []string
		if !strings.ContainsAny(part, `*?[`) {
			for _, path := range paths {
				next = append(next, filepath.Join(path, part))
			}
			paths = next
			continue
		}
		if _, err := filepath.Match(part, ""); err != nil {
			return nil, true
		}
		for _, path := range paths {
			names, all := listing(path)
			read += len(names)
			whole = whole && all
			for _, name := range names {
				// A dot file counts too, as dotglob matches it
				if ok, _ := filepath.Match(part, name); ok {
					next = append(next, filepath.Join(path, name))
				}
			}
			if read > maxGlobbed {
				return nil, false
			}
		}
		paths = next
	}
	var out []string
	for _, path := range paths {
		if _, err := os.Lstat(path); err == nil {
			out = append(out, path)
		}
	}
	return out, whole
}

// Whether a file the pattern matches is guarded, a pattern matching more than the floor reads counted as unread
func (rd *reading) globGuards(pattern string, guards func(string) bool) bool {
	matches, whole := globbed(pattern)
	if !whole {
		rd.cuts++
	}
	return slices.ContainsFunc(matches, guards)
}

// Whether a pattern made whole matches a guarded path or a folder above one as it is spelled, whether or not the files can be listed
func patternGuards(pattern string) bool {
	if abs, err := filepath.Abs(pattern); err == nil {
		pattern = abs
	}
	pattern = fsx.Fold(pattern)
	for _, g := range guardedPaths() {
		for p := g.path; ; p = filepath.Dir(p) {
			if ok, err := filepath.Match(pattern, p); err == nil && ok {
				return true
			}
			if filepath.Dir(p) == p {
				break
			}
		}
	}
	return false
}

// Whether a short option bundle of the words holds the letter, or one of the long options is there
func hasOption(args []string, letter byte, long ...string) bool {
	for _, arg := range args {
		if arg == "--" {
			return false
		}
		name, _, _ := strings.Cut(arg, "=")
		if slices.Contains(long, name) || len(arg) > 1 && arg[0] == '-' && arg[1] != '-' && strings.IndexByte(arg[1:], letter) >= 0 {
			return true
		}
	}
	return false
}

// Whether a move, copy, install or link reaches a guarded path: a source of a move leaves its place, a hard link to a source is a way to
// rewrite it later, and the destination, a folder -t names or the last operand, is replaced, or written into under each source's name
func (rd *reading) transfers(w *walk, name string, verb int, args []string, extra []spelling, depth int) bool {
	var spelledArgs []string
	for _, arg := range args {
		spelledArgs = append(spelledArgs, rd.first(arg, depth))
	}
	target, targeted := "", false
	var operands []spelling
	options := true
	for i := 0; i < len(args); i++ {
		for _, s := range rd.spell(args[i], depth) {
			text := s.text
			switch {
			case options && text == "--":
				options = false
			case options && (text == "-t" || text == "--target-directory" || strings.EqualFold(text, "-destination")):
				if i+1 < len(args) {
					target, targeted = rd.first(args[i+1], depth), true
					i++
				}
			case options && strings.HasPrefix(text, "--target-directory="):
				target, targeted = strings.TrimPrefix(text, "--target-directory="), true
			case options && strings.HasPrefix(text, "-t") && len(text) > 2 && name != "rsync" && name != "scp":
				target, targeted = text[2:], true
			case options && strings.HasPrefix(text, "-") && text != "-":
			default:
				operands = append(operands, s)
			}
		}
	}
	operands = append(operands, extra...)
	if !targeted && len(operands) > 0 && !(name == "ln" && len(operands) == 1) {
		target = operands[len(operands)-1].text
		operands = operands[:len(operands)-1]
	}
	sources := operands
	if name == "ln" && !targeted && target == "" && len(sources) == 0 {
		return false
	}
	hardLink := verb == links && name == "link" || verb == links && !hasOption(spelledArgs, 's', "--symbolic") ||
		verb == copies && (name == "cp" || name == "copy") && hasOption(spelledArgs, 'l', "--link")
	if (verb == relocates || hardLink) && rd.hits(w, sources) {
		return true
	}
	if name == "ln" && target == "" {
		// ln with one operand links it into the folder the shell is in, under its own name
		for _, source := range sources {
			if rd.hits(w, []spelling{{text: filepath.Base(native(source.text))}}) {
				return true
			}
		}
		return false
	}
	if target == "" || remote(target) {
		return false
	}
	clears := name == "rsync" && slices.ContainsFunc(spelledArgs, func(arg string) bool { return strings.HasPrefix(arg, "--delete") })
	contents := name == "rsync" || name == "ditto"
	for _, base := range w.bases() {
		dest := native(target)
		if relative(dest) || rooted(dest) {
			dest = under(base, dest)
		}
		if clears && protects(dest) {
			return true
		}
		if !fsx.IsDir(dest) && !targeted {
			if protects(dest) {
				return true
			}
			continue
		}
		for _, source := range sources {
			if remote(source.text) {
				continue
			}
			path := native(source.text)
			if relative(path) || rooted(path) {
				path = under(base, path)
			}
			names := []string{filepath.Base(path)}
			if contents && strings.HasSuffix(source.text, "/") || filepath.Base(source.text) == "." {
				if landsOnGuarded(path, dest) {
					return true
				}
				listed, whole := listing(path)
				if !whole {
					// A folder with more entries than the floor reads, whose others may be hard links the copy writes through
					rd.cuts++
				}
				names = listed
			}
			for _, entry := range names {
				if protects(filepath.Join(dest, entry)) {
					return true
				}
			}
		}
	}
	return false
}

// Whether copying the entries of a source folder into a destination lands one on a guarded path: the entry of the source named as the part
// of a guarded path just under the destination, or any entry when the destination lies inside a guarded folder
func landsOnGuarded(source, dest string) bool {
	into := canonical(dest)
	for _, g := range guardedPaths() {
		if fsx.Within(into, g.path) && into != g.path {
			entries, _ := listing(source)
			if len(entries) > 0 {
				return true
			}
			continue
		}
		rel, err := filepath.Rel(into, g.path)
		if err != nil || !filepath.IsLocal(rel) || rel == "." {
			continue
		}
		first := strings.Split(filepath.ToSlash(rel), "/")[0]
		if _, err := os.Lstat(filepath.Join(source, first)); err == nil {
			return true
		}
	}
	return false
}

// Whether a path is on another machine, as host:path in scp and rsync
func remote(path string) bool {
	colon := strings.IndexByte(path, ':')
	return colon > 1 && !strings.ContainsAny(path[:colon], `/\`)
}

// Most entries of one folder the floor reads
const maxListing = 1 << 16

// Names of the entries of a folder, a folder only, never waited on, at most maxListing of them, and whether that is all of them
func listing(dir string) ([]string, bool) {
	f, err := openFolder(dir)
	if err != nil {
		return nil, true
	}
	defer f.Close()
	names, err := f.Readdirnames(maxListing + 1)
	if len(names) > maxListing {
		return names[:maxListing], false
	}
	return names, err == nil || err == io.EOF
}

// Spellings of the paths find starts from: the words after its options and before its expression, the folder it runs in when none
func (rd *reading) roots(args []string, depth int) []spelling {
	var out []spelling
	i := 0
	for i < len(args) {
		text := rd.first(args[i], depth)
		if text == "-H" || text == "-L" || text == "-P" || strings.HasPrefix(text, "-O") {
			i++
			continue
		}
		if text == "-D" {
			i += 2
			continue
		}
		break
	}
	for ; i < len(args); i++ {
		text := rd.first(args[i], depth)
		if strings.HasPrefix(text, "-") || text == "(" || text == "!" || text == ")" || text == "," {
			break
		}
		out = append(out, rd.spell(args[i], depth)...)
	}
	if len(out) == 0 {
		out = []spelling{{text: "."}}
	}
	return out
}

// The act of a find: -delete removes what it finds under its roots, and -exec, -execdir, -ok and -okdir run a command on each, read here with
// {} standing for each root
func (rd *reading) find(w *walk, args []string, depth int) string {
	roots := rd.roots(args, depth)
	for i := 0; i < len(args); i++ {
		switch strings.ToLower(rd.first(args[i], depth)) {
		case "-delete":
			if rd.hits(w, roots) {
				return runtimeTarget
			}
		case "-exec", "-execdir", "-ok", "-okdir":
			end := i + 1
			for end < len(args) && rd.first(args[end], depth) != ";" && rd.first(args[end], depth) != "+" {
				end++
			}
			if depth >= maxDepth {
				// The command find runs on each file is nested deeper than the reading reads
				rd.unread = rd.unread || end > i+1
			} else {
				for _, root := range roots {
					quoted := strs.Quote(root.text)
					var run []string
					for _, word := range args[i+1 : end] {
						run = append(run, strings.ReplaceAll(word, "{}", quoted))
					}
					found := ""
					rd.apart(func() { found, _, _ = rd.act(w, run, nil, "", false, nil, depth+1) })
					if found != "" {
						return found
					}
				}
			}
			i = end
		}
	}
	return ""
}

// Paths curl or wget writes what it downloads to: -o and -O of curl, with the name each address ends in for -O and --remote-name, and -O of
// wget, in a folder --output-dir names
func (rd *reading) downloads(name string, args []string, depth int) []spelling {
	var out, urls []spelling
	dir := ""
	remoteNames := false
	for i := 0; i < len(args); i++ {
		text := rd.first(args[i], depth)
		value := func() []spelling {
			if i+1 < len(args) {
				i++
				return rd.spell(args[i], depth)
			}
			return nil
		}
		switch {
		case name == "curl" && (text == "-o" || text == "--output"), name == "wget" && (text == "-O" || text == "--output-document"):
			out = append(out, value()...)
		case name == "curl" && strings.HasPrefix(text, "--output="), name == "wget" && strings.HasPrefix(text, "--output-document="):
			_, path, _ := strings.Cut(text, "=")
			out = append(out, spelling{text: path})
		case name == "curl" && strings.HasPrefix(text, "-o") && len(text) > 2 && !strings.HasPrefix(text, "--"),
			name == "wget" && strings.HasPrefix(text, "-O") && len(text) > 2:
			out = append(out, spelling{text: text[2:]})
		case name == "curl" && text == "--output-dir":
			if v := value(); len(v) > 0 {
				dir = v[0].text
			}
		case name == "curl" && (text == "-O" || text == "--remote-name" || text == "--remote-name-all"):
			remoteNames = true
		case strings.Contains(text, "://"):
			urls = append(urls, spelling{text: text})
		}
	}
	if remoteNames {
		for _, u := range urls {
			address, _, _ := strings.Cut(u.text, "?")
			if base := address[strings.LastIndex(address, "/")+1:]; base != "" {
				out = append(out, spelling{text: filepath.Join(dir, base)})
			}
		}
	}
	if dir != "" {
		for i := range out {
			if relative(native(out[i].text)) {
				out[i].text = filepath.Join(dir, out[i].text)
			}
		}
	}
	return out
}

// Whether an editor of text rewrites its files in place: sed -i, perl -i and ruby -i in any bundle, gawk -i inplace
func (rd *reading) inPlace(name string, args []string, depth int) bool {
	var spelled []string
	for _, arg := range args {
		spelled = append(spelled, rd.first(arg, depth))
	}
	if name == "gawk" || name == "awk" {
		return slices.Contains(spelled, "inplace")
	}
	return hasOption(spelled, 'i', "--in-place")
}

// Whether go writes icebath's own program: go build -o naming it, or go install of a package of its name into the folder it lives in
func (rd *reading) builds(w *walk, args []string, depth int) bool {
	if len(args) == 0 {
		return false
	}
	sub := rd.first(args[0], depth)
	rest := args[1:]
	switch sub {
	case "build":
		for i := 0; i < len(rest); i++ {
			text := rd.first(rest[i], depth)
			if text == "-o" && i+1 < len(rest) && rd.hits(w, rd.spell(rest[i+1], depth)) {
				return true
			}
			if path, ok := strings.CutPrefix(text, "-o="); ok && rd.hits(w, []spelling{{text: path}}) {
				return true
			}
		}
	case "install":
		bin := rd.getenv("GOBIN")
		if bin == "" {
			gopath := rd.getenv("GOPATH")
			if gopath == "" {
				home := rd.getenv("HOME")
				if home == "" {
					home, _ = os.UserHomeDir()
				}
				gopath = filepath.Join(home, "go")
			}
			bin = filepath.Join(filepath.SplitList(gopath)[0], "bin")
		}
		for _, s := range rd.operands(rest, depth) {
			pkg, _, _ := strings.Cut(s.text, "@")
			base := filepath.Base(strings.TrimSuffix(pkg, "/..."))
			if pkg == "." || pkg == "./..." {
				for _, dir := range w.bases() {
					base = filepath.Base(dir)
					if protects(filepath.Join(bin, base)) || protects(filepath.Join(bin, base+".exe")) {
						return true
					}
				}
				continue
			}
			if protects(filepath.Join(bin, base)) || protects(filepath.Join(bin, base+".exe")) {
				return true
			}
		}
	}
	return false
}

// Whether robocopy writes a guarded path: the files it names, or every file of its source when it names none, copied into its destination,
// which /MIR and /PURGE also clear of what the source lacks
func (rd *reading) robocopies(w *walk, args []string, depth int) bool {
	var positional, switches []string
	for _, arg := range args {
		text := rd.first(arg, depth)
		if strings.HasPrefix(text, "/") && len(text) <= 12 && !strings.Contains(text[1:], "/") {
			switches = append(switches, strings.ToLower(text))
			continue
		}
		positional = append(positional, text)
	}
	if len(positional) < 2 {
		return false
	}
	for _, base := range w.bases() {
		source, dest := under(base, native(positional[0])), under(base, native(positional[1]))
		if (slices.Contains(switches, "/mir") || slices.Contains(switches, "/purge")) && protects(dest) {
			return true
		}
		names := positional[2:]
		if len(names) == 0 {
			if landsOnGuarded(source, dest) {
				return true
			}
			listed, whole := listing(source)
			if !whole {
				rd.cuts++
			}
			names = listed
		}
		for _, entry := range names {
			if protects(filepath.Join(dest, entry)) || rd.globGuards(filepath.Join(dest, entry), protects) {
				return true
			}
		}
	}
	return false
}

// What echo or printf prints into a pipe: its operands as items, and as text with the escapes printf and echo -e read
func (rd *reading) prints(name string, args []string, depth int) *printed {
	var items, words []string
	for _, arg := range args {
		spelled := rd.spell(arg, depth)
		if len(spelled) == 0 {
			continue
		}
		if name == "echo" && len(words) == 0 && (spelled[0].text == "-n" || spelled[0].text == "-e" || spelled[0].text == "-E") {
			continue
		}
		words = append(words, spelled[0].text)
		for _, s := range spelled {
			items = append(items, strings.Fields(s.text)...)
		}
	}
	text := strings.NewReplacer(`\n`, "\n", `\t`, "\t").Replace(strings.Join(words, " "))
	if name == "printf" && len(words) > 1 {
		format := strings.NewReplacer(`\n`, "\n", `\t`, "\t").Replace(words[0])
		values := words[1:]
		for strings.Contains(format, "%s") && len(values) > 0 {
			format = strings.Replace(format, "%s", values[0], 1)
			values = values[1:]
		}
		text += "\n" + format
	}
	return &printed{of: func() ([]string, string) { return items, text }}
}

// What cat prints into a pipe, read when the pipe is read: the text of the files it names, from the folders the shell may be in now. A file
// larger than the reading reads leaves it cut
func (rd *reading) catted(w *walk, args []string, depth int) *printed {
	names, bases := texts(rd.operands(args, depth)), w.bases()
	p := &printed{}
	p.of = func() ([]string, string) {
		var items []string
		var text strings.Builder
		for _, name := range names {
			path := native(name)
			for _, base := range bases {
				full := path
				if relative(path) || rooted(path) {
					full = under(base, path)
				}
				if written, ok := rd.written[canonical(full)]; ok {
					if written == nil {
						p.cut = true
						continue
					}
					text.WriteString(*written + "\n")
					items = append(items, strings.Fields(*written)...)
					continue
				}
				content, ok, big := readText(full)
				if big {
					// What a file too large to read prints is read a piece at a time for the program's names when it counts
					p.cut = true
					rd.bigFiles = append(rd.bigFiles, full)
				}
				if ok {
					text.WriteString(content + "\n")
					items = append(items, strings.Fields(content)...)
				}
			}
		}
		return items, text.String()
	}
	return p
}

// What ls prints into a pipe, read when the pipe is read: the names in the folders it lists, the folder it runs in when it names none, and
// each file it names
func (rd *reading) listed(w *walk, args []string, depth int) *printed {
	operands, bases := texts(rd.operands(args, depth)), w.bases()
	if len(operands) == 0 {
		operands = []string{"."}
	}
	p := &printed{}
	p.of = func() ([]string, string) {
		var items []string
		for _, operand := range operands {
			path := native(operand)
			for _, base := range bases {
				full := path
				if relative(path) || rooted(path) {
					full = under(base, path)
				}
				if fsx.IsDir(full) {
					names, whole := listing(full)
					p.cut = p.cut || !whole
					items = append(items, names...)
				} else {
					items = append(items, operand)
				}
			}
		}
		return items, strings.Join(items, "\n")
	}
	return p
}

// Texts of a file a command runs as a script, read from every folder the shell may be in. One larger than the reading reads leaves the
// reading unread
func (rd *reading) files(w *walk, name string) []string {
	path := native(name)
	var out []string
	for _, base := range w.bases() {
		full := path
		if relative(path) || rooted(path) {
			full = under(base, path)
		}
		if text, ok := rd.read(full); ok && !slices.Contains(out, text) {
			out = append(out, text)
		}
	}
	return out
}

// Text of a file as a shell reads it, what an earlier command of the line wrote to it standing in its place. A file larger than the reading
// reads, or one written with what the floor can't tell, leaves the reading unread, the large one kept to be read for names of the program
func (rd *reading) read(path string) (string, bool) {
	if text, ok := rd.written[canonical(path)]; ok {
		if text == nil {
			rd.unread = true
			return "", false
		}
		return *text, true
	}
	text, ok, big := readText(path)
	if big {
		rd.unread = true
		rd.bigFiles = append(rd.bigFiles, path)
	}
	return text, ok
}

// Records what a command wrote to a file of the line, appended to what an earlier one wrote, nil when the floor can't tell
func (rd *reading) wrote(w *walk, target string, text *string, appended bool) {
	path := native(target)
	for _, base := range w.bases() {
		full := path
		if relative(path) || rooted(path) {
			full = under(base, path)
		}
		key := canonical(full)
		if before, ok := rd.written[key]; ok && appended && before != nil && text != nil {
			joined := *before + *text
			rd.written[key] = &joined
			continue
		}
		rd.written[key] = text
	}
}

// Texts of a file named from each of the folders, and whether one was larger than the reading reads
func files(bases []string, name string) ([]string, bool) {
	path := native(name)
	var out []string
	cut := false
	for _, base := range bases {
		full := path
		if relative(path) || rooted(path) {
			full = under(base, path)
		}
		text, ok, big := readText(full)
		cut = cut || big
		if ok && !slices.Contains(out, text) {
			out = append(out, text)
		}
	}
	return out, cut
}

// Bytes a compiled program starts with, which a shell never reads as a script: ELF, Mach-O, a fat Mach-O, PE, an ar archive, gzip and zip
var binaryMagics = [][]byte{[]byte("\x7fELF"), {0xfe, 0xed, 0xfa, 0xce}, {0xfe, 0xed, 0xfa, 0xcf}, {0xce, 0xfa, 0xed, 0xfe},
	{0xcf, 0xfa, 0xed, 0xfe}, {0xca, 0xfe, 0xba, 0xbe}, []byte("MZ"), []byte("!<arch>"), {0x1f, 0x8b}, []byte("PK\x03\x04")}

// Whether the bytes start as a compiled program or an archive does, a #! always counting as a script
func compiled(data []byte) bool {
	return !bytes.HasPrefix(data, []byte("#!")) && slices.ContainsFunc(binaryMagics, func(magic []byte) bool { return bytes.HasPrefix(data, magic) })
}

// Text of a file as a shell reads it, NUL bytes dropped as bash drops them. false when it can't be read, is no regular file, or starts as a
// compiled program; big when it is larger than maxScript, which the reading never reads part of
func readText(path string) (text string, ok, big bool) {
	data, ok, big := readBounded(path, maxScript)
	if !ok || compiled(data) {
		return "", false, big
	}
	return terminal.Decode(bytes.ReplaceAll(data, []byte{0}, nil)), true, false
}

// The bytes of a regular file of this machine, at most limit of them, a path a command names being one the model chooses: a FIFO, a device
// or anything else that is no regular file is never opened or waited on, and the size is read from the file opened. false when it can't be
// read or is no regular file; big when it is larger than limit, which the floor never reads part of
func readBounded(path string, limit int64) (data []byte, ok, big bool) {
	f, info, err := openRegular(path)
	if err != nil {
		return nil, false, false
	}
	defer f.Close()
	if info.Size() > limit {
		return nil, false, true
	}
	data, err = io.ReadAll(io.LimitReader(f, limit+1))
	switch {
	case err != nil:
		return nil, false, false
	case int64(len(data)) > limit:
		return nil, false, true
	}
	return data, true, false
}

// Whether a file larger than the floor reads whole holds a name of the program in its first bytes up to limit, read a piece at a time, a
// name split between two pieces read too. true too when it is larger than limit or can't be read, which the floor fails closed on
func bigNames(path string, limit int64) bool {
	f, info, err := openRegular(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if info.Size() > limit {
		return true
	}
	piece := make([]byte, 1<<20)
	carry := ""
	for {
		n, err := f.Read(piece)
		text := carry + string(piece[:n])
		if holdsName(text) || holdsName(unquoted(text)) {
			return true
		}
		carry = text[max(len(text)-4096, 0):]
		if err != nil {
			return err != io.EOF
		}
	}
}

// Text with the quotes and backslashes a shell takes off taken off, so a name a pair of empty quotes splits reads whole
func unquoted(text string) string {
	return strings.NewReplacer(`'`, "", `"`, "", `\`, "", "`", "").Replace(text)
}

// Shells that run a command string after -c, a script file named after their options, or what they read on stdin
var shells = strs.Set("sh", "bash", "zsh", "dash", "ksh", "mksh", "ash", "fish", "yash", "posh", "rbash", "lksh", "pdksh", "oksh", "csh", "tcsh")

// Whether the script a program word names is one a shell runs: text that starts with a #! of a shell, or with none, which bash hands to
// itself
func shellScript(text string) bool {
	if !strings.HasPrefix(text, "#!") {
		return true
	}
	line, _, _ := strings.Cut(text[2:], "\n")
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return true
	}
	name := commandName(fields[0])
	if name == "env" {
		for _, field := range fields[1:] {
			if !strings.HasPrefix(field, "-") {
				name = commandName(field)
				break
			}
		}
	}
	return shells[name] || name == "busybox"
}

// Programs that run the command after their own options and operands, beside the wrappers the lexer peels: each option that takes the next
// word as its value, and the operands before the command
var runsRest = map[string]struct {
	values      map[string]bool
	positionals int
}{
	"chroot":      {strs.Set("--userspec", "--groups"), 1},
	"systemd-run": {strs.Set("-u", "--unit", "-p", "--property", "-E", "--setenv", "--slice", "--description", "--uid", "--gid", "--on-calendar", "--service-type", "-M", "--machine", "-H", "--host", "--working-directory", "--nice"), 0},
	"pkexec":      {strs.Set("--user"), 0},
	"setpriv":     {strs.Set("--reuid", "--regid", "--groups", "--inh-caps", "--ambient-caps", "--bounding-set", "--selinux-label", "--apparmor-profile"), 0},
	"nsenter":     {strs.Set("-t", "--target", "-S", "--setuid", "-G", "--setgid", "-r", "--root", "-w", "--wd"), 0},
	"unshare":     {strs.Set("--map-user", "--map-group", "--setgroups", "-R", "--root", "-w", "--wd"), 0},
	"eatmydata":   {nil, 0},
	"chrt":        {nil, 1},
	"taskset":     {nil, 1},
	"numactl":     {strs.Set("-C", "-N", "-m", "-p", "-i", "--cpunodebind", "--membind", "--physcpubind", "--preferred", "--interleave"), 0},
	"cgexec":      {strs.Set("-g"), 0},
	"runcon":      {strs.Set("-t", "-u", "-r", "-l"), 0},
	"faketime":    {strs.Set("-m", "-f"), 1},
	"proxychains": {strs.Set("-f"), 0}, "proxychains4": {strs.Set("-f"), 0},
	"torsocks":  {nil, 0},
	"catchsegv": {nil, 0},
	"strace":    {strs.Set("-o", "-e", "-p", "-s", "-u", "-E", "-P", "-a", "-b", "-I", "-O", "-S", "-X"), 0},
	"ltrace":    {strs.Set("-o", "-e", "-p", "-s", "-u", "-n", "-a", "-A", "-D", "-F", "-l", "-x"), 0},
	"valgrind":  {nil, 0},
	"firejail":  {nil, 0},
	"doas":      {strs.Set("-u", "-C"), 0},
	"sudo":      {strs.Set("-u", "-g", "-h", "-p", "-U", "-D", "-R", "-T", "-C", "-r", "-t", "--user", "--group", "--host", "--prompt", "--chdir", "--chroot", "--close-from", "--role", "--type"), 0},
	"nice":      {strs.Set("-n", "--adjustment"), 0},
	"ionice":    {strs.Set("-c", "-n", "--class", "--classdata"), 0},
	"timeout":   {strs.Set("-s", "-k", "--signal", "--kill-after"), 1},
	"stdbuf":    {strs.Set("-i", "-o", "-e", "--input", "--output", "--error"), 0},
	"nohup":     {nil, 0}, "setsid": {nil, 0}, "time": {strs.Set("-f", "-o", "--format", "--output"), 0}, "exec": {strs.Set("-a"), 0},
	"command": {nil, 0}, "builtin": {nil, 0}, "unbuffer": {nil, 0}, "busybox": {nil, 0}, "toybox": {nil, 0},
	"flock":    {strs.Set("-w", "-E", "--wait", "--timeout", "--conflict-exit-code"), 1},
	"prlimit":  {strs.Set("-p", "--pid", "-o", "--output"), 0},
	"xargs":    {strs.Set("-a", "-d", "-E", "-I", "-L", "-n", "-P", "-s", "--arg-file", "--delimiter", "--max-args", "--max-procs", "--max-chars", "--process-slot-var"), 0},
	"env":      {strs.Set("-u", "-C", "-a", "--unset", "--chdir", "--argv0"), 0},
	"watch":    {strs.Set("-n", "--interval", "-d"), 0},
	"parallel": {strs.Set("-j", "--jobs", "-S", "--sshlogin", "--joblog", "--results", "-a", "--arg-file", "--delay", "--timeout"), 0},
}

// The act of a command that runs other commands: the code a shell takes after -c, a script it reads from a file or from stdin, eval's words,
// a sourced file, su and runuser -c, env -S, cmd /c, powershell's command, its encoded command and its file, wsl's command, a program word
// that names a shell script, and the command a wrapper runs after its options. same: where an eval or a sourced script leaves the shell
func (rd *reading) carried(w *walk, name, word string, args []string, here string, piped *printed, depth int) (string, []string, *printed) {
	run := func(text string, same bool) (string, []string) {
		if strings.TrimSpace(text) == "" {
			return "", nil
		}
		if depth >= maxDepth {
			// Code nested deeper than the reading reads
			rd.unread = true
			return "", nil
		}
		inner := w.nested(text)
		if !same {
			rd.shells++
			defer func() { rd.shells-- }()
		}
		found := ""
		rd.apart(func() { found = rd.line(inner, text, depth+1) })
		if found != "" {
			return found, nil
		}
		if same {
			return "", inner.cwds
		}
		return "", nil
	}
	if !shells[name] && !carriers[name] && !wrapping(name) {
		// A program word that names a script a shell runs, as ./clean.sh or a script found on the PATH
		if path := rd.lookPath(word); path != "" {
			_, written := rd.written[canonical(path)]
			if written || scriptHead(path) {
				if text, ok := rd.read(path); ok && !compiled([]byte(text)) && shellScript(text) {
					found, _ := run(text, false)
					return found, nil, nil
				}
			}
		}
		return rd.interpreted(w, name, args, here, piped, depth)
	}
	spelled := make([]string, len(args))
	for i, arg := range args {
		spelled[i] = rd.first(arg, depth)
	}
	rest := func(from int) string {
		if from >= len(spelled) {
			return ""
		}
		return strings.Join(spelled[from:], " ")
	}
	windowsCode := func(text string) string { return strings.ReplaceAll(text, `\`, "/") }
	switch {
	case shells[name]:
		code, script, options := false, -1, true
		for i := 0; i < len(spelled); i++ {
			arg := spelled[i]
			switch {
			case options && arg == "--":
				options = false
			case options && (arg == "-o" || arg == "+o" || arg == "-O" || arg == "+O" || arg == "--rcfile" || arg == "--init-file"):
				i++
			case options && (arg == "--command" || arg == "-c" && name == "fish"):
				code = true
			case options && len(arg) > 1 && (arg[0] == '-' || arg[0] == '+') && arg[1] != '-':
				code = code || strings.IndexByte(arg[1:], 'c') >= 0
			case options && strings.HasPrefix(arg, "--"):
			default:
				script = i
			}
			if script >= 0 {
				break
			}
		}
		switch {
		case code && script >= 0:
			found, _ := run(spelled[script], false)
			return found, nil, nil
		case script >= 0:
			for _, text := range rd.files(w, spelled[script]) {
				if found, _ := run(text, false); found != "" {
					return found, nil, nil
				}
			}
		case here != "":
			found, _ := run(rd.first(here, depth), false)
			return found, nil, nil
		case piped != nil:
			_, text := piped.read(rd)
			found, _ := run(text, false)
			return found, nil, nil
		}
		return "", nil, nil
	case name == "alias":
		// alias name=text, and fish's alias name text: the text runs wherever the name is a command after it, and is read as code now too
		for i, arg := range spelled {
			alias, text, ok := strings.Cut(arg, "=")
			if !ok && i == 0 && len(spelled) == 2 && !strings.HasPrefix(arg, "-") {
				alias, text, ok = arg, spelled[1], true
			}
			if !ok || alias == "" || strings.HasPrefix(alias, "-") {
				continue
			}
			rd.aliases[alias] = text
			if found, _ := run(text, true); found != "" {
				return found, nil, nil
			}
			if !strings.HasPrefix(arg, alias+"=") {
				break
			}
		}
		return "", nil, nil
	case name == "set-alias" || name == "new-alias" || name == "sal" || name == "nal":
		alias, value := "", ""
		var positional []string
		for i := 0; i < len(spelled); i++ {
			switch lower := strings.ToLower(spelled[i]); {
			case (lower == "-name" || lower == "-n") && i+1 < len(spelled):
				alias, i = spelled[i+1], i+1
			case (lower == "-value" || lower == "-v") && i+1 < len(spelled):
				value, i = spelled[i+1], i+1
			case strings.HasPrefix(lower, "-"):
			default:
				positional = append(positional, spelled[i])
			}
		}
		if alias == "" && len(positional) > 0 {
			alias, positional = positional[0], positional[1:]
		}
		if value == "" && len(positional) > 0 {
			value = positional[0]
		}
		if alias != "" && value != "" {
			rd.aliases[alias] = value
		}
		return "", nil, nil
	case name == "set":
		// set -- words, or set with a first word that is no option, gives the shell its positional parameters
		for i, arg := range spelled {
			if arg == "--" || !strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "+") {
				from := i
				if arg == "--" {
					from++
				}
				rd.params = slices.Clone(spelled[from:])
				break
			}
		}
		return "", nil, nil
	case name == "eval":
		found, same := run(rest(0), true)
		return found, same, nil
	case name == "source" || name == ".":
		if len(spelled) == 0 {
			return "", nil, nil
		}
		var reached []string
		for _, text := range rd.files(w, spelled[0]) {
			found, same := run(text, true)
			if found != "" {
				return found, nil, nil
			}
			reached = append(reached, same...)
		}
		return "", reached, nil
	case name == "su" || name == "runuser" || name == "script":
		for i, arg := range spelled {
			switch {
			case (arg == "-c" || arg == "--command") && i+1 < len(spelled):
				found, _ := run(spelled[i+1], false)
				return found, nil, nil
			case strings.HasPrefix(arg, "--command="):
				found, _ := run(strings.TrimPrefix(arg, "--command="), false)
				return found, nil, nil
			}
		}
		return "", nil, nil
	case name == "sg":
		// sg GROUP [-c] COMMAND runs its last word as a command
		if len(spelled) > 1 {
			found, _ := run(spelled[len(spelled)-1], false)
			return found, nil, nil
		}
		return "", nil, nil
	case name == "env":
		for i, arg := range spelled {
			switch {
			case arg == "-S" || arg == "--split-string":
				found, _ := run(rest(i+1), false)
				return found, nil, nil
			case strings.HasPrefix(arg, "-S") || strings.HasPrefix(arg, "--split-string="):
				value := strings.TrimPrefix(strings.TrimPrefix(arg, "--split-string="), "-S")
				found, _ := run(value+" "+rest(i+1), false)
				return found, nil, nil
			}
		}
	case name == "cmd":
		for i, arg := range spelled {
			if lower := strings.ToLower(arg); lower == "/c" || lower == "/k" || lower == "/r" {
				found, _ := run(windowsCode(rest(i+1)), false)
				return found, nil, nil
			}
		}
		return "", nil, nil
	case name == "powershell" || name == "pwsh":
		for i, arg := range spelled {
			lower := strings.ToLower(arg)
			switch {
			case len(lower) > 1 && strings.HasPrefix("-command", lower) || lower == "/c":
				found, _ := run(windowsCode(rest(i+1)), false)
				return found, nil, nil
			case len(lower) > 1 && (strings.HasPrefix("-encodedcommand", lower) || lower == "-ec" || lower == "-e"):
				if i+1 < len(spelled) {
					found, _ := run(windowsCode(decodedCommand(spelled[i+1])), false)
					return found, nil, nil
				}
			case len(lower) > 1 && strings.HasPrefix("-file", lower):
				if i+1 < len(spelled) {
					for _, text := range rd.files(w, spelled[i+1]) {
						if found, _ := run(windowsCode(text), false); found != "" {
							return found, nil, nil
						}
					}
				}
				return "", nil, nil
			case strings.HasPrefix(lower, "-"):
			default:
				if name == "pwsh" {
					for _, text := range rd.files(w, arg) {
						if found, _ := run(windowsCode(text), false); found != "" {
							return found, nil, nil
						}
					}
					return "", nil, nil
				}
				found, _ := run(windowsCode(rest(i)), false)
				return found, nil, nil
			}
		}
		return "", nil, nil
	case name == "wsl":
		for i := 0; i < len(spelled); i++ {
			arg := spelled[i]
			switch {
			case arg == "-e" || arg == "--exec" || arg == "--":
				found, _ := run(rest(i+1), false)
				return found, nil, nil
			case arg == "-d" || arg == "-u" || arg == "--cd" || arg == "--distribution" || arg == "--user":
				i++
			case strings.HasPrefix(arg, "-"):
			default:
				found, _ := run(rest(i), false)
				return found, nil, nil
			}
		}
		return "", nil, nil
	}
	if wrapper, ok := runsRest[name]; ok {
		// The command the wrapper runs, read as a command of its own
		runs := func(rest []string) (found string, same []string, out *printed) {
			rd.apart(func() {
				if name == "parallel" {
					found, same, out = rd.parallel(w, rest, depth)
					return
				}
				found, same, out = rd.act(w, rest, nil, "", name == "xargs", piped, depth+1)
			})
			return found, same, out
		}
		positionals := wrapper.positionals
		root := ""
		for i := 0; i < len(args); i++ {
			arg := spelled[i]
			switch {
			case arg == "--":
				return rd.rooted(runs, args[i+1:], root, w, depth)
			case strings.HasPrefix(arg, "-") && len(arg) > 1:
				if wrapper.values[arg] {
					i++
				}
			case name == "env" && shell.Assigns(arg):
			case positionals > 0:
				if name == "chroot" {
					root = arg
				}
				positionals--
			default:
				return rd.rooted(runs, args[i:], root, w, depth)
			}
		}
		return "", nil, nil
	}
	return "", nil, nil
}

// The act of a command a wrapper runs, and for chroot, of it once more with each absolute path it names read under the new root, where the
// system finds it
func (rd *reading) rooted(runs func([]string) (string, []string, *printed), rest []string, root string, w *walk, depth int) (string, []string,
	*printed) {
	found, same, out := runs(rest)
	if found != "" || root == "" || root == "/" {
		return found, same, out
	}
	inside := make([]string, len(rest))
	for i, word := range rest {
		spelled := rd.first(word, depth)
		if filepath.IsAbs(native(spelled)) {
			spelled = filepath.Join(root, spelled)
		}
		inside[i] = strs.Quote(spelled)
	}
	if found, _, _ := runs(inside); found != "" {
		return found, nil, nil
	}
	return found, same, out
}

// Commands that run code they are handed beside the shells: eval, source, su, env -S, cmd, powershell, wsl, and the builtins that set
// aliases and positional parameters the reading keeps
var carriers = strs.Set("eval", "source", ".", "su", "runuser", "script", "sg", "env", "cmd", "powershell", "pwsh", "wsl", "alias", "set-alias",
	"new-alias", "sal", "nal", "set")

// Whether the program runs the command after its own options and operands
func wrapping(name string) bool {
	_, ok := runsRest[name]
	return ok
}

// Whether a file starts the way a script a shell runs does: not as a compiled program, and with a #! of a shell or none. NUL bytes do not
// keep bash or dash from running the rest
func scriptHead(path string) bool {
	f, _, err := openRegular(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	return n > 0 && !compiled(head[:n]) && shellScript(string(bytes.ReplaceAll(head[:n], []byte{0}, nil)))
}

// The act of GNU parallel: its command run with each argument after :::, or alone when it has none
func (rd *reading) parallel(w *walk, args []string, depth int) (string, []string, *printed) {
	at := slices.IndexFunc(args, func(arg string) bool { return rd.first(arg, depth) == ":::" })
	if at < 0 {
		return rd.act(w, args, nil, "", false, nil, depth+1)
	}
	for _, value := range args[at+1:] {
		if found, _, _ := rd.act(w, append(slices.Clone(args[:at]), value), nil, "", false, nil, depth+1); found != "" {
			return found, nil, nil
		}
	}
	return "", nil, nil
}

// Code of a powershell -EncodedCommand: base64 of UTF-16LE text. Empty when it is not
func decodedCommand(encoded string) string {
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil || len(data)%2 != 0 {
		return ""
	}
	units := make([]uint16, len(data)/2)
	for i := range units {
		units[i] = uint16(data[2*i]) | uint16(data[2*i+1])<<8
	}
	return string(utf16.Decode(units))
}

// Path a program word runs: the word itself when it names a path, otherwise the first file of its name, with an extension of PATHEXT on
// windows, in a folder of the PATH of the profile's commands. Empty when none is found
func (rd *reading) lookPath(word string) string {
	if word == "" {
		return ""
	}
	path := native(word)
	if strings.ContainsAny(word, `/\`) {
		for _, base := range rd.here {
			full := path
			if relative(path) || rooted(path) {
				full = under(base, path)
			}
			if _, written := rd.written[canonical(full)]; written || fsx.IsFile(full) {
				return full
			}
		}
		return ""
	}
	found := rd.lookAll(word)
	if len(found) == 0 {
		return ""
	}
	return found[0]
}

// Every file of the name in a folder of the PATH of the profile's commands, with an extension of PATHEXT on windows
func (rd *reading) lookAll(name string) []string {
	exts := []string{""}
	if runtime.GOOS == "windows" {
		exts = append(exts, strings.Split(strings.ToLower(cmp.Or(rd.getenv("PATHEXT"), ".com;.exe;.bat;.cmd")), ";")...)
	}
	var out []string
	for _, dir := range filepath.SplitList(rd.getenv("PATH")) {
		if dir == "" {
			continue
		}
		for _, ext := range exts {
			if full := filepath.Join(dir, name+ext); fsx.IsFile(full) && !slices.Contains(out, full) {
				out = append(out, full)
			}
		}
	}
	return out
}

// The identity of this process that a kill may name: its id, its group and session, its user and group, and the names and command line a
// process killer matches
type self struct {
	pid, group, session, uid, gid int
	users, names                  []string
	cmdline                       []string
}

// This process as a killer sees it, read once
var own = sync.OnceValue(func() self {
	s := self{pid: os.Getpid(), group: processGroup(), session: processSession(), uid: os.Getuid(), gid: os.Getgid(), users: []string{strconv.Itoa(os.Getuid())}}
	if u, err := user.Current(); err == nil {
		s.users = append(s.users, u.Username)
		if _, name, ok := strings.Cut(u.Username, `\`); ok {
			s.users = append(s.users, name)
		}
	}
	add := func(name string) {
		if name = strings.TrimSpace(name); name != "" && !slices.Contains(s.names, name) {
			s.names = append(s.names, name)
		}
	}
	if exe, err := os.Executable(); err == nil {
		add(filepath.Base(exe))
		add(strings.TrimSuffix(filepath.Base(exe), ".exe"))
		s.cmdline = append(s.cmdline, exe)
		if resolved := fsx.Resolved(exe); resolved != exe {
			add(filepath.Base(resolved))
			s.cmdline = append(s.cmdline, resolved)
		}
	}
	if comm, err := os.ReadFile("/proc/self/comm"); err == nil {
		add(string(comm))
	}
	if line, err := os.ReadFile("/proc/self/cmdline"); err == nil {
		s.cmdline = append(s.cmdline, strings.TrimSpace(strings.ReplaceAll(string(line), "\x00", " ")))
	}
	for _, name := range slices.Clone(s.names) {
		if len(name) > 15 {
			add(name[:15])
		}
	}
	return s
})

// Signals that kill nothing: 0 asks whether a process is there
func harmless(signal string) bool {
	signal = strings.ToUpper(strings.TrimPrefix(strings.TrimPrefix(signal, "-"), "SIG"))
	return signal == "0"
}

// Whether a kill reaches this process: kill of its id, of every process with -1 or of its group, pkill and pgrep's kin by a pattern, user,
// group, session, parent or pid file that picks it, killall by its name or by its user alone, taskkill, Stop-Process, tskill and wmic by its id
// or image name
func (rd *reading) kills(name string, args []string, depth int) bool {
	if !killers[name] {
		return false
	}
	me := own()
	spelled := make([]string, 0, len(args))
	for _, arg := range args {
		spelled = append(spelled, rd.first(arg, depth))
	}
	ids := func(texts []string) bool {
		for _, text := range texts {
			for _, field := range strings.FieldsFunc(text, func(r rune) bool { return r == ',' || strs.Space(r) }) {
				id, err := strconv.Atoi(field)
				if err != nil {
					continue
				}
				if id == me.pid || id == -1 || me.group > 1 && id == -me.group {
					return true
				}
			}
		}
		return false
	}
	switch name {
	case "kill":
		var operands []string
		options := true
		for i := 0; i < len(args); i++ {
			text := spelled[i]
			switch {
			case options && text == "--":
				options = false
			case options && (text == "-l" || text == "-L" || text == "--list" || text == "--table"):
				return false
			case options && (text == "-s" || text == "-n" || text == "--signal"):
				if i+1 < len(args) {
					if harmless(spelled[i+1]) {
						return false
					}
					i++
				}
			case options && strings.HasPrefix(text, "-") && len(operands) == 0 && i == 0:
				if harmless(text) {
					return false
				}
			default:
				for _, s := range rd.spell(args[i], depth) {
					operands = append(operands, s.text)
				}
			}
		}
		return ids(operands)
	case "pkill", "pgrep", "skill":
		if name == "pgrep" {
			return false
		}
		return rd.pkill(spelled, me)
	case "killall":
		return killall(spelled, me)
	case "taskkill", "tskill", "stop-process", "spps":
		for i, text := range spelled {
			lower := strings.ToLower(text)
			switch {
			case (lower == "/pid" || lower == "-id" || lower == "-pid") && i+1 < len(spelled):
				if ids(spelled[i+1 : i+2]) {
					return true
				}
			case (lower == "/im" || lower == "-name" || lower == "-processname") && i+1 < len(spelled):
				if namesMatch(spelled[i+1], me, true) {
					return true
				}
			case lower == "/fi" && i+1 < len(spelled):
				filter := strings.Fields(strings.ToLower(spelled[i+1]))
				if len(filter) == 3 && filter[1] == "eq" && (filter[0] == "pid" && ids(filter[2:]) || filter[0] == "imagename" && namesMatch(filter[2], me, true)) {
					return true
				}
			case !strings.HasPrefix(lower, "/") && !strings.HasPrefix(lower, "-") && (i == 0 || !strings.HasPrefix(spelled[i-1], "/") &&
				!strings.HasPrefix(spelled[i-1], "-")):
				if ids([]string{text}) || name == "tskill" && namesMatch(text, me, true) {
					return true
				}
			}
		}
	case "wmic":
		joined := strings.ToLower(strings.Join(spelled, " "))
		if !strings.Contains(joined, "delete") && !strings.Contains(joined, "terminate") {
			return false
		}
		for _, m := range wmicTarget.FindAllStringSubmatch(joined, -1) {
			if m[1] == "processid" && ids(m[2:3]) || m[1] == "name" && namesMatch(m[2], me, true) {
				return true
			}
		}
	}
	return false
}

// A process wmic names in its where clause, by id or by name
var wmicTarget = regexp.MustCompile(`(processid|name)\s*=\s*['"]?([^'"\s)]+)`)

// Commands that kill processes, and those that stop services
var (
	killers  = strs.Set("kill", "pkill", "pgrep", "skill", "killall", "taskkill", "tskill", "stop-process", "spps", "wmic")
	stoppers = strs.Set("systemctl", "launchctl", "sc", "net", "stop-service", "spsv", "restart-service", "suspend-service", "remove-service",
		"set-service", "sv", "service", "rc-service", "rc-update")
)

// Whether a name, a pattern with * or ?, picks this process, case folded where the system does
func namesMatch(pattern string, me self, fold bool) bool {
	for _, name := range me.names {
		p, n := pattern, name
		if fold {
			p, n = strings.ToLower(p), strings.ToLower(n)
		}
		if ok, err := filepath.Match(p, n); err == nil && ok || p == n || strings.TrimSuffix(p, ".exe") == strings.TrimSuffix(n, ".exe") {
			return true
		}
	}
	return false
}

// Whether pkill picks this process: every selector it is given names it, and its pattern, an extended regular expression, matches its name,
// or its command line with -f, when it has one
func (rd *reading) pkill(args []string, me self) bool {
	values := strs.Set("-g", "--pgroup", "-G", "--group", "-P", "--parent", "-s", "--session", "-t", "--terminal", "-u", "--euid", "-U", "--uid",
		"-F", "--pidfile", "--ns", "--nslist", "-d", "--delimiter", "--signal", "-O", "--older", "-r", "--runstates", "--cgroup")
	full, exact, ignore, inverse := false, false, false, false
	var pattern []string
	selectors := map[string][]string{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		option, inline, hasInline := strings.Cut(arg, "=")
		switch {
		case arg == "--":
			pattern = append(pattern, args[i+1:]...)
			i = len(args)
		case values[option]:
			value := inline
			if !hasInline && i+1 < len(args) {
				value = args[i+1]
				i++
			}
			if option == "--signal" && harmless(value) {
				return false
			}
			selectors[option] = append(selectors[option], strings.Split(value, ",")...)
		case arg == "-f" || arg == "--full":
			full = true
		case arg == "-x" || arg == "--exact":
			exact = true
		case arg == "-i" || arg == "--ignore-case":
			ignore = true
		case arg == "-v" || arg == "--inverse":
			inverse = true
		case strings.HasPrefix(arg, "-") && len(arg) > 1:
			if i == 0 && harmless(arg) {
				return false
			}
			if !strings.HasPrefix(arg, "--") {
				full = full || strings.Contains(arg[1:], "f")
				exact = exact || strings.Contains(arg[1:], "x")
				ignore = ignore || strings.Contains(arg[1:], "i")
				inverse = inverse || strings.Contains(arg[1:], "v")
			}
		default:
			pattern = append(pattern, arg)
		}
	}
	if len(pattern) == 0 && len(selectors) == 0 {
		return false
	}
	ints := func(list []string, want int) bool {
		return slices.ContainsFunc(list, func(v string) bool { n, err := strconv.Atoi(v); return err == nil && n == want && n != 0 })
	}
	for option, list := range selectors {
		var ok bool
		switch option {
		case "-g", "--pgroup":
			ok = ints(list, me.group)
		case "-G", "--group":
			ok = ints(list, me.gid)
		case "-P", "--parent":
			ok = ints(list, os.Getppid())
		case "-s", "--session":
			ok = ints(list, me.session)
		case "-u", "--euid", "-U", "--uid":
			ok = slices.ContainsFunc(list, func(v string) bool { return slices.Contains(me.users, v) })
		case "-F", "--pidfile":
			for _, file := range list {
				texts, _ := files(rd.here, file)
				for _, text := range texts {
					if id, err := strconv.Atoi(strings.TrimSpace(text)); err == nil && id == me.pid {
						ok = true
					}
				}
			}
		default:
			ok = true
		}
		if !ok {
			return false
		}
	}
	if len(pattern) == 0 {
		return true
	}
	expression := pattern[0]
	if exact {
		expression = "^(?:" + expression + ")$"
	}
	if ignore {
		expression = "(?i)" + expression
	}
	re, err := regexp.Compile(expression)
	subjects := me.names
	if full {
		subjects = slices.Concat(me.cmdline, me.names)
	}
	matched := slices.ContainsFunc(subjects, func(subject string) bool {
		return err == nil && re.MatchString(subject) || err != nil && strings.Contains(subject, pattern[0])
	})
	// -v picks every process the pattern does not match
	return matched != inverse
}

// Whether killall picks this process: by its name, a regular expression with -r, or every process of its user when it names none
func killall(args []string, me self) bool {
	values := strs.Set("-s", "--signal", "-u", "--user", "-o", "--older-than", "-y", "--younger-than", "-n", "--ns", "-Z", "--context")
	regex, ignore := false, false
	var names, users []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case values[arg]:
			if i+1 < len(args) {
				if (arg == "-s" || arg == "--signal") && harmless(args[i+1]) {
					return false
				}
				if arg == "-u" || arg == "--user" {
					users = append(users, args[i+1])
				}
				i++
			}
		case arg == "-r" || arg == "--regexp":
			regex = true
		case arg == "-I" || arg == "--ignore-case":
			ignore = true
		case strings.HasPrefix(arg, "-") && len(arg) > 1:
			if i == 0 && harmless(arg) {
				return false
			}
		default:
			names = append(names, arg)
		}
	}
	if len(users) > 0 && !slices.ContainsFunc(users, func(u string) bool { return slices.Contains(me.users, u) }) {
		return false
	}
	if len(names) == 0 {
		return len(users) > 0
	}
	for _, name := range names {
		if regex {
			expression := name
			if ignore {
				expression = "(?i)" + expression
			}
			if re, err := regexp.Compile(expression); err == nil && slices.ContainsFunc(me.names, re.MatchString) {
				return true
			}
			continue
		}
		if slices.ContainsFunc(me.names, func(n string) bool { return n == name || ignore && strings.EqualFold(n, name) }) {
			return true
		}
	}
	return false
}

// systemctl verbs that stop a unit, keep it from starting again, or change it in place, and those that stop every unit of the manager
var (
	unitStops = strs.Set("stop", "restart", "try-restart", "condrestart", "reload-or-restart", "try-reload-or-restart", "force-reload", "kill",
		"disable", "mask", "freeze", "set-property", "clean", "revert", "edit", "link", "preset", "reenable")
	managerStops = strs.Set("isolate", "exit", "soft-reboot", "rescue", "emergency", "halt", "poweroff", "reboot", "kexec", "default")
	// systemctl options that take the next word as their value
	systemctlValues = strs.Set("-t", "--type", "-p", "--property", "-s", "--signal", "--kill-whom", "--kill-value", "-H", "--host", "-M",
		"--machine", "--root", "--state", "--job-mode", "--what", "--timestamp", "-n", "--lines", "-o", "--output", "--image", "--preset-mode",
		"--boot-loader-menu", "--boot-loader-entry", "--reboot-argument", "--drop-in", "--when")
	// launchctl verbs that stop or unload a job
	launchctlStops = strs.Set("stop", "kill", "bootout", "unload", "remove", "disable")
	// runit sv verbs that leave a service down or signal it
	svStops = strs.Set("down", "d", "stop", "kill", "k", "exit", "x", "restart", "t", "term", "force-stop", "force-restart", "force-shutdown",
		"force-reload", "shutdown", "interrupt", "i", "hup", "h", "alarm", "a", "quit", "q", "usr1", "1", "usr2", "2", "pause", "p", "once", "o")
)

// Whether a command stops, restarts, kills, disables or changes in place the service that runs this process: systemctl and its unit, launchctl
// and its job, sc and net and PowerShell's service cmdlets and the windows service, sv and its runit service, service and rc-service
func (rd *reading) stopsService(name string, args []string, depth int) bool {
	if !stoppers[name] {
		return false
	}
	sup := supervision()
	if sup.Name == "" {
		return false
	}
	spelled := make([]string, 0, len(args))
	for _, arg := range args {
		spelled = append(spelled, rd.first(arg, depth))
	}
	unit := func(word string) bool {
		if word == "" {
			return false
		}
		if ok, err := filepath.Match(word, sup.Name); err == nil && ok {
			return true
		}
		base := strings.TrimSuffix(sup.Name, ".service")
		return word == base || strings.EqualFold(word, sup.Name) && sup.Kind == installer.Service || filepath.Base(word) == sup.Name ||
			filepath.Base(word) == sup.Name+".plist" || protects(native(word)) && strings.ContainsAny(word, `/\`)
	}
	var positional []string
	for i := 0; i < len(spelled); i++ {
		arg := spelled[i]
		switch {
		case name == "systemctl" && systemctlValues[arg]:
			i++
		case strings.HasPrefix(arg, "-") && len(arg) > 1:
		default:
			positional = append(positional, arg)
		}
	}
	if len(positional) == 0 {
		return false
	}
	verb := strings.ToLower(positional[0])
	switch name {
	case "systemctl":
		if managerStops[verb] {
			return true
		}
		return unitStops[verb] && slices.ContainsFunc(positional[1:], unit)
	case "launchctl":
		if verb == "kickstart" && !slices.Contains(spelled, "-k") {
			return false
		}
		return (launchctlStops[verb] || verb == "kickstart") && slices.ContainsFunc(positional[1:], func(word string) bool {
			return unit(word[strings.LastIndex(word, "/")+1:]) || unit(word)
		})
	case "sc":
		if strings.HasPrefix(verb, `\\`) && len(positional) > 1 {
			positional = positional[1:]
			verb = strings.ToLower(positional[0])
		}
		return (verb == "stop" || verb == "pause" || verb == "delete" || verb == "config" || verb == "failure") && len(positional) > 1 &&
			strings.EqualFold(positional[1], sup.Name)
	case "net":
		return (verb == "stop" || verb == "pause") && len(positional) > 1 && strings.EqualFold(strings.Join(positional[1:], " "), sup.Name)
	case "stop-service", "spsv", "restart-service", "suspend-service", "remove-service", "set-service":
		if name == "set-service" {
			joined := strings.ToLower(strings.Join(spelled, " "))
			if !strings.Contains(joined, "disabled") && !strings.Contains(joined, "stopped") {
				return false
			}
		}
		return slices.ContainsFunc(spelled, func(word string) bool {
			ok, err := filepath.Match(strings.ToLower(word), strings.ToLower(sup.Name))
			return err == nil && ok
		})
	case "sv":
		return svStops[verb] && slices.ContainsFunc(positional[1:], unit)
	case "service", "rc-service":
		return len(positional) > 1 && unit(positional[0]) && (unitStops[strings.ToLower(positional[1])] || strings.ToLower(positional[1]) == "zap")
	case "rc-update":
		return (verb == "del" || verb == "delete") && len(positional) > 1 && unit(positional[1])
	}
	return false
}

// One way the shell may spell a word: the text the program gets, and whether an unquoted *, ? or [ in it is left to match files
type spelling struct {
	text string
	glob bool
}

// The first spelling of a word, empty when it has none. Spellings past maxSpellings never change the first, so leaving them unread does
// not count
func (rd *reading) first(word string, depth int) string {
	cuts, truncations := rd.cuts, rd.truncations
	spelled := rd.spell(word, depth)
	rd.cuts -= rd.truncations - truncations
	rd.truncations = truncations
	if rd.cuts < cuts {
		rd.cuts = cuts
	}
	if len(spelled) > 0 {
		return spelled[0].text
	}
	return ""
}

// Ways a word, as written, reaches the program: its braces, ~, variables, parameter forms and the substitutions the reading can work out put
// in, quotes and escapes taken off, an unquoted expansion split into its fields. A part the reading cannot work out is left empty. At most
// maxSpellings, the rest counted as unread
func (rd *reading) spell(word string, depth int) []spelling {
	var out []spelling
	alternatives, whole := braced(word, 0)
	if !whole {
		rd.truncate()
	}
	for _, alternative := range alternatives {
		out = append(out, rd.spellOne(alternative, depth)...)
		if len(out) > maxSpellings {
			rd.truncate()
			return out[:maxSpellings]
		}
	}
	return out
}

// Counts spellings left past maxSpellings as unread
func (rd *reading) truncate() {
	rd.cuts++
	rd.truncations++
}

// The words brace expansion makes of a word, {a,b} and {1..3} outside quotes, nested and one after another, at most maxSpellings, and
// whether that is all of them
func braced(word string, level int) ([]string, bool) {
	open, end, items := braceAt(word)
	if open < 0 {
		return []string{word}, true
	}
	if level > maxBraces || len(items) > maxSpellings {
		return []string{word}, false
	}
	var out []string
	for _, item := range items {
		expansions, whole := braced(word[:open]+item+word[end+1:], level+1)
		if !whole {
			return out, false
		}
		for _, expanded := range expansions {
			if len(out) >= maxSpellings {
				return out, false
			}
			out = append(out, expanded)
		}
	}
	return out, true
}

// Where the first brace expression of a word outside quotes opens and closes, and the words it stands for. -1 when there is none
func braceAt(word string) (open, end int, items []string) {
	for i := 0; i < len(word); i++ {
		switch c := word[i]; {
		case c == '\\':
			i++
		case c == '\'':
			if j := strings.IndexByte(word[i+1:], '\''); j >= 0 {
				i += j + 1
			}
		case c == '"':
			for i++; i < len(word) && word[i] != '"'; i++ {
				if word[i] == '\\' {
					i++
				}
			}
		case c == '$' && i+1 < len(word) && (word[i+1] == '{' || word[i+1] == '('):
			if j := closing(word, i+1); j > 0 {
				i = j
			}
		case c == '{':
			level, start := 0, i+1
			var parts []string
			for j := i + 1; j < len(word); j++ {
				switch word[j] {
				case '\\':
					j++
				case '{':
					level++
				case ',':
					if level == 0 {
						parts = append(parts, word[start:j])
						start = j + 1
					}
				case '}':
					if level > 0 {
						level--
						continue
					}
					if len(parts) > 0 {
						return i, j, append(parts, word[start:j])
					}
					if sequence := sequenceOf(word[i+1 : j]); sequence != nil {
						return i, j, sequence
					}
					j = len(word)
				}
			}
		}
	}
	return -1, -1, nil
}

// Words of a brace sequence such as 1..5, a..e or 1..10..2, nil when it is none, one past maxSpellings when it has more
func sequenceOf(text string) []string {
	parts := strings.Split(text, "..")
	if len(parts) < 2 || len(parts) > 3 {
		return nil
	}
	step := 1
	if len(parts) == 3 {
		n, err := strconv.Atoi(parts[2])
		if err != nil || n == 0 {
			return nil
		}
		step = max(n, -n)
	}
	from, err1 := strconv.Atoi(parts[0])
	to, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		if len(parts[0]) != 1 || len(parts[1]) != 1 {
			return nil
		}
		from, to = int(parts[0][0]), int(parts[1][0])
		var out []string
		for c := from; (from <= to && c <= to || from > to && c >= to) && len(out) <= maxSpellings; c += step * cmp.Compare(to, from+0) {
			out = append(out, string(rune(c)))
			if from == to {
				break
			}
		}
		return out
	}
	var out []string
	for n := from; (from <= to && n <= to || from > to && n >= to) && len(out) <= maxSpellings; n += step * cmp.Compare(to, from+0) {
		out = append(out, strconv.Itoa(n))
		if from == to {
			break
		}
	}
	return out
}

// Offset of the ) or } closing the ( or { at open, quotes and nesting read, -1 when it does not close
func closing(text string, open int) int {
	want, nest := byte(')'), byte('(')
	if text[open] == '{' {
		want, nest = '}', '{'
	}
	level := 0
	for i := open; i < len(text); i++ {
		switch c := text[i]; {
		case c == '\\':
			i++
		case c == '\'':
			if j := strings.IndexByte(text[i+1:], '\''); j >= 0 {
				i += j + 1
			} else {
				return -1
			}
		case c == '"':
			for i++; i < len(text) && text[i] != '"'; i++ {
				if text[i] == '\\' {
					i++
				}
			}
		case c == nest:
			level++
		case c == want:
			level--
			if level == 0 {
				return i
			}
		}
	}
	return -1
}

// Spellings of one word without braces: the alternatives of each expansion in it crossed, at most maxSpellings
func (rd *reading) spellOne(word string, depth int) []spelling {
	outs := []string{""}
	glob := false
	add := func(text string) {
		for i := range outs {
			outs[i] += text
		}
	}
	fork := func(alternatives []string, quoted bool) {
		if !quoted {
			var fields []string
			for _, alternative := range alternatives {
				if split := strings.Fields(alternative); len(split) > 0 {
					fields = append(fields, split...)
				} else {
					fields = append(fields, "")
				}
				glob = glob || strings.ContainsAny(alternative, "*?[")
			}
			alternatives = fields
		}
		if len(alternatives) == 0 {
			alternatives = []string{""}
		}
		var next []string
		for _, out := range outs {
			for _, alternative := range alternatives {
				if len(next) >= maxSpellings {
					rd.truncate()
					break
				}
				next = append(next, out+alternative)
			}
		}
		outs = next
	}
	i := 0
	if strings.HasPrefix(word, "~") {
		end := strings.IndexAny(word, `/`)
		if end < 0 {
			end = len(word)
		}
		if home, ok := rd.tilde(word[1:end]); ok {
			add(home)
			i = end
		}
	}
	quoted := false
	for i < len(word) {
		c := word[i]
		switch {
		case c == '\\' && !quoted:
			if i+1 < len(word) && word[i+1] != '\n' {
				add(word[i+1 : i+2])
			}
			i += 2
		case c == '\\' && quoted:
			if i+1 < len(word) && strings.IndexByte("$`\"\\\n", word[i+1]) >= 0 {
				if word[i+1] != '\n' {
					add(word[i+1 : i+2])
				}
				i += 2
			} else {
				add(`\`)
				i++
			}
		case c == '\'' && !quoted:
			end := strings.IndexByte(word[i+1:], '\'')
			if end < 0 {
				add(word[i+1:])
				i = len(word)
			} else {
				add(word[i+1 : i+1+end])
				i += end + 2
			}
		case c == '"':
			quoted = !quoted
			i++
		case c == '$':
			n, alternatives := rd.dollar(word[i:], quoted, depth)
			if n == 0 {
				add("$")
				i++
				continue
			}
			fork(alternatives, quoted)
			i += n
		case c == '`':
			end := i + 1
			for end < len(word) && word[end] != '`' {
				if word[end] == '\\' {
					end++
				}
				end++
			}
			inner := strings.ReplaceAll(word[i+1:min(end, len(word))], "\\`", "`")
			fork(rd.substitute(inner, quoted, depth), quoted)
			i = end + 1
		default:
			if !quoted && (c == '*' || c == '?' || c == '[') {
				glob = true
			}
			add(word[i : i+1])
			i++
		}
	}
	out := make([]spelling, len(outs))
	for k, text := range outs {
		out[k] = spelling{text: text, glob: glob}
	}
	return out
}

// Home a ~ at the start of a word names: the profile's command home for ~, the user's for ~name. false for ~+, ~- and a user not known
func (rd *reading) tilde(name string) (string, bool) {
	switch name {
	case "":
		home := strings.TrimSpace(rd.getenv("HOME"))
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		return home, home != ""
	case "+", "-":
		return "", false
	}
	if u, err := user.Lookup(name); err == nil && u.HomeDir != "" {
		return u.HomeDir, true
	}
	return "", false
}

// How much of the text a $ at its start takes and the values it stands for: arithmetic, a substitution, a parameter form, a variable. 0
// when the $ is a $ of its own
func (rd *reading) dollar(text string, quoted bool, depth int) (int, []string) {
	if len(text) < 2 {
		return 0, nil
	}
	switch c := text[1]; {
	case strings.HasPrefix(text, "$(("):
		end := strings.Index(text, "))")
		if end < 0 {
			return 0, nil
		}
		inner := strings.TrimSpace(text[3:end])
		if _, err := strconv.Atoi(inner); err == nil {
			return end + 2, []string{inner}
		}
		name := strings.TrimPrefix(inner, "$")
		if validName(name) {
			return end + 2, rd.values(name)
		}
		return end + 2, []string{""}
	case c == '(':
		end := closing(text, 1)
		if end < 0 {
			return 0, nil
		}
		return end + 1, rd.substitute(text[2:end], quoted, depth)
	case c == '{':
		end := closing(text, 1)
		if end < 0 {
			return 0, nil
		}
		return end + 1, rd.parameter(text[2:end], depth)
	case c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z':
		end := 2
		for end < len(text) && (text[end] == '_' || text[end] >= 'A' && text[end] <= 'Z' || text[end] >= 'a' && text[end] <= 'z' ||
			text[end] >= '0' && text[end] <= '9') {
			end++
		}
		return end, rd.values(text[1:end])
	case c >= '1' && c <= '9' || c == '@' || c == '*':
		return 2, rd.values(text[1:2])
	case strings.IndexByte("#?-$!0", c) >= 0:
		return 2, []string{""}
	case c == '"' || c == '\'':
		return 1, []string{""}
	}
	return 0, nil
}

// Whether the text is a variable name
func validName(text string) bool {
	if text == "" || text[0] >= '0' && text[0] <= '9' {
		return false
	}
	return strings.IndexFunc(text, func(r rune) bool {
		return r != '_' && !(r >= 'A' && r <= 'Z') && !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9')
	}) < 0
}

// Values of a ${...} parameter form: the value itself, a default, an alternative, a prefix or suffix taken off, a pattern replaced, a part,
// or the case changed. The value and its changed forms where the change can't be worked out
func (rd *reading) parameter(inner string, depth int) []string {
	if strings.HasPrefix(inner, "#") && len(inner) > 1 {
		return []string{""}
	}
	if name, ok := strings.CutPrefix(inner, "!"); ok {
		if validName(name) {
			out := []string{""}
			for _, ref := range rd.values(name) {
				if validName(ref) {
					out = append(out, rd.values(ref)...)
				}
			}
			return out
		}
		return []string{""}
	}
	end := 0
	switch {
	case strings.HasPrefix(inner, "@") || strings.HasPrefix(inner, "*"):
		end = 1
	case inner != "" && inner[0] >= '0' && inner[0] <= '9':
		for end < len(inner) && inner[end] >= '0' && inner[end] <= '9' {
			end++
		}
	default:
		for end < len(inner) && (inner[end] == '_' || inner[end] >= 'A' && inner[end] <= 'Z' || inner[end] >= 'a' && inner[end] <= 'z' ||
			end > 0 && inner[end] >= '0' && inner[end] <= '9') {
			end++
		}
	}
	if end == 0 {
		return []string{""}
	}
	name, op := inner[:end], inner[end:]
	values := rd.values(name)
	set := slices.ContainsFunc(values, func(v string) bool { return v != "" })
	word := func(text string) []string { return texts(rd.spell(text, depth+1)) }
	switch {
	case op == "":
		return values
	case strings.HasPrefix(op, "["):
		return []string{""}
	case strings.HasPrefix(op, ":-"), strings.HasPrefix(op, ":="), strings.HasPrefix(op, "-"), strings.HasPrefix(op, "="):
		fallback := strings.TrimLeft(op, ":")[1:]
		if set {
			return values
		}
		out := word(fallback)
		if strings.Contains(op[:min(len(op), 2)], "=") && len(out) > 0 {
			rd.set[name] = out[0]
		}
		return out
	case strings.HasPrefix(op, ":+"), strings.HasPrefix(op, "+"):
		if set {
			return word(strings.TrimLeft(op, ":")[1:])
		}
		return []string{""}
	case strings.HasPrefix(op, ":?"), strings.HasPrefix(op, "?"):
		return values
	case strings.HasPrefix(op, "##"), strings.HasPrefix(op, "#"), strings.HasPrefix(op, "%%"), strings.HasPrefix(op, "%"):
		longest := strings.HasPrefix(op, "##") || strings.HasPrefix(op, "%%")
		pattern := strings.TrimLeft(op, "#%")
		var out []string
		for _, value := range values {
			for _, p := range word(pattern) {
				out = append(out, stripped(value, p, op[0] == '#', longest))
			}
		}
		return out
	case strings.HasPrefix(op, "/"):
		body := op[1:]
		mode := byte(0)
		if body != "" && strings.IndexByte("/#%", body[0]) >= 0 {
			mode, body = body[0], body[1:]
		}
		pattern, replacement, _ := strings.Cut(body, "/")
		var out []string
		for _, value := range values {
			for _, p := range word(pattern) {
				for _, r := range word(replacement) {
					out = append(out, substituted(value, p, r, mode))
				}
			}
		}
		return out
	case strings.HasPrefix(op, ":"):
		offset, length, hasLength := strings.Cut(strings.TrimSpace(op[1:]), ":")
		from, err := strconv.Atoi(strings.TrimSpace(offset))
		if err != nil {
			return values
		}
		var out []string
		for _, value := range values {
			start := from
			if start < 0 {
				start = max(len(value)+start, 0)
			}
			start = min(start, len(value))
			stop := len(value)
			if hasLength {
				n, err := strconv.Atoi(strings.TrimSpace(length))
				if err != nil {
					out = append(out, value)
					continue
				}
				if n < 0 {
					stop = max(len(value)+n, start)
				} else {
					stop = min(start+n, len(value))
				}
			}
			out = append(out, value[start:stop])
		}
		return out
	}
	var out []string
	for _, value := range values {
		out = append(out, value, strings.ToUpper(value), strings.ToLower(value))
	}
	return out
}

// Regular expression of a shell pattern: * any run, ? any character, [...] a class, every other character itself
func patternExpression(pattern string) string {
	var b strings.Builder
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; c {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		case '[':
			end := strings.IndexByte(pattern[i+1:], ']')
			if end < 0 {
				b.WriteString(`\[`)
				continue
			}
			class := pattern[i+1 : i+1+end]
			if strings.HasPrefix(class, "!") {
				class = "^" + class[1:]
			}
			b.WriteString("[" + strings.ReplaceAll(class, `\`, `\\`) + "]")
			i += end + 1
		case '\\':
			if i+1 < len(pattern) {
				i++
				b.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
			}
		default:
			b.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
		}
	}
	return b.String()
}

// Value with the shortest or longest prefix or suffix the pattern matches taken off
func stripped(value, pattern string, prefix, longest bool) string {
	re, err := regexp.Compile(`^(?s:` + patternExpression(pattern) + `)$`)
	if err != nil {
		return value
	}
	for k := range len(value) + 1 {
		n := k
		if longest {
			n = len(value) - k
		}
		if prefix && re.MatchString(value[:n]) {
			return value[n:]
		}
		if !prefix && re.MatchString(value[len(value)-n:]) {
			return value[:len(value)-n]
		}
	}
	return value
}

// Value with the longest match of the pattern replaced: the first, every one, or only at the start or the end
func substituted(value, pattern, replacement string, mode byte) string {
	expression := patternExpression(pattern)
	switch mode {
	case '#':
		expression = `^(?:` + expression + `)`
	case '%':
		expression = `(?:` + expression + `)$`
	}
	re, err := regexp.CompilePOSIX(expression)
	if err != nil || pattern == "" {
		return value
	}
	if mode == '/' {
		return re.ReplaceAllLiteralString(value, replacement)
	}
	if loc := re.FindStringIndex(value); loc != nil {
		return value[:loc[0]] + replacement + value[loc[1]:]
	}
	return value
}

// Values a command substitution stands for: what the reading works out its code prints, an empty value when it can't. Unquoted, each field
// is a value of its own; quoted, the whole output too
func (rd *reading) substitute(inner string, quoted bool, depth int) []string {
	if depth >= maxDepth {
		// Nested deeper than the reading reads
		rd.cuts++
		return []string{""}
	}
	output := rd.output(strings.TrimSpace(inner), depth+1)
	if output == nil {
		return []string{""}
	}
	if !quoted {
		return output
	}
	return unique(append([]string{strings.TrimRight(strings.Join(output, "\n"), "\n")}, output...))
}

// Programs whose output is part of their input, so a substitution through them prints what the command before them printed
var passThrough = strs.Set("head", "tail", "sort", "uniq", "cat", "tac", "grep", "egrep", "fgrep", "rg", "tee")

// What the code of a substitution prints, line by line or field by field, as far as the reading works it out: echo and printf, which,
// command -v, type and where looking a name up on the PATH, realpath, readlink, dirname and basename, pwd, cat of a file and $(<file), ls,
// find's roots, pgrep and pidof naming this process. Each command of a list prints in turn, and a pipeline prints what its first command
// prints when the rest only pass it on. nil when it can't be worked out
func (rd *reading) output(code string, depth int) []string {
	if code == "" {
		return nil
	}
	if file, ok := strings.CutPrefix(code, "<"); ok {
		var out []string
		for _, s := range rd.spell(strings.TrimSpace(file), depth) {
			for _, base := range rd.here {
				text, ok, big := readText(under(base, native(s.text)))
				if big {
					rd.cuts++
				}
				if ok {
					out = append(out, strings.Fields(text)...)
				}
			}
		}
		return out
	}
	var out []string
	known := false
	var through bool
	for _, part := range lineParts(code) {
		words, _, _ := rd.tokens(part.segment)
		if len(words) == 0 {
			continue
		}
		name := commandName(rd.first(words[0], depth))
		if through {
			if !passThrough[name] {
				return nil
			}
			through = part.joiner == "|"
			continue
		}
		printed := rd.printsOf(name, words[1:], depth)
		if printed == nil {
			return nil
		}
		out, known = append(out, printed...), true
		through = part.joiner == "|"
	}
	if !known {
		return nil
	}
	return out
}

// What one command of a substitution prints, nil when the reading can't tell
func (rd *reading) printsOf(name string, args []string, depth int) []string {
	operands := texts(rd.operands(args, depth))
	all := make([]string, 0, len(args))
	for _, arg := range args {
		all = append(all, texts(rd.spell(arg, depth))...)
	}
	switch name {
	case "echo", "printf":
		out := []string{""}
		for _, text := range all {
			if text == "-n" || text == "-e" || text == "-E" {
				continue
			}
			out = append(out, strings.Fields(strings.NewReplacer(`\n`, " ", `\t`, " ").Replace(text))...)
		}
		if len(out) > 1 {
			out = out[1:]
		}
		return out
	case "which", "where", "whereis":
		var out []string
		for _, operand := range operands {
			out = append(out, rd.lookAll(operand)...)
		}
		return out
	case "command", "type", "hash":
		var out []string
		for _, operand := range operands {
			out = append(out, rd.lookAll(operand)...)
		}
		return out
	case "realpath", "readlink", "grealpath", "greadlink":
		var out []string
		for _, operand := range operands {
			for _, base := range rd.here {
				full := under(base, native(operand))
				out = append(out, fsx.Resolved(full))
				if target, err := os.Readlink(full); err == nil {
					out = append(out, under(filepath.Dir(full), target))
				}
			}
		}
		return out
	case "dirname":
		var out []string
		for _, operand := range operands {
			out = append(out, filepath.Dir(operand))
		}
		return out
	case "basename":
		if len(operands) == 0 {
			return nil
		}
		return []string{filepath.Base(operands[0])}
	case "pwd":
		return slices.Clone(rd.here)
	case "cat", "head", "tail":
		var out []string
		for _, operand := range operands {
			for _, base := range rd.here {
				text, ok, big := readText(under(base, native(operand)))
				if big {
					rd.cuts++
				}
				if ok {
					out = append(out, strings.Fields(text)...)
				}
			}
		}
		return out
	case "ls":
		if len(operands) == 0 {
			operands = []string{"."}
		}
		var out []string
		for _, operand := range operands {
			for _, base := range rd.here {
				full := under(base, native(operand))
				if fsx.IsDir(full) {
					names, whole := listing(full)
					if !whole {
						rd.cuts++
					}
					out = append(out, names...)
				} else {
					out = append(out, operand)
				}
			}
		}
		return out
	case "find":
		var out []string
		for _, s := range rd.roots(args, depth) {
			out = append(out, s.text)
		}
		return out
	case "pgrep", "pidof":
		me := own()
		if name == "pidof" && slices.ContainsFunc(operands, func(o string) bool { return namesMatch(o, me, false) }) ||
			name == "pgrep" && rd.pkill(all, me) {
			return []string{strconv.Itoa(me.pid)}
		}
		return []string{""}
	case "printenv":
		var out []string
		for _, operand := range operands {
			out = append(out, rd.values(operand)...)
		}
		return out
	}
	return nil
}
