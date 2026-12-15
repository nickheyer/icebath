package approvals

import (
	"cmp"
	"maps"
	"os"
	"os/user"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Guard commands and file writes against modifying user-locked skills or the lock record. When the record is unreadable, every skill in
// the profile is treated as locked.

// recordRefusal is returned when a command or file write modifies the lock record or another skills record while any skill is locked.
const recordRefusal = "skills/.usage.json and the other skills records (the curator ledger, hub state, archive, restore backups, lock files) " +
	"store skill locks and their history, so the agent cannot modify them while any skill is locked."

// unlockRefusal is returned when a command tries to run `icebath curator unlock`.
const unlockRefusal = "Only the user can unlock a skill. Ask them to unlock it themselves on the Curator screen (/curator unlock <skill>)."

// lockUnknownFolder is returned for a relative write once the command has changed directories in a way the check cannot follow.
const lockUnknownFolder = "This command changes directories in a way icebath cannot follow, so it cannot verify where relative paths write " +
	"while skills are locked. Use absolute paths instead."

// lockUnseenInput is returned while any skill is locked for a program that runs a command on paths read from unseen input.
const lockUnseenInput = "This command runs a program on paths read from standard input that icebath cannot inspect, so it cannot verify " +
	"them against locked skills. Pass the paths on the command line instead."

// cliRefusal is returned for an icebath command that changes a locked skill.
const cliRefusal = "Only the user can change a locked skill. Ask them to do this on the Curator screen."

// lockTooComplex is returned when the shell reader cannot fully parse a command, so no part of it can be trusted safely.
const lockTooComplex = "This command is too complex for icebath to check against locked skills, so it was not run. Split it into simpler " +
	"commands, or ask the user to unlock the skills first."

// lockCoarse returns a refusal for a command that writes into a directory containing locked skills in a way the check cannot inspect file
// by file, explaining the reason so the caller can narrow the command.
func lockCoarse(reason string) string {
	return "This command writes into a folder containing locked skills in a way icebath cannot check beforehand (" + reason +
		"), so it was not run. Specify the exact files to write, or ask the user to unlock the skills first."
}

// Reasons reported by lockCoarse.
const (
	coarseCopy    = "copying more files than icebath can inspect individually"
	coarseArchive = "an archive that cannot be listed and may extract files outside the target folder"
	coarseUnseen  = "copying a sandbox folder that cannot be read from the host"
)

// lockUnreadScript is returned while any skill is locked when a command executes a script or program file that icebath cannot read ahead
// of time (missing, unreadable, binary, oversized, or written earlier in the same command with unknown contents).
const lockUnreadScript = "This command runs a script icebath cannot inspect beforehand, so it cannot check it against locked skills. " +
	"Write the script in an earlier step and run it in its own command, or ask the user to unlock the skills first."

// Maximum concurrent candidate working directories tracked per shell. Exceeding this limit marks the working directory unknown.
const mostDirs = 64

// Maximum consecutive symlinks followed on one path, matching the kernel limit.
const linkHops = 40

// Maximum nesting depth walked for nested shells, substitutions, eval, and function calls.
const deepest = 4

// Maximum script file size read before execution, matching the terminal script reader limit.
const mostScript = 1 << 20

// Reach levels from a locked skill: inside only, or any ancestor directory too.
const (
	insideOnly = ""
	anyAbove   = "any"
)

var (
	shellVar        = regexp.MustCompile(`\$\{(\w+)\}|\$(\w+)`)
	opaqueVarRef    = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)[^}]*\}|\$([A-Za-z_][A-Za-z0-9_]*)`)
	shellAssignment = regexp.MustCompile(`(?s)^([A-Za-z_][A-Za-z0-9_]*)=(.*)$`)
	// References to working-directory variables maintained by the shell.
	pwdVariable    = regexp.MustCompile(`\$(?:\{PWD\}|PWD\b)`)
	oldpwdVariable = regexp.MustCompile(`\$(?:\{OLDPWD\}|OLDPWD\b)`)
	// References to HOME, expanded across candidate sandbox homes when HOME is unknown (see boxed.homes).
	homeVariable = regexp.MustCompile(`\$(?:\{HOME\}|HOME\b)`)
	// Innermost command substitution without nested parentheses or backticks.
	substitution = regexp.MustCompile("\\$\\(([^()]*)\\)|`([^`]*)`")
	// Characters treated as glob metacharacters by filepath.Glob.
	globMeta = regexp.MustCompile(`[*?[\\]`)
	// Refusals returned directly even when the lock record itself is unreadable.
	unchecked = []string{lockUnknownFolder, lockTooComplex, lockUnseenInput, lockUnreadScript}
)

// lockedSkill stores a locked skill directory, its lock name, its pre-placed location, and the paths visible to the command.
type lockedSkill struct {
	name, root string
	spot       fsx.Spot
	// Paths the command can use to reach the skill directory (see reaching).
	seen []string
}

// lockScope holds resolved lock targets, skills records, and active shell state for one skill-lock check. Each protected folder and record
// is placed once via fsx.Place so path checks can compare against them efficiently.
type lockScope struct {
	// Sandbox path mapping when the command runs inside a sandbox instead of directly on the host.
	boxed
	locked []lockedSkill
	// Skills record paths (lock record first), resolved and placed.
	records []string
	held    []fsx.Spot
	skills  string
	home    string
	// Active shell variables for the walk.
	env map[string]string
	// Variables from carried or assigned state with values that cannot be statically resolved (arrays, namerefs, computed values).
	opaque map[string]bool
	// Parent directories of locked skills and records, used when checking recursive copies entry by entry.
	parents []child
	// Symlinks created earlier in the command, keyed by folded path to link target.
	links map[string]string
	// Files written earlier in the command, used to catch copies of newly written files and avoid reading stale disk scripts.
	wrote []string
	// Known contents written earlier in the command (literal redirects, cat/tee of heredocs), keyed by folded target path.
	texts map[string]string
	// Copy sources recorded earlier in the command, keyed by folded destination path, so copied scripts can still be read.
	sources map[string]string
	// Shell functions defined by carried state or earlier in the command, by name.
	funcs map[string]function
	// Shell aliases defined by carried state or earlier in the command, by name.
	aliases map[string]string
	// Reader callback for scripts and input files matching the terminal script reader, or nil to disable file reads.
	read func(path string) (string, bool)
	// Shared shell lexer tracking parse budget and incomplete-scan marks for the active walk.
	lex shell.Lexer
	// True while checking a script read from disk, where unfollowable constructs defer to post-command seal verification.
	inFile bool
	// True when the lock record is unreadable, causing every skill to be treated as locked.
	damaged bool
	// Lowercased binary and profile names used to recognize icebath CLI invocations.
	names []string
	// Regular files inside locked skills indexed by device/inode, populated lazily on the first multi-link target.
	files   map[[2]uint64]string
	unknown []lockedFile
	listed  bool
	partial string
}

// lockedFile stores file metadata for a locked skill file when its platform inode cannot be read.
type lockedFile struct {
	info os.FileInfo
	name string
}

// child identifies a locked skill or skills record by its parent directory spot, folded entry name, and refusal message.
type child struct {
	parent        fsx.Spot
	name, refusal string
}

// function stores a shell function's body and whether it executes in a subshell `( ... )`.
type function struct {
	body     string
	subshell bool
}

// where tracks candidate working directories and the directory stack during a shell walk.
type where struct {
	// Candidate working directories (logical, as maintained by cd); "" represents an unknown directory.
	dirs []string
	// Candidate directories for `cd -`, or nil while OLDPWD is unset.
	old []string
	// pushd directory stack beneath the current directory, top first. Slices are replaced rather than mutated in place.
	stack [][]string
	// True when cd resolves symlinks before applying `..` (cd -P, set -P).
	physical bool
}

// clone returns a copy of w so subshell directory changes do not affect the parent shell.
func (w where) clone() where {
	w.dirs, w.old, w.stack = slices.Clone(w.dirs), slices.Clone(w.old), slices.Clone(w.stack)
	return w
}

// lost reports whether the shell's working directory has become unknown.
func (w *where) lost() bool {
	return slices.Contains(w.dirs, "")
}

// merged combines directory slices a and b without duplicates, collapsing to unknown (`""`) if the count exceeds mostDirs.
func merged(a, b []string) []string {
	out := slices.Clone(a)
	for _, dir := range b {
		if !slices.Contains(out, dir) {
			out = append(out, dir)
		}
	}
	if len(out) > mostDirs {
		return []string{""}
	}
	return out
}

// hitPath returns a refusal if p targets a skills record or locked skill within reach, checking both the written path and any symlinks
// created earlier in the command.
func (s *lockScope) hitPath(p, reach string) string {
	// Sandbox paths already resolve all symlinks (including command-created symlinks) inside s.hosts.
	if refusal := s.placed(p, reach); refusal != "" || len(s.links) == 0 || s.box != nil {
		return refusal
	}
	if through := s.virtual(p); through != p {
		return s.placed(through, reach)
	}
	return ""
}

// placed returns a refusal if p targets a skills record or locked skill within reach, comparing host-resolved paths, case-folded names,
// and hard-link file identities. In a sandbox, reach=anyAbove also includes host mounts nested beneath p.
func (s *lockScope) placed(p, reach string) string {
	for _, host := range s.hosts(p, reach == anyAbove) {
		if refusal := s.placedAt(fsx.Place(host), host, reach); refusal != "" {
			return refusal
		}
	}
	return ""
}

// placedAt compares pre-placed location spot against protected skills records, locked skills, and hard links to locked files.
func (s *lockScope) placedAt(spot fsx.Spot, p, reach string) string {
	for _, record := range s.held {
		if spot.In(record) || reach == anyAbove && record.In(spot) {
			return recordRefusal
		}
	}
	for _, l := range s.locked {
		if spot.In(l.spot) || reach == anyAbove && l.spot.In(spot) {
			return skills.LockRefusal(l.name)
		}
	}
	return s.linked(p)
}

// linked returns a refusal if p points to an existing regular file that shares an inode with a file inside a locked skill (hard link).
func (s *lockScope) linked(p string) string {
	node, err := fsx.Inspect(fsx.Target(p))
	if err != nil || !node.Mode.IsRegular() || node.Links == 1 {
		return ""
	}
	if !s.listed {
		s.listed, s.files = true, map[[2]uint64]string{}
		for _, l := range s.locked {
			filepath.WalkDir(l.root, func(entry string, d os.DirEntry, err error) error {
				if err != nil {
					s.partial = cmp.Or(s.partial, skills.LockRefusal(l.name))
					return nil
				}
				if !d.Type().IsRegular() {
					return nil
				}
				file, err := fsx.Inspect(entry)
				switch {
				case err != nil:
					s.partial = cmp.Or(s.partial, skills.LockRefusal(l.name))
				case file.Inode != 0:
					s.files[[2]uint64{file.Device, file.Inode}] = l.name
				default:
					if info, err := os.Lstat(entry); err == nil {
						s.unknown = append(s.unknown, lockedFile{info, l.name})
					}
				}
				return nil
			})
		}
	}
	if name, ok := s.files[[2]uint64{node.Device, node.Inode}]; ok && node.Inode != 0 {
		return skills.LockRefusal(name)
	}
	if len(s.unknown) > 0 {
		if info, err := os.Stat(p); err == nil {
			for _, f := range s.unknown {
				if os.SameFile(info, f.info) {
					return skills.LockRefusal(f.name)
				}
			}
		}
	}
	return s.partial
}

// expandVars substitutes known shell variables in word and leaves unknown or opaque references intact.
func (s *lockScope) expandVars(word string) string {
	return shellVar.ReplaceAllStringFunc(word, func(m string) string {
		sub := shellVar.FindStringSubmatch(m)
		name := cmp.Or(sub[1], sub[2])
		if s.opaque[name] {
			return m
		}
		if value, ok := s.env[name]; ok {
			return value
		}
		return m
	})
}

// referencesOpaque reports whether word references any variable marked opaque in carried or assigned shell state.
func (s *lockScope) referencesOpaque(word string) bool {
	if len(s.opaque) == 0 || !strings.ContainsRune(word, '$') {
		return false
	}
	for _, sub := range opaqueVarRef.FindAllStringSubmatch(word, -1) {
		if s.opaque[cmp.Or(sub[1], sub[2])] {
			return true
		}
	}
	return false
}

// forms expands variables, command substitutions, and leading tildes in word across all candidate values of PWD, OLDPWD, and sandbox HOME.
func (s *lockScope) forms(word string, w *where) []string {
	words := []string{word}
	for _, v := range []struct {
		ref  *regexp.Regexp
		dirs []string
	}{{pwdVariable, w.dirs}, {oldpwdVariable, w.old}, {homeVariable, s.homes}} {
		if len(v.dirs) < 2 || !v.ref.MatchString(word) {
			continue
		}
		var out []string
		for _, each := range words {
			for _, dir := range v.dirs {
				// Leaves the variable intact for an unknown directory so the path stays unplaceable.
				if dir == "" {
					out = append(out, each)
				} else {
					out = append(out, v.ref.ReplaceAllLiteralString(each, dir))
				}
			}
		}
		words = out
	}
	var out []string
	for _, each := range words {
		for _, value := range s.substituted(s.expandVars(each), w) {
			out = append(out, s.tilde(value, w)...)
		}
	}
	return out
}

// tilde expands leading ~, ~+, ~-, or ~user prefixes in word, leaving unrecognized forms unchanged.
func (s *lockScope) tilde(word string, w *where) []string {
	if !strings.HasPrefix(word, "~") {
		return []string{word}
	}
	name, rest := word[1:], ""
	if i := strings.IndexAny(name, "/"+string(os.PathSeparator)); i >= 0 {
		name, rest = name[:i], name[i:]
	}
	var dirs []string
	switch name {
	case "":
		dirs = s.homeDirs()
	case "+":
		dirs = w.dirs
	case "-":
		dirs = w.old
	default:
		if s.box != nil {
			dirs = s.sandboxUsers(name)
		} else if u, err := user.Lookup(name); err == nil {
			dirs = []string{u.HomeDir}
		}
	}
	var out []string
	for _, dir := range dirs {
		if dir == "" || dir == "~" {
			out = append(out, word)
		} else {
			out = append(out, dir+rest)
		}
	}
	if len(out) == 0 {
		return []string{word}
	}
	return out
}

// substituted replaces static command substitutions in word (literal output, pwd, dirname, realpath, readlink -f, mktemp -d, and
// git rev-parse --show-toplevel) across all candidate working directories in w.
func (s *lockScope) substituted(word string, w *where) []string {
	return s.replaced(word, w, 16)
}

// replaced expands innermost command substitutions in word up to left iterations.
func (s *lockScope) replaced(word string, w *where, left int) []string {
	if left == 0 || !strings.Contains(word, "$(") && !strings.Contains(word, "`") {
		return []string{word}
	}
	m := substitution.FindStringSubmatchIndex(word)
	if m == nil {
		return []string{word}
	}
	inner := ""
	if m[2] >= 0 {
		inner = word[m[2]:m[3]]
	} else {
		inner = word[m[4]:m[5]]
	}
	var out []string
	for _, dir := range w.dirs {
		if dir == "" {
			out = append(out, word)
			continue
		}
		at := where{dirs: []string{dir}, old: w.old}
		value, ok := s.output(inner, &at)
		if !ok {
			out = append(out, word)
			continue
		}
		out = append(out, s.replaced(word[:m[0]]+value+word[m[1]:], &at, left-1)...)
	}
	return merged(nil, out)
}

// output evaluates the stdout of simple static commands (literal output, pwd, dirname, realpath, readlink -f, mktemp -d,
// git rev-parse --show-toplevel) in the single directory of w.
func (s *lockScope) output(text string, w *where) (string, bool) {
	if out := s.lex.Output(text, 0); out.Known {
		return strings.TrimRight(out.Text, "\n"), true
	}
	argv, err := shell.SplitPunct(strings.TrimSpace(text), "", false)
	if err != nil || len(argv) == 0 {
		return "", false
	}
	dir := w.dirs[0]
	one := func(i int) (string, bool) {
		if len(argv) != i+1 || strings.HasPrefix(argv[i], "-") && argv[i] != "-" {
			return "", false
		}
		paths, known := s.expand(argv[i], w)
		if !known || len(paths) != 1 {
			return "", false
		}
		return paths[0], true
	}
	switch argv[0] {
	case "pwd":
		if len(argv) > 1 && argv[1] == "-P" {
			return s.physical(dir), true
		}
		return dir, len(argv) == 1 || argv[1] == "-L"
	case "dirname":
		p, ok := one(1)
		return s.dirPath(s.cleanPath(p)), ok
	case "realpath":
		p, ok := one(1)
		return s.physical(p), ok
	case "readlink":
		if len(argv) == 3 && strings.Trim(argv[1], "-femn") == "" && strings.ContainsAny(argv[1], "fem") {
			p, ok := one(2)
			return s.physical(p), ok
		}
	case "mktemp":
		// A freshly created temporary directory does not alias any existing locked path.
		parent := cmp.Or(s.env["TMPDIR"], s.temp())
		ok := slices.ContainsFunc(argv[1:], func(arg string) bool { return flagged(arg, 'd', "p", "directory", 3) })
		for i := 1; i < len(argv); i++ {
			switch arg := argv[i]; {
			case arg == "-p":
				if i+1 >= len(argv) {
					return "", false
				}
				parent, i = argv[i+1], i+1
			case strings.HasPrefix(arg, "--tmpdir="):
				parent = strings.TrimPrefix(arg, "--tmpdir=")
			case strings.HasPrefix(arg, "-p") && !strings.HasPrefix(arg, "--"):
				parent = arg[2:]
			case !strings.HasPrefix(arg, "-"):
				if strings.ContainsAny(arg, "/"+string(os.PathSeparator)) {
					return "", false
				}
			}
		}
		if !ok || parent == "" {
			return "", false
		}
		paths, known := s.expand(parent, w)
		if !known || len(paths) != 1 {
			return "", false
		}
		return s.joinPath(paths[0], "tmp.XXXXXXXXXX"), true
	case "git":
		if len(argv) == 3 && argv[1] == "rev-parse" && argv[2] == "--show-toplevel" {
			for at := s.physical(dir); ; at = s.dirPath(at) {
				if _, err := s.lstat(s.joinClean(at, ".git")); err == nil {
					return at, true
				}
				if s.dirPath(at) == at {
					return "", false
				}
			}
		}
	}
	return "", false
}

// fromRoot reports whether p starts at the root of a host filesystem or volume.
func fromRoot(p string) bool {
	return filepath.IsAbs(p) || p != "" && os.IsPathSeparator(p[0])
}

// joined joins form onto host directory dir without cleaning .. segments so symlink traversal stays faithful to the kernel.
func joined(dir, form string) string {
	switch {
	case filepath.IsAbs(form):
		return form
	case fromRoot(form):
		return filepath.VolumeName(dir) + form
	case strings.HasSuffix(dir, "/") || strings.HasSuffix(dir, string(os.PathSeparator)):
		return dir + form
	}
	return dir + string(os.PathSeparator) + form
}

// cut splits host path p at its last separator without cleaning either side, keeping a trailing separator on volume roots.
func cut(p string) (parent, name string) {
	seps := "/" + string(os.PathSeparator)
	p = strings.TrimRight(p, seps)
	i := strings.LastIndexAny(p, seps)
	if i < 0 {
		return "", p
	}
	parent = p[:i]
	if volume := filepath.VolumeName(p); strings.TrimRight(parent, seps) == volume {
		parent = volume + string(os.PathSeparator)
	}
	return parent, p[i+1:]
}

// expand resolves word against all candidate working directories in w, expanding variables, substitutions, tildes, and globs.
func (s *lockScope) expand(word string, w *where) (paths []string, known bool) {
	return s.expandIn(word, w, w.dirs)
}

// expandIn resolves word relative to dirs while expanding shell expressions using w (used for programs with -C folder overrides).
func (s *lockScope) expandIn(word string, w *where, dirs []string) (paths []string, known bool) {
	for _, form := range s.forms(word, w) {
		if s.box != nil {
			form = filepath.ToSlash(form)
		}
		under := dirs
		switch {
		case s.fromRootPath(form):
			under = []string{cmp.Or(dirs...)}
		case slices.Contains(dirs, ""):
			return nil, false
		}
		for _, dir := range under {
			p := s.joinPath(dir, form)
			if !strings.ContainsAny(form, "*?[") {
				paths = append(paths, p)
				continue
			}
			paths = append(paths, s.globbed(p, len(p)-len(form))...)
		}
	}
	return paths, true
}

// globbed expands glob metacharacters starting at byte offset at in p, falling back to the directory above the first metacharacter
// when nothing matches so writes targeting that directory are still checked.
func (s *lockScope) globbed(p string, at int) []string {
	first := at + strings.IndexAny(p[at:], "*?[")
	if s.box != nil {
		p = filepath.ToSlash(p)
		prefix, pattern := "", p
		if i := strings.LastIndexByte(p[:first], '/'); i >= 0 {
			prefix, pattern = p[:i], p[i+1:]
		}
		if prefix == "" && strings.HasPrefix(p, "/") {
			prefix = "/"
		}
		base := s.physical(prefix)
		if found := s.matched(base, pattern); len(found) > 0 {
			return found
		}
		return []string{prefix}
	}
	sep := string(os.PathSeparator)
	prefix, pattern := "", p
	if i := strings.LastIndexAny(p[:first], "/"+sep); i >= 0 {
		prefix, pattern = p[:i], p[i+1:]
	}
	if volume := filepath.VolumeName(p); strings.TrimRight(prefix, "/"+sep) == volume {
		prefix = volume + sep
	}
	pattern = filepath.FromSlash(pattern)
	base := s.physical(prefix)
	if runtime.GOOS != "windows" {
		base = globMeta.ReplaceAllString(base, `\$0`)
	}
	if found := glob(strings.TrimRight(base, "/"+sep) + sep + pattern); len(found) > 0 {
		return found
	}
	return []string{prefix}
}

// glob matches pattern on the host filesystem while skipping hidden entries unless the pattern segment starts with a dot.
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

// physical returns p with all symlinks followed, including symlinks created earlier in the command.
func (s *lockScope) physical(p string) string {
	if len(s.links) > 0 || s.box != nil {
		return s.virtual(p)
	}
	return fsx.Resolved(p)
}

// virtual walks p segment by segment following symlinks on disk and symlinks created earlier in the command, keeping POSIX `/` paths
// inside sandboxes regardless of the host OS.
func (s *lockScope) virtual(p string) string {
	if s.box != nil {
		dest, rest := "/", filepath.ToSlash(p)
		for hops := 0; ; {
			rest = strings.TrimLeft(rest, "/")
			if rest == "" {
				return dest
			}
			name := rest
			if i := strings.IndexByte(rest, '/'); i >= 0 {
				name, rest = rest[:i], rest[i:]
			} else {
				rest = ""
			}
			switch name {
			case ".":
				continue
			case "..":
				dest = pathpkg.Dir(dest)
				continue
			}
			next := pathpkg.Join(dest, name)
			link, ok := s.links[fsx.FoldAll(next)]
			if !ok {
				link, ok = s.link(next)
			}
			if !ok || hops == linkHops {
				dest = next
				continue
			}
			hops++
			link = filepath.ToSlash(link)
			if strings.HasPrefix(link, "/") {
				dest = "/"
			}
			rest = link + "/" + rest
		}
	}
	sep := string(os.PathSeparator)
	volume := filepath.VolumeName(p)
	dest, rest := volume+sep, p[len(volume):]
	for hops := 0; ; {
		rest = strings.TrimLeft(rest, "/"+sep)
		if rest == "" {
			return dest
		}
		name := rest
		if i := strings.IndexAny(rest, "/"+sep); i >= 0 {
			name, rest = rest[:i], rest[i:]
		} else {
			rest = ""
		}
		switch name {
		case ".":
			continue
		case "..":
			dest = filepath.Dir(dest)
			continue
		}
		next := filepath.Join(dest, name)
		link, ok := s.links[fsx.FoldAll(next)]
		if !ok {
			link, ok = s.link(next)
		}
		if !ok || hops == linkHops {
			dest = next
			continue
		}
		hops++
		if fromRoot(link) {
			if v := filepath.VolumeName(link); v != "" {
				volume = v
			}
			dest, link = volume+sep, link[len(filepath.VolumeName(link)):]
		}
		rest = link + sep + rest
	}
}

// made records symlinks created by `ln -s` so subsequent paths traversing them are resolved through the new link targets.
func (s *lockScope) made(args []string, w *where) {
	dir, into, rest := targetDirectory(args, "St")
	ops := parted(rest, "St", copyValued["ln"].long)
	plain := slices.ContainsFunc(rest, func(arg string) bool { return flagged(arg, 'T', "St", "no-target-directory", 4) })
	var targets []string
	switch {
	case into:
		targets = ops
	case len(ops) == 1:
		targets, dir, into = ops, ".", true
	case len(ops) > 1:
		targets, dir, into = ops[:len(ops)-1], ops[len(ops)-1], len(ops) > 2
	default:
		return
	}
	places, known := s.expand(dir, w)
	if !known {
		return
	}
	if s.links == nil {
		s.links = map[string]string{}
	}
	for _, place := range places {
		info, err := s.stat(s.physical(place))
		folder := into || !plain && err == nil && info.IsDir()
		for _, target := range targets {
			value := s.tilde(s.expandVars(target), w)[0]
			link := place
			if folder {
				_, name := s.cutPath(value)
				link = s.joinPath(place, name)
			}
			parent, name := s.cutPath(link)
			s.links[fsx.FoldAll(s.joinClean(s.physical(parent), name))] = value
		}
	}
}

// note records every path word expands to as written earlier in the command with unknown content.
func (s *lockScope) note(word string, w *where) {
	if paths, known := s.expand(word, w); known {
		for _, p := range paths {
			s.noted(p, "", false)
		}
	}
}

// noted records p as written earlier in the command, storing text when the written content is statically known.
func (s *lockScope) noted(p, text string, known bool) {
	s.wrote = append(s.wrote, p)
	key := s.landing(p)
	delete(s.sources, key)
	if !known {
		delete(s.texts, key)
		return
	}
	if s.texts == nil {
		s.texts = map[string]string{}
	}
	s.texts[key] = text
}

// landing returns the folded physical path where a write to p lands, used as the key in texts and sources.
func (s *lockScope) landing(p string) string {
	parent, name := s.cutPath(p)
	if parent == "" {
		return fsx.FoldAll(p)
	}
	return fsx.FoldAll(s.joinClean(s.physical(parent), name))
}

// script returns the contents of the file named by word as it will exist when executed, consulting command-written contents and copies
// before reading from s.read. Process substitutions yield their statically known output.
func (s *lockScope) script(word string, w *where) (string, bool) {
	if strings.HasPrefix(word, "<(") && strings.HasSuffix(word, ")") {
		in := s.lex.Substituted(word)
		return in.Text, in.Known
	}
	paths, known := s.expand(word, w)
	if !known || len(paths) != 1 {
		return "", false
	}
	p := paths[0]
	// Follow up to 8 chained copies recorded earlier in the same command.
	for range 8 {
		key := s.landing(p)
		if text, ok := s.texts[key]; ok {
			return text, true
		}
		from, isCopy := s.sources[key]
		if !isCopy {
			if s.overwritten(key) || s.read == nil {
				return "", false
			}
			if s.box != nil {
				return s.read(filepath.ToSlash(p))
			}
			return s.read(p)
		}
		p = from
	}
	return "", false
}

// wroteHere reports whether word refers to a path written (or underneath a directory written) earlier in the command, or cannot be placed.
func (s *lockScope) wroteHere(word string, w *where) bool {
	paths, known := s.expand(word, w)
	if !known {
		return true
	}
	for _, p := range paths {
		if s.overwritten(s.landing(p)) {
			return true
		}
	}
	return false
}

// overwritten reports whether folded physical path key matches or lies beneath any path written earlier in the command.
func (s *lockScope) overwritten(key string) bool {
	sep := s.sep()
	return slices.ContainsFunc(s.wrote, func(p string) bool {
		at := s.landing(p)
		return at == key || strings.HasPrefix(key, strings.TrimRight(at, "/"+sep)+sep)
	})
}

// unsure returns refusal for an unfollowable construct, or "" while walking a script file read from disk (see inFile).
func (s *lockScope) unsure(refusal string) string {
	if s.inFile {
		return ""
	}
	return refusal
}

// hit returns the first refusal for the paths word expands to, or an unsure refusal when word references an opaque variable or a relative
// path in an unknown working directory.
func (s *lockScope) hit(word string, w *where, reach string) string {
	if s.referencesOpaque(word) {
		return s.unsure(lockTooComplex)
	}
	paths, known := s.expand(word, w)
	if !known {
		return s.unsure(lockUnknownFolder)
	}
	for _, p := range paths {
		if refusal := s.hitPath(p, reach); refusal != "" {
			return refusal
		}
	}
	return ""
}

func (s *lockScope) firstHit(words []string, w *where, reach string) string {
	for _, word := range words {
		if refusal := s.hit(word, w, reach); refusal != "" {
			return refusal
		}
	}
	return ""
}

// checkStartup inspects a shell startup file named by BASH_ENV or ENV. Readable files are walked for writes, while files written with
// unknown content earlier in the command or unreadable on disk refuse with lockUnreadScript.
func (s *lockScope) checkStartup(startup string, w *where, depth int) string {
	startup = strings.TrimSpace(startup)
	if startup == "" {
		return ""
	}
	if text, ok := s.script(startup, w); ok {
		if s.wroteHere(startup, w) {
			return s.nested(text, w, depth, nil)
		}
		return s.fromFile(func() string { return s.nested(text, w, depth, nil) })
	}
	if s.wroteHere(startup, w) {
		return s.unsure(lockUnreadScript)
	}
	if paths, known := s.expand(startup, w); known {
		for _, p := range paths {
			if _, err := s.stat(p); err == nil {
				return s.unsure(lockUnreadScript)
			}
		}
	}
	return ""
}

// isStartupFile reports whether target matches the file currently named by BASH_ENV or ENV.
func (s *lockScope) isStartupFile(target string, w *where) bool {
	paths, known := s.expand(target, w)
	if !known || len(paths) == 0 {
		return false
	}
	for _, name := range []string{"BASH_ENV", "ENV"} {
		startup := strings.TrimSpace(s.env[name])
		if startup == "" {
			continue
		}
		spaths, sknown := s.expand(startup, w)
		if !sknown {
			continue
		}
		for _, p := range paths {
			lp := s.landing(p)
			for _, sp := range spaths {
				if lp == s.landing(sp) {
					return true
				}
			}
		}
	}
	return false
}

// lockState maps each locked skill's resolved directory to its lock name, including shadowed and trusted-project copies. When the
// lock record is unreadable, it maps every skill folder and returns a non-empty error detail.
func lockState(scope *skills.Scope) (locked map[string]string, unreadable string) {
	roots, err := scope.LockedRoots()
	if err == nil {
		return roots, ""
	}
	return roots, cmp.Or(err.Error(), "Cannot read skill locks from the lock record.")
}

// newLockScope builds a lockScope from resolved locked skill directories and scope configuration.
func newLockScope(scope *skills.Scope, roots map[string]string) *lockScope {
	home := scope.Config.Dir()
	if prof := scope.Config.Profile(); prof != "" {
		home = scope.Config.ProfileDir(prof)
	}
	s := &lockScope{skills: fsx.Resolved(scope.Dir()), home: home, env: map[string]string{}}
	skillsRoot := fsx.Place(s.skills)
	for _, name := range skills.Records() {
		record := fsx.Resolved(filepath.Join(scope.Dir(), name))
		s.records, s.held, s.shown = append(s.records, record), append(s.held, fsx.Place(record)), append(s.shown, []string{record})
		s.parents = append(s.parents, child{skillsRoot, fsx.FoldAll(name), recordRefusal})
	}
	for root, name := range roots {
		s.locked = append(s.locked, lockedSkill{name: name, root: root, spot: fsx.Place(root), seen: []string{root}})
		parent, base := cut(root)
		s.parents = append(s.parents, child{fsx.Place(parent), fsx.FoldAll(base), skills.LockRefusal(name)})
	}
	sort.Slice(s.locked, func(i, j int) bool {
		a, b := s.locked[i], s.locked[j]
		return a.name < b.name || a.name == b.name && a.root < b.root
	})
	return s
}

// SkillLocked reports whether the skill lock has any locked skills or an unreadable lock record in scope.
func SkillLocked(scope *skills.Scope) bool {
	dirs, unreadable := lockState(scope)
	return len(dirs) > 0 || unreadable != ""
}

// SkillLock returns a refusal if command modifies a locked skill or skills record, or attempts to unlock a skill. cwd is the command's
// starting directory, carried holds shell state restored from earlier commands in the session (variables, aliases, functions, opaque
// names, statements), and read fetches script contents at an absolute path (or nil to disable file reads).
func SkillLock(scope *skills.Scope, command, cwd string, carried *shell.Carried, read func(path string) (string, bool)) string {
	return SkillLockIn(scope, nil, command, cwd, carried, read)
}

// SkillLockIn is SkillLock for a command running inside sandbox box (or directly on the host when box is nil). When box is non-nil, cwd,
// command paths, carried variables, and script paths stay in sandbox space and are mapped through box.Mounts before comparing against
// locked host skills. Paths outside every mount cannot touch host files.
func SkillLockIn(scope *skills.Scope, box *terminal.Exposure, command, cwd string, carried *shell.Carried,
	read func(path string) (string, bool)) string {
	dirs, unreadable := lockState(scope)
	if len(dirs) == 0 && unreadable == "" || box != nil && len(box.Mounts) == 0 {
		return ""
	}
	s := newLockScope(scope, dirs)
	s.damaged, s.read = unreadable != "", read
	if self, err := os.Executable(); err == nil {
		s.names = append(s.names, strings.TrimSuffix(strings.ToLower(filepath.Base(self)), ".exe"))
	}
	for _, profile := range scope.Config.Profiles() {
		s.names = append(s.names, strings.ToLower(profile))
	}
	s.env = maps.Clone(scope.Config.Environ())
	if s.env == nil {
		s.env = map[string]string{}
	}
	exported := carried.Exported()
	maps.Copy(s.env, exported)
	// Settle sandbox/host environment defaults and drop host-only path vars when running in a sandbox.
	s.settle(box, exported)
	if carried != nil {
		if len(carried.Opaque) > 0 {
			s.opaque = maps.Clone(carried.Opaque)
			for name := range s.opaque {
				delete(s.env, name)
			}
		}
		if len(carried.Aliases) > 0 {
			s.aliases = maps.Clone(carried.Aliases)
		}
		if len(carried.Functions) > 0 {
			s.funcs = map[string]function{}
			for _, f := range carried.Functions {
				s.funcs[f.Name] = function{body: f.Body, subshell: f.Subshell}
			}
		}
	}
	// On the host, empty cwd falls back to the session directory and then the process directory. In a sandbox, empty cwd stays unknown.
	if box == nil {
		cwd = cmp.Or(cwd, scope.Cwd)
		if cwd == "" {
			cwd, _ = os.Getwd()
		}
	}
	w := where{dirs: []string{s.start(cwd)}}
	// After restoring session exports, the terminal cds into cwd, setting OLDPWD to the exported PWD.
	old := s.env["OLDPWD"]
	if pwd := exported["PWD"]; pwd != "" {
		old = pwd
	}
	if old != "" {
		w.old = []string{s.start(old)}
	}
	s.track(&w)
	finish := func(refusal string) string {
		if refusal != "" && unreadable != "" && !slices.Contains(unchecked, refusal) {
			return skills.UnreadableRefusal(unreadable)
		}
		return refusal
	}
	// Execute carried statements before the command so their writes, variables, and directory changes take effect first.
	if carried != nil && strings.TrimSpace(carried.Statements) != "" {
		if refusal := s.run(carried.Statements, &w, 0); refusal != "" {
			return finish(refusal)
		}
	}
	// Any non-inert command can trigger carried BASH_ENV/ENV startup files or a carried command_not_found_handle.
	if carried != nil && shell.New(command).RunsProgram(command) {
		for _, startup := range carried.Startup() {
			if refusal := s.checkStartup(startup, &w, 0); refusal != "" {
				return finish(refusal)
			}
		}
		if h, ok := s.funcs["command_not_found_handle"]; ok {
			if refusal := s.callFunc(h, nil, &w, 0); refusal != "" {
				return finish(refusal)
			}
		}
	}
	return finish(s.run(command, &w, 0))
}

// absolute resolves dir to an absolute host path, or "" if empty or unresolvable.
func absolute(dir string) string {
	if dir == "" {
		return ""
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	return abs
}

// SkillPaths returns a refusal if any target path lies inside a locked skill or targets a skills record.
func SkillPaths(scope *skills.Scope, paths []string) string {
	dirs, unreadable := lockState(scope)
	if len(dirs) == 0 && unreadable == "" {
		return ""
	}
	s := newLockScope(scope, dirs)
	for _, p := range paths {
		if p == "" {
			continue
		}
		if refusal := s.hitPath(p, insideOnly); refusal != "" {
			if unreadable != "" {
				return skills.UnreadableRefusal(unreadable)
			}
			return refusal
		}
	}
	return ""
}
