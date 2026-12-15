package approvals

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Project-wide find commands (such as `find . -name '*.pyc' -delete`) commonly run over directories containing a locked skill without
// touching the skill itself. When starting paths reach a locked skill or skills record, we evaluate the find expression against every
// locked file, locked folder, and record beneath those starting paths. The command is refused only if a writing action can match one of
// them, treating any unanalyzable test as potentially matching.

// findMost caps how many locked entries one find evaluation inspects before failing closed and refusing the command.
const findMost = 5000

// A test's result: it fails, it passes, or the check cannot tell.
const (
	findNo = iota
	findYes
	findMaybe
)

// findNode represents one node in a find expression tree: either a primary with arguments or a boolean/list operator.
type findNode struct {
	// 'p' for a primary, '!' for a negation, 'a' for an and, 'o' for an or, ',' for a list.
	op   byte
	kids []*findNode
	name string
	args []string
	// plus says an -exec ends in {} +, which runs once for many files and always counts as passing.
	plus bool
}

// Known find primaries mapped to the argument count following the primary name. Unknown primaries (outside this table and -exec*)
// cause the find command to be refused unevaluated because their argument boundaries are unknown.
var findArity = map[string]int{
	"-true": 0, "-false": 0, "-empty": 0, "-delete": 0, "-print": 0, "-print0": 0, "-ls": 0, "-prune": 0, "-quit": 0, "-depth": 0,
	"-d": 0, "-mount": 0, "-xdev": 0, "-follow": 0, "-noleaf": 0, "-daystart": 0, "-ignore_readdir_race": 0,
	"-noignore_readdir_race": 0, "-warn": 0, "-nowarn": 0, "-nouser": 0, "-nogroup": 0, "-readable": 0, "-writable": 0,
	"-executable": 0,
	"-name":       1, "-iname": 1, "-path": 1, "-ipath": 1, "-wholename": 1, "-iwholename": 1, "-lname": 1, "-ilname": 1, "-regex": 1,
	"-iregex": 1, "-type": 1, "-xtype": 1, "-maxdepth": 1, "-mindepth": 1, "-regextype": 1, "-newer": 1, "-anewer": 1, "-cnewer": 1,
	"-mtime": 1, "-atime": 1, "-ctime": 1, "-mmin": 1, "-amin": 1, "-cmin": 1, "-size": 1, "-user": 1, "-group": 1, "-uid": 1,
	"-gid": 1, "-perm": 1, "-links": 1, "-inum": 1, "-samefile": 1, "-fstype": 1, "-used": 1, "-context": 1, "-printf": 1,
	"-fprint": 1, "-fprint0": 1, "-fls": 1, "-newermt": 1, "-newerat": 1, "-newerct": 1, "-newermm": 1, "-neweraa": 1, "-newercc": 1,
	"-fprintf": 2,
}

// findParser reads a find expression: primaries joined by an implied and, -a, -o, the comma, ! and parentheses, in find's precedence.
type findParser struct {
	words []string
	at    int
	bad   bool
}

func (p *findParser) peek() string {
	if p.at < len(p.words) {
		return p.words[p.at]
	}
	return ""
}

// list parses operands separated by the comma operator (lowest precedence).
func (p *findParser) list() *findNode {
	node := p.or()
	for !p.bad && p.peek() == "," {
		p.at++
		node = &findNode{op: ',', kids: []*findNode{node, p.or()}}
	}
	return node
}

func (p *findParser) or() *findNode {
	node := p.and()
	for !p.bad && (p.peek() == "-o" || p.peek() == "-or") {
		p.at++
		node = &findNode{op: 'o', kids: []*findNode{node, p.and()}}
	}
	return node
}

func (p *findParser) and() *findNode {
	node := p.not()
	for !p.bad && p.at < len(p.words) {
		switch p.peek() {
		case "-o", "-or", ",", ")":
			return node
		case "-a", "-and":
			p.at++
		}
		node = &findNode{op: 'a', kids: []*findNode{node, p.not()}}
	}
	return node
}

func (p *findParser) not() *findNode {
	switch word := p.peek(); {
	case p.at >= len(p.words):
		p.bad = true
		return nil
	case word == "!" || word == "-not":
		p.at++
		return &findNode{op: '!', kids: []*findNode{p.not()}}
	case word == "(":
		p.at++
		node := p.list()
		if p.peek() != ")" {
			p.bad = true
			return nil
		}
		p.at++
		return node
	}
	return p.primary()
}

func (p *findParser) primary() *findNode {
	name := p.words[p.at]
	p.at++
	if name == "-exec" || name == "-execdir" || name == "-ok" || name == "-okdir" {
		for end := p.at; end < len(p.words); end++ {
			plus := p.words[end] == "+" && end > p.at && p.words[end-1] == "{}" && (name == "-exec" || name == "-execdir")
			if p.words[end] == ";" || plus {
				node := &findNode{op: 'p', name: name, args: p.words[p.at:end], plus: plus}
				p.at = end + 1
				return node
			}
		}
		p.bad = true
		return nil
	}
	count, known := findArity[name]
	if !known || p.at+count > len(p.words) {
		p.bad = true
		return nil
	}
	node := &findNode{op: 'p', name: name, args: p.words[p.at : p.at+count]}
	p.at += count
	return node
}

// each invokes fn on every primary node in the expression tree.
func (n *findNode) each(fn func(*findNode)) {
	if n == nil {
		return
	}
	if n.op == 'p' {
		fn(n)
	}
	for _, kid := range n.kids {
		kid.each(fn)
	}
}

// findEntry is one file or folder a find visits.
type findEntry struct {
	// Where it is.
	abs string
	// Path string presented by find (starting path plus relative subpath) used by -path, -regex, and -name (basename).
	shown string
	// Depth below the starting point.
	depth int
	// Lstat metadata without following symlinks, or nil if unreadable.
	info fs.FileInfo
	// True for an ancestor directory between the starting point and a locked skill or record. Because it does not contain locked files
	// directly, only recursive commands targeting it can affect the skill (not -delete, which only removes empty directories).
	above bool
}

// findWalk evaluates one find expression.
type findWalk struct {
	s     *lockScope
	w     *where
	depth int
	expr  *findNode
	// Regex flavor used by -regex: defaults to emacs unless overridden by -regextype.
	regex string
	// -maxdepth and -mindepth, -1 when not given.
	deepest, shallowest int
	// Whether find visits a folder's content before the folder (-depth, and -delete, which implies it), which leaves -prune
	// without effect.
	contentFirst bool
	// Whether find follows symbolic links (-L, -follow), which changes what -type sees.
	follows bool
	// Every entry by where it is, so the folders above one are found for -prune.
	entries map[string]*findEntry
	// Whether find leaves a folder's content unvisited, by the folder.
	pruned map[string]bool
	// Whether the command an -exec runs writes what it is handed: by the primary, then by the kind of entry.
	writing map[*findNode]map[string]bool
	// Set while one entry is evaluated: an action that writes may run for it, and -prune runs for it for certain.
	wrote, prunes bool
}

// findSpares reports whether a deleting or writing find command provably leaves every locked skill and skills record beneath its starting
// points untouched. words holds the find expression after options and starting points. Any ambiguity (unparseable expression, unplaceable
// starting point, entry count past findMost, or unreadable entry) returns false so the command is refused.
func (s *lockScope) findSpares(starts, words []string, follows bool, w *where, depth int) bool {
	parser := &findParser{words: words}
	expr := parser.list()
	if parser.bad || parser.at != len(words) || expr == nil {
		return false
	}
	walk := &findWalk{s: s, w: w, depth: depth, expr: expr, regex: "emacs", deepest: -1, shallowest: -1, follows: follows,
		entries: map[string]*findEntry{}, pruned: map[string]bool{}, writing: map[*findNode]map[string]bool{}}
	readable := true
	expr.each(func(n *findNode) {
		switch n.name {
		case "-maxdepth", "-mindepth":
			level, err := strconv.Atoi(n.args[0])
			if err != nil || level < 0 {
				readable = false
			} else if n.name == "-maxdepth" {
				walk.deepest = level
			} else {
				walk.shallowest = level
			}
		case "-regextype":
			walk.regex = n.args[0]
		case "-depth", "-d", "-delete":
			walk.contentFirst = true
		case "-follow":
			walk.follows = true
		}
	})
	if !readable {
		return false
	}
	var guarded []string
	for _, l := range s.locked {
		guarded = append(guarded, l.seen...)
	}
	for _, names := range s.shown {
		guarded = append(guarded, names...)
	}
	var order []*findEntry
	for _, start := range starts {
		paths, known := s.expand(start, w)
		if !known {
			return false
		}
		for _, at := range paths {
			top := s.resolved(at)
			explained := false
			for _, kept := range guarded {
				kept = s.resolved(kept)
				switch {
				case s.withinPath(kept, top):
					// The starting point encloses kept: record ancestor directories along the way, then walk kept itself.
					explained = true
					for dir := s.dirPath(kept); s.withinPath(dir, top); dir = s.dirPath(dir) {
						if !walk.add(&order, top, start, dir, true) || dir == top || s.dirPath(dir) == dir {
							break
						}
					}
					if !walk.tree(&order, top, start, kept) {
						return false
					}
				case s.withinPath(top, kept):
					// The starting point is inside kept: walk everything beneath the starting point.
					explained = true
					if !walk.tree(&order, top, start, top) {
						return false
					}
				}
			}
			// Any starting point that reaches a locked skill by another path (e.g. via a symlink or mount) fails closed.
			if !explained && s.hitPath(at, anyAbove) != "" {
				return false
			}
		}
	}
	if len(walk.entries) > findMost {
		return false
	}
	// Side effects (created symlinks or written files) tracked while probing an -exec command are discarded.
	links, wrote, texts := s.links, s.wrote, s.texts
	defer func() { s.links, s.wrote, s.texts = links, wrote, texts }()
	for _, e := range order {
		if walk.deepest >= 0 && e.depth > walk.deepest || walk.skipped(e) {
			continue
		}
		if walk.shallowest >= 0 && e.depth < walk.shallowest {
			continue
		}
		if walk.visit(e) {
			return false
		}
	}
	return true
}

// add records the file or directory at abs below starting point top (written start on the command line), reporting whether
// the walk stays within findMost entries.
func (f *findWalk) add(order *[]*findEntry, top, start, abs string, above bool) bool {
	if known, seen := f.entries[abs]; seen {
		// A directory above one locked skill may be part of another.
		known.above = known.above && above
		return true
	}
	rel, ok := f.s.relPath(top, abs)
	if !ok {
		return false
	}
	shown := start
	if rel != "." {
		shown = strings.TrimRight(filepath.ToSlash(start), "/") + "/" + filepath.ToSlash(rel)
	}
	depth := 0
	if rel != "." {
		depth = strings.Count(filepath.ToSlash(rel), "/") + 1
	}
	info, _ := f.s.lstat(abs)
	e := &findEntry{abs: abs, shown: shown, depth: depth, info: info, above: above}
	f.entries[abs] = e
	*order = append(*order, e)
	return len(f.entries) <= findMost
}

// tree records root and all entries below it via lockScope filesystem helpers (so sandbox mounts are respected), returning false
// if reading fails or exceeds findMost.
func (f *findWalk) tree(order *[]*findEntry, top, start, root string) bool {
	info, err := f.s.lstat(root)
	if err != nil {
		// A missing root contains nothing to write, while any other read error fails closed.
		return os.IsNotExist(err)
	}
	if !f.add(order, top, start, root, false) {
		return false
	}
	if !info.IsDir() {
		return true
	}
	return f.walkDir(order, top, start, root)
}

// walkDir recursively lists dir using f.s.readDir without following symlinks.
func (f *findWalk) walkDir(order *[]*findEntry, top, start, dir string) bool {
	entries, err := f.s.readDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		child := f.s.joinClean(dir, entry.Name())
		if !f.add(order, top, start, child, false) {
			return false
		}
		if entry.Type().IsDir() && !f.walkDir(order, top, start, child) {
			return false
		}
	}
	return true
}

// skipped reports whether find never visits e because -prune definitely ran on an ancestor directory.
func (f *findWalk) skipped(e *findEntry) bool {
	if f.contentFirst || e.depth == 0 {
		return false
	}
	parent := f.s.dirPath(e.abs)
	if done, known := f.pruned[parent]; known {
		return done
	}
	up := f.entries[parent]
	skipped := false
	if up != nil {
		skipped = f.skipped(up)
		if !skipped && !(f.deepest >= 0 && up.depth > f.deepest) && !(f.shallowest >= 0 && up.depth < f.shallowest) {
			f.wrote, f.prunes = false, false
			f.eval(f.expr, up, true)
			skipped = f.prunes
		}
	}
	f.pruned[parent] = skipped
	return skipped
}

// visit reports whether an action that writes may run for e.
func (f *findWalk) visit(e *findEntry) bool {
	f.wrote, f.prunes = false, false
	f.eval(f.expr, e, true)
	return f.wrote
}

// eval evaluates find expression node n against entry e left-to-right with short-circuiting. sure indicates whether n is definitely
// reached, dropping to false after any unanalyzable test.
func (f *findWalk) eval(n *findNode, e *findEntry, sure bool) int {
	switch n.op {
	case '!':
		switch f.eval(n.kids[0], e, sure) {
		case findYes:
			return findNo
		case findNo:
			return findYes
		}
		return findMaybe
	case ',':
		f.eval(n.kids[0], e, sure)
		return f.eval(n.kids[1], e, sure)
	case 'a':
		left := f.eval(n.kids[0], e, sure)
		if left == findNo {
			return findNo
		}
		right := f.eval(n.kids[1], e, sure && left == findYes)
		if left == findYes || right == findNo {
			return right
		}
		return findMaybe
	case 'o':
		left := f.eval(n.kids[0], e, sure)
		if left == findYes {
			return findYes
		}
		right := f.eval(n.kids[1], e, sure && left == findNo)
		if left == findNo || right == findYes {
			return right
		}
		return findMaybe
	}
	return f.test(n, e, sure)
}

// test evaluates one primary for e.
func (f *findWalk) test(n *findNode, e *findEntry, sure bool) int {
	truth := func(yes bool) int {
		if yes {
			return findYes
		}
		return findNo
	}
	switch n.name {
	case "-true", "-print", "-print0", "-ls", "-fls", "-printf", "-fprint", "-fprint0", "-fprintf", "-quit", "-depth", "-d", "-mount",
		"-xdev", "-follow", "-noleaf", "-daystart", "-ignore_readdir_race", "-noignore_readdir_race", "-warn", "-nowarn", "-maxdepth",
		"-mindepth", "-regextype":
		return findYes
	case "-false":
		return findNo
	case "-prune":
		f.prunes = f.prunes || sure
		return findYes
	case "-delete":
		// A folder above a locked skill is only removed once it is empty, which takes the skill's own files matching first.
		f.wrote = f.wrote || !e.above
		return findYes
	case "-exec", "-execdir", "-ok", "-okdir":
		f.wrote = f.wrote || f.writes(n, e)
		if n.plus {
			return findYes
		}
		return findMaybe
	case "-name", "-iname":
		re, ok := findGlob(n.args[0], n.name == "-iname")
		if !ok {
			return findMaybe
		}
		return truth(re.MatchString(path.Base(strings.TrimRight(filepath.ToSlash(e.shown), "/"))) || e.shown == "/" && re.MatchString("/"))
	case "-path", "-ipath", "-wholename", "-iwholename":
		re, ok := findGlob(n.args[0], n.name == "-ipath" || n.name == "-iwholename")
		if !ok {
			return findMaybe
		}
		return truth(re.MatchString(e.shown))
	case "-regex", "-iregex":
		re, ok := findRegex(n.args[0], f.regex, n.name == "-iregex")
		if !ok {
			return findMaybe
		}
		return truth(re.MatchString(e.shown))
	case "-type":
		if e.info == nil || f.follows && e.info.Mode()&fs.ModeSymlink != 0 {
			return findMaybe
		}
		kind := "f"
		switch mode := e.info.Mode(); {
		case mode.IsDir():
			kind = "d"
		case mode&fs.ModeSymlink != 0:
			kind = "l"
		case mode&fs.ModeNamedPipe != 0:
			kind = "p"
		case mode&fs.ModeSocket != 0:
			kind = "s"
		case mode&fs.ModeCharDevice != 0:
			kind = "c"
		case mode&fs.ModeDevice != 0:
			kind = "b"
		case !mode.IsRegular():
			return findMaybe
		}
		return truth(slices.Contains(strings.Split(n.args[0], ","), kind))
	case "-empty":
		switch {
		case e.info == nil:
			return findMaybe
		case e.info.Mode().IsRegular():
			return truth(e.info.Size() == 0)
		case e.info.IsDir():
			listed, err := f.s.readDir(e.abs)
			if err != nil {
				return findMaybe
			}
			return truth(len(listed) == 0)
		}
		return findNo
	}
	return findMaybe
}

// writes reports whether an -exec command would write to locked skills when invoked on entry e. Regular files and folders inside locked
// skills or records are probed once per type, while ancestor directories are probed using their own path since only recursive actions
// (such as rm -r or mv) reach nested skills.
func (f *findWalk) writes(n *findNode, e *findEntry) bool {
	kind := "file"
	switch {
	case e.above:
		kind = e.abs
	case e.info != nil && e.info.IsDir():
		kind = "folder"
	}
	if known, done := f.writing[n][kind]; done {
		return known
	}
	probe := make([]string, 0, len(n.args))
	for _, word := range n.args {
		probe = append(probe, strings.ReplaceAll(word, "{}", e.abs))
	}
	wrote := len(probe) > 0 && f.s.argv(probe, f.w, f.depth, nil, nil) != ""
	if f.writing[n] == nil {
		f.writing[n] = map[string]bool{}
	}
	f.writing[n][kind] = wrote
	return wrote
}

// findGlob compiles a -name or -path glob where '*' and '?' match any character including '/' and leading dots.
// Returns ok=false for unsupported patterns so the test conservatively counts as possibly matching.
func findGlob(pattern string, fold bool) (*regexp.Regexp, bool) {
	var b strings.Builder
	b.WriteString("^(?s")
	if fold {
		b.WriteString("i")
	}
	b.WriteString(")")
	runes := []rune(pattern)
	for i := 0; i < len(runes); i++ {
		switch c := runes[i]; c {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		case '\\':
			if i+1 < len(runes) {
				i++
			}
			b.WriteString(regexp.QuoteMeta(string(runes[i])))
		case '[':
			end := i + 1
			if end < len(runes) && (runes[end] == '!' || runes[end] == '^') {
				end++
			}
			if end < len(runes) && runes[end] == ']' {
				end++
			}
			for end < len(runes) && runes[end] != ']' {
				end++
			}
			if end >= len(runes) {
				// No closing bracket: the [ stands for itself.
				b.WriteString(`\[`)
				continue
			}
			class := string(runes[i+1 : end])
			if strings.Contains(class, "[:") || strings.Contains(class, "[.") || strings.Contains(class, "[=") {
				return nil, false
			}
			b.WriteString("[")
			if strings.HasPrefix(class, "!") || strings.HasPrefix(class, "^") {
				b.WriteString("^")
				class = class[1:]
			}
			for at, r := range class {
				if r == '\\' || r == '[' || r == '^' || r == ']' && at > 0 {
					b.WriteString(`\`)
				}
				b.WriteRune(r)
			}
			b.WriteString("]")
			i = end
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	return re, err == nil
}

// -regextype flavors where () {} | are unescaped operators (others require backslashes),
// and flavors where + and ? are operators only when backslash-escaped.
var (
	findExtended = map[string]bool{"posix-extended": true, "posix-egrep": true, "egrep": true, "posix-awk": true, "awk": true,
		"gnu-awk": true}
	findBasic = map[string]bool{"posix-basic": true, "grep": true, "sed": true, "ed": true, "posix-minimal-basic": true}
)

// findRegex compiles a full-path -regex pattern in flavor kind. Returns ok=false for unsupported flavors or constructs (such as
// back-references) so the test conservatively counts as possibly matching.
func findRegex(pattern, kind string, fold bool) (*regexp.Regexp, bool) {
	extended, basic := findExtended[kind], findBasic[kind]
	if !extended && !basic && kind != "emacs" && kind != "findutils-default" {
		return nil, false
	}
	var b strings.Builder
	runes := []rune(pattern)
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		switch {
		case c == '[':
			// A bracket expression is the same in every syntax: copied to its closing bracket.
			end := i + 1
			if end < len(runes) && runes[end] == '^' {
				end++
			}
			if end < len(runes) && runes[end] == ']' {
				end++
			}
			for end < len(runes) && runes[end] != ']' {
				if runes[end] == '[' && end+1 < len(runes) && runes[end+1] == ':' {
					for end < len(runes) && !(runes[end] == ':' && end+1 < len(runes) && runes[end+1] == ']') {
						end++
					}
					end++
				}
				end++
			}
			if end >= len(runes) {
				return nil, false
			}
			b.WriteString(strings.ReplaceAll(string(runes[i:end+1]), `\`, `\\`))
			i = end
		case c == '\\' && i+1 < len(runes):
			i++
			next := runes[i]
			switch {
			case strings.ContainsRune("(){}|", next):
				if extended {
					b.WriteString(`\` + string(next))
				} else {
					b.WriteRune(next)
				}
			case next == '+' || next == '?':
				if basic {
					b.WriteRune(next)
				} else {
					b.WriteString(`\` + string(next))
				}
			case next == '<' || next == '>':
				b.WriteString(`\b`)
			case next == '`':
				b.WriteString(`\A`)
			case next == '\'':
				b.WriteString(`\z`)
			case strings.ContainsRune("wWbBsS", next):
				b.WriteString(`\` + string(next))
			case next >= '0' && next <= '9':
				return nil, false
			default:
				b.WriteString(regexp.QuoteMeta(string(next)))
			}
		case strings.ContainsRune("(){}|", c) && !extended:
			b.WriteString(`\` + string(c))
		case (c == '+' || c == '?') && basic:
			b.WriteString(`\` + string(c))
		default:
			b.WriteRune(c)
		}
	}
	flags := "s"
	if fold {
		flags = "si"
	}
	re, err := regexp.Compile("^(?" + flags + ":" + b.String() + ")$")
	return re, err == nil
}
