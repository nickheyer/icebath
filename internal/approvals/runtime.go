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

// Inspect shell commands for operations that delete, overwrite, stop, or uninstall icebath's running binary, process, service, or package across wrappers, evals, scripts, and cd transitions.

var (
	// Separators preserved to track cwd transitions across subsequent segments.
	runtimeSeparators = regexp.MustCompile(`\n|&&|\|\||[;|]`)
	// Leading command wrappers tracked when lexer budget is exceeded.
	runtimePrefixes = strs.Set("sudo", "command", "nohup", "exec", "env", "nice", "time")
	posixDrive      = regexp.MustCompile(`^/(?:(mnt)/)?([a-zA-Z])/([^\n]+)\n?$`)
	// Comment delimiter that can hide command separators after cd.
	runtimeComment = regexp.MustCompile(`(?:^|[` + strs.SpaceClass + `;&|()])#`)
	// Parameter reference to HOME.
	homeNamed = regexp.MustCompile(`\bHOME\b`)
	// Shell builtins that change working directory.
	directoryWords = regexp.MustCompile(`cd|pushd|popd`)
	// Windows cmd.exe cd flags such as /d.
	driveOption = regexp.MustCompile(`^/[A-Za-z]$`)
)

const (
	// Maximum candidate working directories retained per walk before pruning to the unknown fallback plus newest half.
	maxCwds = 8
	// Maximum recursion depth across nested command strings, scripts, substitutions, functions, and aliases.
	maxDepth = 3
	// Maximum expanded word spellings evaluated before marking excess spellings unread.
	maxSpellings = 1024
	// Maximum byte length of any single expanded word spelling before marking unread.
	maxWordBytes = 64 << 10
	// Maximum brace expansion nesting depth.
	maxBraces = 8
	// Maximum bytes read from a script or substitution source file before marking unread.
	maxScript = 1 << 20
)

// Descriptions returned for detected actions targeting icebath's runtime.
const (
	// Binary or parent directory deletion.
	runtimeTarget = "this runtime's own icebath binary"
	// Move, overwrite, link, or permission change.
	runtimeReplaced = "this runtime's own icebath binary through a move, overwrite, link or permission change"
	// Process kill or service stop/disable/edit.
	runtimeStopped = "this runtime's own icebath process or the service that runs it"
	// Package manager removal or replacement.
	runtimeUninstalled = "this runtime's own icebath binary through the package manager that installed it"
	// Incomplete inspection caused by nesting, size, expansion, or archive/lockfile bounds.
	runtimeUnread = "this runtime's own icebath binary when a command cannot be inspected completely"
)

// runtimeVerdict formats the refusal description, rule label, and explanation for a detected runtime action.
func runtimeVerdict(target string) (description, rule, detail string) {
	switch target {
	case runtimeUnread:
		return "a command that may delete, replace or stop " + runtimeUnread, "may reach " + runtimeUnread,
			"It runs code, a script, a list of words, or an install source that exceeds inspection limits and may " +
				"delete, replace, or stop icebath's own binary, which is always blocked. Run it in smaller pieces."
	case runtimeReplaced:
		return "a move, overwrite, link or permission change of " + runtimeTarget, "replaces " + runtimeTarget,
			"It moves, overwrites, links or changes the permissions of icebath's own binary, which is always blocked."
	case runtimeStopped:
		return "a stop of " + runtimeStopped, "stops " + runtimeStopped,
			"It kills icebath's own process or stops, disables or edits the service running it, which is always blocked."
	case runtimeUninstalled:
		return "a package manager removal or replacement of " + runtimeTarget, "uninstalls " + runtimeTarget,
			"It asks the package manager that installed icebath to remove or replace its binary, which is always blocked."
	}
	return "recursive/any delete targeting " + runtimeTarget, "deletes " + runtimeTarget, "It deletes icebath's own binary, which is always blocked."
}

// native normalizes Git Bash (/c/...) and WSL (/mnt/c/...) paths on Windows and forwards slashes elsewhere.
func native(path string) string {
	if runtime.GOOS != "windows" {
		return path
	}
	if m := posixDrive.FindStringSubmatch(path); m != nil {
		path = m[2] + `:\` + m[3]
	}
	return strings.ReplaceAll(path, "/", `\`)
}

// canonical resolves path against the process directory, following symlinks and folding case on case-insensitive filesystems.
func canonical(path string) string {
	if path == "" {
		return ""
	}
	return fsx.Fold(fsx.Resolved(path))
}

// Current running icebath executable in canonical form.
var program = func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return canonical(exe)
}()

// sameOrWithin reports whether a and b are equal or one contains the other.
func overlap(a, b string) bool {
	return a != "" && b != "" && (fsx.Within(a, b) || fsx.Within(b, a))
}

// runtimeShielded stores canonical and disk-resolved variants of protected paths and their ancestors for symlink/hardlink/mount matching.
type guarded struct {
	path  string
	files []os.FileInfo
}

// Cache of shielded runtime paths invalidated when program or active service changes.
var guards struct {
	sync.Mutex
	of  string
	sup installer.Supervisor
	all []guarded
}

// Service descriptor for the running icebath process.
var supervision = installer.Supervised

// shielded returns guarded path entries for the current binary and its managing service files.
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

// serviceFiles returns files defining the current process's service (systemd, launchd, runit; empty for Windows services).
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

// protectedPath reports whether path resolves to or within a protected binary, service file, or ancestor directory across symlinks, hardlinks, or mounts.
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
	// Match paths inside guarded directories via alternate spellings of ancestor directories.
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

// RuntimePath reports whether path targets icebath's running binary, service unit files, or ancestor directories (protected against writes, moves, or deletes).
func Protects(path string) bool {
	return protects(path)
}

// driveRelative reports whether path is Windows drive-relative (\x or /x without a drive letter).
func rooted(path string) bool {
	return runtime.GOOS == "windows" && path != "" && (path[0] == '\\' || path[0] == '/') && !filepath.IsAbs(path)
}

// relativeToCwd reports whether path depends on the shell's current working directory.
func relative(path string) bool {
	return path != "" && !filepath.IsAbs(path) && !rooted(path)
}

// cleanCdTarget cleans a cd destination relative to cwd, returning "" if empty or unresolvable.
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

// under resolves operand relative to cwd while preserving trailing symlinks for physical path checks.
func under(base, path string) string {
	switch {
	case base == "" || filepath.IsAbs(path):
		return path
	case rooted(path):
		return filepath.VolumeName(base) + path
	}
	return strings.TrimRight(base, "/"+string(filepath.Separator)) + string(filepath.Separator) + path
}

// commandEnviron returns the command environment map (initialized from profile config with ICEBATH_REAL_HOME added when HOME differs).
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

// lineEnv extracts leading variable assignments (X=val or export X=val) from a segment, or nil if other statements appear.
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

// Shell builtins that modify variable state for named arguments.
var declarers = strs.Set("export", "readonly", "declare", "typeset", "local")

// stripPrefixes strips leading prefix keywords and variable assignments from tokens.
func unprefixed(words []string) []string {
	for len(words) > 0 && (runtimePrefixes[words[0]] || !strings.HasPrefix(words[0], "-") && !strings.HasPrefix(words[0], "/") &&
		shell.Assigns(words[0])) {
		words = words[1:]
	}
	return words
}

// movesShell reports whether tokens invoke the shell's own cd, pushd, or popd builtin (excluding external paths and wrappers).
func moves(words []string) bool {
	name := words[0]
	if runtime.GOOS == "windows" {
		name = strings.ToLower(name)
	}
	return name == "cd" || name == "pushd" || name == "popd"
}

// mentionsCd reports whether text contains a standalone cd, pushd, or popd command word.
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

// wordChar reports whether b is valid inside an identifier or command path.
func pathRune(r rune) bool {
	return r != utf8.RuneError && (unicode.IsLetter(r) || unicode.IsNumber(r) || strings.ContainsRune("_./-", r))
}

// cdEffect computes candidate working directories produced by cd, pushd, or popd.
type change struct {
	// Resolved absolute or cwd-relative directory, or "" when unknown.
	target string
	// Speculative destination expanded from known variables alongside unknown fallback cwd.
	guess string
	// Requires <= 1 operand and valid bash flags; moves only when target is enterable.
	plain bool
	// With -P, resolve symlinks so subsequent .. follows physical directories and keep fallback unknown cwd.
	physical bool
}

// resolveMover resolves cd/pushd/popd operands, falling back to unknown cwd on stack/quoted/globbed/unexpanded targets.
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
			// ~+, ~-, unknown ~user, or quoted/escaped ~ resolves literally or requires shell expansion.
			return change{}
		case !homeKnown:
			return change{guess: native(expanded)}
		}
	}
	return change{target: native(expanded), plain: len(operands) <= 1 && !slices.ContainsFunc(options, func(o string) bool { return o != "-L" }),
		physical: slices.ContainsFunc(options, func(o string) bool { return strings.HasPrefix(o, "-") && strings.Contains(o, "P") })}
}

// expandCdVars substitutes known variables into target, returning "" if unknown variables or shell syntax remain.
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

// walk tracks candidate shell working directories across command segments, using "" for unknown cwd.
type walk struct {
	// Candidate directories for the current segment and accumulated directories across the active &&/|| chain.
	cwds, seen []string
	// Directories used to resolve relative operands when current cwd is unknown.
	unknown []string
	// True while preceding list commands succeeded; an earlier || can skip a subsequent cd.
	certain, or bool
	// True until an earlier command may have created or deleted directories.
	trusted bool
	// CDPATH makes relative cd targets ambiguous; comments can mask trailing separators.
	cdpath, commented bool
	// Separator immediately preceding the current command segment.
	joiner string
	// Piped output from the preceding command (non-nil only after '|').
	piped *printed
}

// newWalk initializes a walk anchored at cwd (or the process cwd when empty).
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

// nested creates a sub-walk inheriting the current candidate directories for nested evaluation.
func (w *walk) nested(text string) *walk {
	return &walk{cwds: slices.Clone(w.cwds), seen: slices.Clone(w.cwds), unknown: w.unknown, certain: true, trusted: w.trusted, cdpath: w.cdpath,
		commented: runtimeComment.MatchString(text)}
}

// applyCd applies a cdEffect to candidate working directories.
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
		// Missing directories leave cwd unchanged while no folder mutation could have occurred; otherwise preserve fallback unknown cwd.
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

// step advances walk state after executing a command segment along separator.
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

// bases returns non-empty candidate directories, substituting the walk's starting and process directories for "".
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

// compactDirs deduplicates candidate directories and caps the slice at maxCwds (keeping "" plus the newest half on overflow).
func capped(cwds []string) []string {
	kept := unique(cwds)
	if len(kept) <= maxCwds {
		return kept
	}
	return unique(slices.Concat([]string{""}, kept[len(kept)-maxCwds/2:]))
}

// appendUnique appends dirs to dst without duplicates.
func unique(dirs []string) []string {
	out := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		if !slices.Contains(out, dir) {
			out = append(out, dir)
		}
	}
	return out
}

// segment pairs a command fragment with its following separator.
type linePart struct{ segment, joiner string }

// splitSegments splits command into segments and trailing separators.
func lineParts(command string) []linePart {
	var parts []linePart
	at := 0
	for _, separator := range runtimeSeparators.FindAllStringIndex(command, -1) {
		parts = append(parts, linePart{command[at:separator[0]], command[separator[0]:separator[1]]})
		at = separator[1]
	}
	return append(parts, linePart{command[at:], ""})
}

// deletesRuntime inspects command from cwd for actions targeting icebath's binary, process, service, or package, returning runtimeUnread if bounds are exceeded and an unread portion references icebath.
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
		// Exceeded inspection limits trigger runtimeUnread only when unread portions reference icebath.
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

// Maximum bytes read from an oversized file while scanning for runtime identifiers.
const maxBig = 64 << 20

// Maximum words expanded from an unread brace expression while scanning for runtime identifiers.
const maxBraced = 1 << 20

// unreadableNamesRuntime checks whether an uninspected command references icebath via word spellings, standalone identifiers, unquoted tokens, or brace expansions.
func unreadNames(cfg *config.Config, cwd, command string) bool {
	return NamesRuntime(cfg, cwd, true, command) || holdsName(unquoted(command)) || bracedNames(command)
}

// bracedNamesRuntime scans unquoted brace expressions up to maxBraces levels and maxBraced words for runtime identifiers.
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

// printed carries piped operands and text across pipeline segments.
func newReading(l shell.Lexer, coarse bool, env func(string) string, command string) *reading {
	return &reading{l: l, coarse: coarse, env: env, set: map[string]string{}, lists: map[string][]string{}, listsCut: map[string]bool{},
		functions: map[string]string{}, aliases: map[string]string{}, homeKnown: !homeNamed.MatchString(command), written: map[string]*string{}}
}

// reading tracks environment, functions, aliases, cwd, recursion depth, unread flags, and written files across one command line evaluation.
type reading struct {
	l shell.Lexer
	// Lexer exceeded budget; fall back to word-level token scanning.
	coarse bool
	env    func(string) string
	// Variables assigned earlier in the line, loop value lists, and truncated list flags.
	set      map[string]string
	lists    map[string][]string
	listsCut map[string]bool
	// Functions and aliases defined inline in the command.
	functions, aliases map[string]string
	// Positional arguments ($1, $@, $*) inside the active function or set scope.
	params []string
	// True while HOME has not been reassigned in the line, keeping tilde anchored to profile home.
	homeKnown bool
	// Active working directories reported by pwd.
	here []string
	// Nesting depth below the top-level shell (e.g. inside sh -c or script files).
	shells int
	// Counts of unread bounds encountered (including spell overflow) and whether an actionable command was unread.
	cuts, truncations int
	unread            bool
	// Set when uninspected code or an oversized file matches a runtime identifier.
	naming   bool
	bigFiles []string
	// Payloads written to canonical paths earlier in the line (nil means payload unknown).
	written map[string]*string
}

// getenv returns active values for name across line assignments, process env, and profile config.
func (rd *reading) getenv(name string) string {
	if value, ok := rd.set[name]; ok {
		return value
	}
	if name == "PPID" && rd.shells == 0 {
		return strconv.Itoa(os.Getpid())
	}
	return rd.env(name)
}

// expandVar returns active values for a named or positional shell variable.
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

// Matches shell function declarations (`name ()` or `function name`).
var functionDefinition = regexp.MustCompile(`(?:^|[\s;&|(){}` + "`" + `])(?:function[ \t]+([A-Za-z_][A-Za-z0-9_.:-]*)(?:[ \t]*\(\s*\))?|` +
	`([A-Za-z_][A-Za-z0-9_.:-]*)[ \t]*\(\s*\))\s*[{(]`)

// collectFunctions records function bodies defined in text so later calls can evaluate them.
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

// line walks a command line segment-by-segment, tracking cwd/env transitions and scanning inline functions.
func (rd *reading) line(w *walk, command string, depth int) string {
	// Join backslash-newline line continuations before lexing.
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
			// Trailing '|' followed by newline or line continuation keeps the next command inside the pipeline.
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
			// Standalone variable assignments succeed, so trailing '||' skips the next segment.
			w.trusted = false
			w.step(w.cwds, false, part.joiner)
			continue
		}
		// Commands after '|' execute inside a pipeline subshell.
		cd := moves(raw) && w.joiner != "|" && part.joiner != "|"
		found, reached, more := rd.part(w, segment, raw, cd, depth)
		if found != "" {
			return found
		}
		if cd {
			c := directoryChange(raw, segment, rd.homeKnown, rd.getenv)
			// Multiple commands in one segment (e.g. backgrounded '&') share execution control flow.
			c.plain = c.plain && !more
			moved, certain := w.after(c)
			guesses := rd.destinations(w, raw)
			w.step(capped(slices.Concat(moved, guesses, reached)), certain && len(guesses) == 0 && len(reached) == 0, part.joiner)
		} else {
			// Commands may create/remove directories, and unfollowed cd/pushd/popd can transition cwd arbitrarily.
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

// cdTargets resolves expanded cd/pushd/popd operands across current candidate directories.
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

// segmentAct inspects every command inside a parsed segment (subshells, loops, substitutions) and tracks unfollowed cwd transitions.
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
				// Handled by the main cwd walk.
				continue
			}
			// Unfollowed cd inside subshell, pipeline, group, background '&', or wrapper prefix.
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

// redirected records written file contents for later commands and evaluates deferred auto-run writes (shell rc, git hooks, cron).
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

// Shell startup files, git hooks, and cron files executed automatically by filename.
var runsLater = regexp.MustCompile(`(?i)(^|/)(\.bashrc|\.bash_profile|\.bash_login|\.bash_logout|\.profile|\.zshrc|\.zshenv|\.zprofile|\.zlogin|` +
	`\.zlogout|\.kshrc|\.mkshrc|\.cshrc|\.tcshrc|\.login|\.logout|\.envrc|bash\.bashrc|profile(\.d/[^/]+)?|config\.fish|conf\.d/[^/]+\.fish|` +
	`[^/]*profile\.ps1|\.git/hooks/[^/]+|cron\.(d|daily|hourly|weekly|monthly)/[^/]+|crontab|spool/cron/.+|crontabs/.+)$`)

// runsLater reports whether target is an auto-run shell startup file, git hook, crontab, or BASH_ENV/ENV file.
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

// code evaluates deferred file or config shell code inside a sub-shell.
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

// Delimiters used by the word-level fallback scanner when lexer limits are exceeded.
const coarseBreaks = "&()`{}"

// wordPart inspects a fallback word-level command slice (when lexing fails) and evaluates quoted substitutions and redirects.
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
	// Quoted words can still contain active command substitutions.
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

// embeddedSubstitutions extracts shell code inside $(...) and backtick substitutions outside single quotes.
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

// splitRedirects separates command arguments from redirect write targets and here-string input.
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

// verbName normalizes a command word to its lowercase basename without .exe.
func commandName(word string) string {
	word = strings.ReplaceAll(word, `\`, "/")
	return strings.TrimSuffix(strings.ToLower(word[strings.LastIndex(word, "/")+1:]), ".exe")
}

// pipeOutput evaluates piped output only when a downstream command consumes it (xargs operands or piped shell execution).
type printed struct {
	of func() (items []string, text string)
	// Output truncation occurred due to inspection limits.
	cut bool
}

// read captures piped output items and records unread-bound truncation on the active reading.
func (p *printed) read(rd *reading) ([]string, string) {
	items, text := p.of()
	if p.cut {
		rd.cuts++
	}
	return items, text
}

// File-mutating command verb categories mapped to runtime impact.
const (
	// Delete each target operand.
	deletes = iota + 1
	// Mutate, truncate, link, or chmod permissions on operands.
	rewrites
	// Move sources and replace destinations.
	relocates
	// Overwrite or write into destination.
	copies
	// Install/copy targets or create hard links to writable targets.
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

// GNU coreutils aliases prefixed with 'g' (e.g. on macOS).
var gnuPrefixed = strs.Set("rm", "rmdir", "unlink", "shred", "truncate", "tee", "chmod", "chown", "chgrp", "mv", "cp", "install", "ln", "link")

// commandAct inspects one command invocation (arguments, redirects, here-string, piped xargs/stdin) and returns runtime impact, updated cwd/env, and piped output.
func (rd *reading) act(w *walk, words, writes []string, here string, xargs bool, piped *printed, depth int) (found string, same []string,
	out *printed) {
	for _, target := range writes {
		before := rd.cuts
		spelled := rd.spell(target, depth)
		if rd.hits(w, spelled) {
			return runtimeReplaced, nil, nil
		}
		if rd.cuts > before {
			// Redirect target exceeded inspection bounds.
			rd.unread = true
		}
	}
	if len(words) == 0 {
		return "", nil, nil
	}
	args := words[1:]
	// Expand inline aliases as a leading command prefix before re-evaluating.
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
		// Command word expansion exceeded inspection bounds.
		rd.unread = true
	}
	for _, spelled := range names {
		name := commandName(spelled.text)
		if name == "" {
			continue
		}
		// Inline function invocation expands its body with positional arguments inside this shell.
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
			// Piped output truncation matters for downstream consumers.
			if out != nil {
				out.cut = true
			}
		case readNames[name] || pythons.MatchString(name):
			// Inspection bounds prevented full scanning of this actionable command.
			rd.unread = true
		}
		if found != "" || same != nil || out != nil {
			return found, same, out
		}
	}
	return "", nil, nil
}

// apart isolates unread-bound tracking to a nested code block so parent commands do not double-count.
func (rd *reading) apart(read func()) {
	cuts, truncations := rd.cuts, rd.truncations
	read()
	rd.cuts, rd.truncations = cuts, truncations
}

// inlineCode evaluates aliases or function bodies within the current shell context up to maxDepth.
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

// actionableCommands list commands with arguments that can harm runtime files, processes, services, packages, or execute nested code.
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

// Shell, prompt, and env variables with values that can trigger execution or source external files.
var commandVariables = strs.Set("PROMPT_COMMAND", "PS0", "PS1", "PS2", "PS4", "PROMPT", "RPROMPT", "RPS1", "EDITOR", "VISUAL", "PAGER",
	"MANPAGER", "GIT_PAGER", "GIT_EDITOR", "GIT_SEQUENCE_EDITOR", "GIT_SSH_COMMAND", "GIT_SSH", "GIT_ASKPASS", "GIT_EXTERNAL_DIFF",
	"SSH_ASKPASS", "SUDO_ASKPASS", "LESSOPEN", "LESSCLOSE", "BROWSER", "FCEDIT", "SYSTEMD_EDITOR", "SYSTEMD_PAGER", "PSQL_EDITOR",
	"PSQL_PAGER", "BASH_ENV", "ENV")

// assignmentAct inspects assigned command variables, prompt command substitutions, and BASH_ENV/ENV targets.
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
			// Prompt strings execute embedded substitutions whenever displayed.
			code = strings.Join(substitutions(value), "\n")
		}
		if found := rd.code(w, code, depth); found != "" {
			return found
		}
	}
	return ""
}

// Output-only builtins where uninspected words propagate unread status to downstream pipe readers.
var printers = strs.Set("echo", "printf", "cat", "ls", "dir")

// verbAct dispatches by normalized command verb and returns any runtime action, cwd/env transition, and piped output.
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
			// tee writes stdin content to files, which later commands or auto-run hooks may execute.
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
		// Downloaded file contents cannot be verified statically, so downstream executions mark unread.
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

// operands returns all spellings of non-flag arguments (or all arguments after '--').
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

// literals returns the plain text strings of spellings.
func texts(spellings []spelling) []string {
	out := make([]string, len(spellings))
	for i, s := range spellings {
		out[i] = s.text
	}
	return out
}

// spelledTargetsRuntime reports whether an expanded operand spelling (absolute, cwd-relative, or glob) matches a guarded path.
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

// Maximum directory entries enumerated per glob expansion before marking excess unread.
const maxGlobbed = 1 << 18

// globMatches expands pattern against disk directories up to maxGlobbed entries without blocking on special files.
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
				// Include dot files to match dotglob behavior.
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

// matchedPatternRuntime checks disk glob matches for pattern and marks unread when maxGlobbed is exceeded.
func (rd *reading) globGuards(pattern string, guards func(string) bool) bool {
	matches, whole := globbed(pattern)
	if !whole {
		rd.cuts++
	}
	return slices.ContainsFunc(matches, guards)
}

// globMatchesProtected reports whether pattern matches any guarded path or ancestor string directly.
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

// hasFlag reports whether any short option bundle contains short, or long matches a long option.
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

// touchesProtectedDest checks mv/cp/install/ln sources and destinations (including -t targets and hard links) against guarded paths.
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
		// Single-operand ln links into the current working directory using the source basename.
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
					// Directory exceeded maxListing entries, leaving unchecked potential hard links.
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

// dirCopyProtected checks whether copying source directory entries into dst overwrites a guarded target.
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

// isRemotePath reports whether path uses SCP/rsync remote host syntax (`host:path`).
func remote(path string) bool {
	colon := strings.IndexByte(path, ':')
	return colon > 1 && !strings.ContainsAny(path[:colon], `/\`)
}

// Maximum entries listed per directory read.
const maxListing = 1 << 16

// readDirNames reads up to maxListing entry names from a directory without blocking on non-directory paths.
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

// findRoots returns expanded spellings of starting paths before find predicates (defaulting to current directory).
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

// findAction inspects find -delete and -exec/-execdir/-ok/-okdir commands substituting {} with each root.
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
				// Embedded command exceeded recursion depth limit.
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

// downloadOutputs extracts curl/wget download file paths from -o, -O, --remote-name, and --output-dir flags.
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

// inplaceEdit reports whether sed/perl/ruby/gawk is invoked with in-place editing flags.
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

// goBuildsRuntime reports whether `go build -o` writes the guarded binary or `go install` replaces it in its bin directory.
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

// robocopyProtected checks Windows robocopy file arguments (or /MIR//PURGE sync into guarded destination directories).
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

// printedByEcho returns operands and formatted text from echo or printf.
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

// printedByCat reads file contents for piped cat invocations from active working directories, marking oversized files as cut.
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
					text.WriteString(*written)
					text.WriteByte('\n')
					items = append(items, strings.Fields(*written)...)
					continue
				}
				content, ok, big := readText(full)
				if big {
					// Oversized files are scanned in chunks for runtime identifiers when downstream reads matter.
					p.cut = true
					rd.bigFiles = append(rd.bigFiles, full)
				}
				if ok {
					text.WriteString(content)
					text.WriteByte('\n')
					items = append(items, strings.Fields(content)...)
				}
			}
		}
		return items, text.String()
	}
	return p
}

// printedByLs returns directory entry names and listed file targets for piped ls commands.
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

// scriptFiles reads script contents across candidate working directories, marking oversized scripts as unread.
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

// readScriptText reads a script or redirected file payload written earlier in the line, recording large paths on overflow.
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

// wrote records payloads redirected to canonical paths earlier in the line.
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

// readFiles reads contents of a named file across candidate working directories, reporting oversized hits.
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

// Compiled executable and archive magic headers never executed as shell scripts.
var binaryMagics = [][]byte{[]byte("\x7fELF"), {0xfe, 0xed, 0xfa, 0xce}, {0xfe, 0xed, 0xfa, 0xcf}, {0xce, 0xfa, 0xed, 0xfe},
	{0xcf, 0xfa, 0xed, 0xfe}, {0xca, 0xfe, 0xba, 0xbe}, []byte("MZ"), []byte("!<arch>"), {0x1f, 0x8b}, []byte("PK\x03\x04")}

// isBinary reports whether data starts with binary/archive magic bytes while treating #! scripts as text.
func compiled(data []byte) bool {
	return !bytes.HasPrefix(data, []byte("#!")) && slices.ContainsFunc(binaryMagics, func(magic []byte) bool { return bytes.HasPrefix(data, magic) })
}

// readScript reads a non-binary regular file up to maxScript bytes, stripping NUL bytes like bash.
func readText(path string) (text string, ok, big bool) {
	data, ok, big := readBounded(path, maxScript)
	if !ok || compiled(data) {
		return "", false, big
	}
	return terminal.Decode(bytes.ReplaceAll(data, []byte{0}, nil)), true, false
}

// readRegular reads up to limit bytes from a regular file without blocking on FIFOs or device nodes; sets big if larger.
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

// largeFileNamesRuntime scans an oversized file chunk-by-chunk up to limit bytes for runtime identifiers, failing closed on read errors or overflow.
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

// dequote strips shell quotes and backslash escapes so split tokens like `ice""bath` still match runtime names.
func unquoted(text string) string {
	return strings.NewReplacer(`'`, "", `"`, "", `\`, "", "`", "").Replace(text)
}

// Interactive and non-interactive shells that execute -c commands, script files, or stdin.
var shells = strs.Set("sh", "bash", "zsh", "dash", "ksh", "mksh", "ash", "fish", "yash", "posh", "rbash", "lksh", "pdksh", "oksh", "csh", "tcsh")

// isShellScript reports whether a resolved binary word invokes a shell script (leading #! shell or plain text without binary header).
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

// Wrapper commands paired with options that consume the next argument before the wrapped command.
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

// codeRunnerAct inspects shells (-c/script/stdin), eval/source, su/env/cmd/powershell/wsl, script files, and command wrappers.
func (rd *reading) carried(w *walk, name, word string, args []string, here string, piped *printed, depth int) (string, []string, *printed) {
	run := func(text string, same bool) (string, []string) {
		if strings.TrimSpace(text) == "" {
			return "", nil
		}
		if depth >= maxDepth {
			// Nested command depth limit exceeded.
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
		// Program word resolves directly to a shell script (such as ./clean.sh or a PATH entry).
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
		// Register inline aliases (POSIX `alias name=text` and fish `alias name text`) and check their command text.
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
		// Positional `set` updates active $1, $@, and $* bindings.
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
		// `sg GROUP [-c] COMMAND` runs its last argument as a command.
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
		if depth >= maxDepth {
			rd.truncate()
			return "", nil, nil
		}
		// Evaluate the wrapped command as an independent command.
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

// wrapAct evaluates a wrapped command and re-checks chroot targets with paths interpreted under the new root.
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

// Builtins and commands (other than shells) that execute code or update aliases/positional parameters.
var carriers = strs.Set("eval", "source", ".", "su", "runuser", "script", "sg", "env", "cmd", "powershell", "pwsh", "wsl", "alias", "set-alias",
	"new-alias", "sal", "nal", "set")

// isWrapper reports whether verb executes the remaining arguments after its options and operands.
func wrapping(name string) bool {
	_, ok := runsRest[name]
	return ok
}

// looksLikeScript reports whether data is non-binary and starts with a shell #! or plain text (allowing bash/dash tolerance of NUL bytes).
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

// parallelAct evaluates GNU parallel commands paired with ::: arguments.
func (rd *reading) parallel(w *walk, args []string, depth int) (string, []string, *printed) {
	if depth >= maxDepth {
		rd.truncate()
		return "", nil, nil
	}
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

// decodeEncodedCommand decodes base64 UTF-16LE PowerShell -EncodedCommand payloads, returning "" if invalid.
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

// resolveProgram locates an executable path (or PATHEXT entry on Windows) from PATH directories.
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

// resolveAllPrograms finds all matching executable paths for word in PATH directories (including PATHEXT extensions on Windows).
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

// processIdentity stores cached identifiers for this process (PID, PGID, SID, UID/GID, names, command lines) used by signal/kill checks.
type self struct {
	pid, group, session, uid, gid int
	users, names                  []string
	cmdline                       []string
}

// currentProcess collects process identity metadata once for kill and pkill matching.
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

// Signals that probe existence without terminating the target (e.g. 0).
func harmless(signal string) bool {
	signal = strings.ToUpper(strings.TrimPrefix(strings.TrimPrefix(signal, "-"), "SIG"))
	return signal == "0"
}

// processStopAct checks kill, pkill, pgrep-like killall, taskkill, Stop-Process, tskill, and wmic invocations targeting this process or its group.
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
		given, harmlessSig, lethalSig := false, false, false
		harmlessArg := func(text string) bool {
			if harmless(text) {
				return true
			}
			if sig, ok := strings.CutPrefix(text, "--signal="); ok {
				return harmless(sig)
			}
			return (strings.HasPrefix(text, "-s") || strings.HasPrefix(text, "-n")) && harmless(text[2:])
		}
		signalNum := func(text string) bool {
			if !strings.HasPrefix(text, "-") {
				return false
			}
			n, err := strconv.Atoi(text[1:])
			return err == nil && n >= 0 && n <= 64
		}
		for i := 0; i < len(args); i++ {
			text := spelled[i]
			switch {
			case options && text == "--":
				options = false
			case options && !lethalSig && (text == "-l" || text == "-L" || text == "--list" || text == "--table"):
				return false
			case options && (text == "-s" || text == "-n" || text == "--signal"):
				if i+1 < len(args) {
					if !lethalSig && harmless(spelled[i+1]) {
						harmlessSig = true
					} else {
						harmlessSig = false
						lethalSig = true
					}
					i++
				} else {
					harmlessSig = false
					lethalSig = true
				}
				given = true
			case options && strings.HasPrefix(text, "-") && len(operands) == 0:
				switch {
				case !lethalSig && harmlessArg(text):
					harmlessSig = true
				case lethalSig || given && !signalNum(text):
					for _, s := range rd.spell(args[i], depth) {
						operands = append(operands, s.text)
					}
				default:
					harmlessSig = false
					lethalSig = true
				}
				given = true
			default:
				options = false
				for _, s := range rd.spell(args[i], depth) {
					operands = append(operands, s.text)
				}
			}
		}
		return ids(operands) && (lethalSig || !harmlessSig)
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

// Matches WMIC `where` clauses targeting a process by ID or name.
var wmicTarget = regexp.MustCompile(`(processid|name)\s*=\s*['"]?([^'"\s)]+)`)

// Process-killing and service-management command names.
var (
	killers  = strs.Set("kill", "pkill", "pgrep", "skill", "killall", "taskkill", "tskill", "stop-process", "spps", "wmic")
	stoppers = strs.Set("systemctl", "launchctl", "sc", "net", "stop-service", "spsv", "restart-service", "suspend-service", "remove-service",
		"set-service", "sv", "service", "rc-service", "rc-update")
)

// wildcardMatchesProcess reports whether pattern (* or ?) matches any process name for this runtime.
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

// pkillMatches reports whether all pkill filters (pattern, regex, user, group, session, parent, pidfile) select this process.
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
	// -v negates the pattern match.
	return matched != inverse
}

// killallMatches reports whether killall filters (name, -r regex, or user) select this process.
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

// systemctl subcommands that stop, mask, edit, or tear down a unit or user session.
var (
	unitStops = strs.Set("stop", "restart", "try-restart", "condrestart", "reload-or-restart", "try-reload-or-restart", "force-reload", "kill",
		"disable", "mask", "freeze", "set-property", "clean", "revert", "edit", "link", "preset", "reenable")
	managerStops = strs.Set("isolate", "exit", "soft-reboot", "rescue", "emergency", "halt", "poweroff", "reboot", "kexec", "default")
	// systemctl flags consuming the next argument.
	systemctlValues = strs.Set("-t", "--type", "-p", "--property", "-s", "--signal", "--kill-whom", "--kill-value", "-H", "--host", "-M",
		"--machine", "--root", "--state", "--job-mode", "--what", "--timestamp", "-n", "--lines", "-o", "--output", "--image", "--preset-mode",
		"--boot-loader-menu", "--boot-loader-entry", "--reboot-argument", "--drop-in", "--when")
	// launchctl verbs that stop or unload a job.
	launchctlStops = strs.Set("stop", "kill", "bootout", "unload", "remove", "disable")
	// runit `sv` verbs that stop, disable, or signal a service.
	svStops = strs.Set("down", "d", "stop", "kill", "k", "exit", "x", "restart", "t", "term", "force-stop", "force-restart", "force-shutdown",
		"force-reload", "shutdown", "interrupt", "i", "hup", "h", "alarm", "a", "quit", "q", "usr1", "1", "usr2", "2", "pause", "p", "once", "o")
)

// serviceStopAct checks systemctl, launchctl, sc, net, PowerShell service cmdlets, sv, service, and rc-service invocations targeting this process's service.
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

// spelling represents one expanded word candidate alongside whether unquoted glob characters remain active.
type spelling struct {
	text string
	glob bool
}

// first returns the primary spelling of a word (ignoring maxSpellings overflow because excess spellings cannot change it).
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

// spell expands braces, ~, variables, parameter forms, and command substitutions in word up to maxSpellings entries, stripping quotes and escapes.
func (rd *reading) spell(word string, depth int) []spelling {
	if depth > maxDepth {
		rd.truncate()
		return nil
	}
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

// noteSpells records spell overflow bounds when word expansions exceed maxSpellings.
func (rd *reading) truncate() {
	rd.cuts++
	rd.truncations++
}

// expandBraces expands unquoted {a,b} and {1..3} brace expressions up to maxSpellings.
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

// firstBrace finds the first unquoted brace expression in word and returns its bounds and expanded alternatives.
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

// braceSequence expands numeric or alphabetic range sequences (e.g. 1..5, a..e, 1..10..2) up to maxSpellings.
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

// matchingDelimiter locates the closing ')' or '}' for an opener at open, respecting nested delimiters and quotes.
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

// expandWord combines variable, parameter, tilde, and command-substitution alternatives across a single word up to maxSpellings.
func (rd *reading) spellOne(word string, depth int) []spelling {
	outs := []string{""}
	glob := false
	over := false
	add := func(text string) {
		if over || text == "" {
			return
		}
		for i := range outs {
			if len(outs[i])+len(text) > maxWordBytes {
				rd.truncate()
				outs = nil
				over = true
				return
			}
			outs[i] += text
		}
	}
	fork := func(alternatives []string, quoted bool) {
		if over {
			return
		}
		if !quoted {
			var fields []string
			for _, alternative := range alternatives {
				if len(alternative) > maxWordBytes {
					rd.truncate()
					outs = nil
					over = true
					return
				}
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
				if len(out)+len(alternative) > maxWordBytes {
					rd.truncate()
					outs = nil
					over = true
					return
				}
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
	if over {
		return nil
	}
	out := make([]spelling, len(outs))
	for k, text := range outs {
		out[k] = spelling{text: text, glob: glob}
	}
	return out
}

// expandTilde resolves leading ~ (profile home) or ~user, returning false for ~+, ~-, or unknown users.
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

// expandDollar parses a leading $ arithmetic, substitution, parameter form, or variable expansion and returns consumed length and values.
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

// isVarName reports whether s is a valid shell identifier name.
func validName(text string) bool {
	if text == "" || text[0] >= '0' && text[0] <= '9' {
		return false
	}
	return strings.IndexFunc(text, func(r rune) bool {
		return r != '_' && !(r >= 'A' && r <= 'Z') && !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9')
	}) < 0
}

// expandParam evaluates ${...} defaults, alternatives, prefix/suffix trimming, pattern replacement, substrings, and case transforms.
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
					rep := substituted(value, p, r, mode)
					if len(rep) > maxWordBytes {
						rd.truncate()
						return nil
					}
					out = append(out, rep)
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

// patternRegexp converts a shell glob pattern (*, ?, [...]) to a Go regular expression.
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
			b.WriteByte('[')
			b.WriteString(strings.ReplaceAll(class, `\`, `\\`))
			b.WriteByte(']')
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

// trimPattern removes the shortest or longest prefix/suffix match of pattern from value.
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

// replacePattern replaces the first, all, prefix, or suffix match of pattern in value.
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

// commandSubstValues evaluates command substitution stdout into split fields (unquoted) or full strings (quoted).
func (rd *reading) substitute(inner string, quoted bool, depth int) []string {
	if depth >= maxDepth {
		// Exceeded recursion depth limit.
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

// Stream filter commands that forward stdin subsets while passing matching items through pipelines.
var passThrough = strs.Set("head", "tail", "sort", "uniq", "cat", "tac", "grep", "egrep", "fgrep", "rg", "tee")

// substOutput predicts printed lines/fields for echo, printf, which/type/where, realpath/readlink/dirname/basename/pwd, cat/$(<file), ls, find roots, pgrep, and pidof across pipelines.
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

// singleSubstOutput predicts output lines/fields for one substitution command, returning nil if unknown.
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
