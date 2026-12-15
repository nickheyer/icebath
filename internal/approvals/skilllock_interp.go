package approvals

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

var (
	inplaceEditors = strs.Set("sed", "perl", "ruby")
	// Code interpreters (besides POSIX shells and PowerShell) checked for inline code, script files, and stdin programs.
	codeInterpreters = regexp.MustCompile(`^(?:pythonw?[0-9.]*|pypy[0-9.]*|py|node(?:js)?[0-9.]*|deno|bun|ruby[0-9.]*|perl[0-9.]*|php[0-9.]*|lua(?:jit)?[0-9.]*)$`)
	// awk variants that have their program text inspected for file writes.
	awks = strs.Set("awk", "gawk", "mawk", "nawk")
	// Matches a sed w/W command or `s///w` flag and captures the target filename through end of line.
	sedWrite = regexp.MustCompile(`(?m)(?:^|[;{}!\s\d$/,])[wW][ \t]+([^\n]+)`)
	// Matches an awk print/printf redirecting to a file.
	awkWrite = regexp.MustCompile(`\bprintf?\b[^;}\n]*>`)
	// Package managers that execute scripts defined in package.json.
	packageRunners = strs.Set("npm", "pnpm", "yarn", "bun")
)

// interpreter checks code executed by POSIX shells, PowerShell, scripting interpreters, awk, sed, make, and package.json script runners.
func (s *lockScope) interpreter(verb string, args []string, w *where, depth int, seg *simple, assignments []string) string {
	_, posix := shell.ShellName(verb)
	_, power := shell.PowerShellName(verb)
	switch {
	case posix:
		return s.shellCall(verb, args, w, depth, seg, assignments)
	case power:
		return s.powershell(verb, args, w, seg)
	case codeInterpreters.MatchString(verb):
		if refusal := s.program(verb, args, w, seg); refusal != "" || !packageRunners[verb] {
			return refusal
		}
		return s.packageScripts(verb, args, w, depth)
	case awks[verb]:
		return s.awk(args, w)
	case verb == "sed" || verb == "gsed":
		return s.sed(args, w)
	case verb == "make" || verb == "gmake" || verb == "bmake":
		return s.recipes(args, w, depth, seg)
	case packageRunners[verb]:
		return s.packageScripts(verb, args, w, depth)
	}
	return ""
}

// shellCall checks a POSIX shell invocation: active BASH_ENV/ENV startup files, `-c` command strings, script files, and stdin programs.
func (s *lockScope) shellCall(verb string, args []string, w *where, depth int, seg *simple, assignments []string) string {
	// Check BASH_ENV/ENV from the current shell environment (prefix assignments are also checked in argv).
	for _, name := range []string{"BASH_ENV", "ENV"} {
		if startup := s.env[name]; startup != "" {
			if refusal := s.checkStartup(startup, w, depth); refusal != "" {
				return refusal
			}
		}
	}
	stdin := false
	scripts := map[int]bool{}
	for _, call := range s.lex.Calls(verb, args) {
		if call.NoExec {
			continue
		}
		switch {
		case call.Has:
			if refusal := s.nested(call.Code, w, depth, args[min(call.Operand+1, len(args)):]); refusal != "" {
				return refusal
			}
		case call.ReadsStdin(args):
			stdin = true
		default:
			file, ok := call.Script(args)
			switch {
			case !ok || scripts[call.Operand]:
			case file == "-" || file == "/dev/stdin":
				stdin = true
			default:
				scripts[call.Operand] = true
				if refusal := s.scriptFile(file, w, func(text string) string {
					return s.nested(text, w, depth, args[call.Operand:])
				}); refusal != "" {
					return refusal
				}
			}
		}
	}
	if !stdin {
		return ""
	}
	return s.stdinScript(seg, w, func(text string) string { return s.nested(text, w, depth, nil) })
}

// scriptFile reads word and checks its contents with check (treating on-disk scripts via fromFile and process substitutions inline).
func (s *lockScope) scriptFile(word string, w *where, check func(text string) string) string {
	text, ok := s.script(word, w)
	switch {
	case !ok:
		return s.unsure(lockUnreadScript)
	case processSubstitution(word):
		return check(text)
	}
	return s.fromFile(func() string { return check(text) })
}

// stdinScript checks stdin code for seg, refusing unseen piped/redirected input while any skill is locked.
func (s *lockScope) stdinScript(seg *simple, w *where, check func(text string) string) string {
	text, known, fed := s.input(seg, w)
	switch {
	case known && s.inputFile(seg) != "":
		return s.fromFile(func() string { return check(text) })
	case known:
		return check(text)
	case fed:
		return s.unsure(lockUnreadScript)
	}
	return ""
}

// powershell checks PowerShell inline commands, decoded `-EncodedCommand` payloads, `-File` scripts, and stdin scripts.
func (s *lockScope) powershell(verb string, args []string, w *where, seg *simple) string {
	scripts, unknown := shell.PowerShellCode(verb, args)
	if unknown != "" {
		if refusal := s.unsure(lockTooComplex); refusal != "" {
			return refusal
		}
	}
	stdin := false
	for _, script := range scripts {
		if strings.TrimSpace(script) == "-" {
			stdin = true
			continue
		}
		if refusal := s.code(script, w); refusal != "" {
			return refusal
		}
	}
	for _, run := range shell.PowerShellRuns(verb, args) {
		value := run.Value(args)
		switch {
		case run.Kind == "":
			stdin = true
		case run.Kind != "file" || len(value) == 0:
		case value[0] == "-":
			stdin = true
		default:
			if refusal := s.scriptFile(value[0], w, func(text string) string {
				if refusal := s.code(text, w); refusal != "" {
					return refusal
				}
				return s.handed(text, value[1:], w)
			}); refusal != "" {
				return refusal
			}
		}
	}
	if !stdin {
		return ""
	}
	return s.stdinScript(seg, w, func(text string) string { return s.code(text, w) })
}

// programFamily maps an interpreter executable name to its canonical family name in shell.Interpreter.
func programFamily(verb string) string {
	for _, family := range []string{"python", "pypy", "py", "nodejs", "node", "deno", "bun", "ruby", "perl", "php", "lua"} {
		if strings.HasPrefix(verb, family) {
			if family == "pypy" || family == "py" {
				return "python"
			}
			return strings.TrimSuffix(family, "js")
		}
	}
	return ""
}

// verbOf extracts the lowercased basename without `.exe` from command word.
func verbOf(word string) string {
	return strings.TrimSuffix(strings.ToLower(word[strings.LastIndexAny(word, `\/`)+1:]), ".exe")
}

// inplaceEditor reports whether verb is sed, perl, or ruby (which support `-i` in-place file editing).
func inplaceEditor(verb string) bool {
	return inplaceEditors[verb] || codeInterpreters.MatchString(verb) && inplaceEditors[programFamily(verb)]
}

// onlyReads reports whether an in-place editor invocation neither uses `-i` nor runs inline code that writes files.
func onlyReads(verb string, args []string) bool {
	if inplaced(args) {
		return false
	}
	if !codeInterpreters.MatchString(verb) {
		return true
	}
	run := readProgram(programFamily(verb), args)
	return len(run.code) > 0 && !writesFiles(strings.Join(run.code, "\n"))
}

// program checks an interpreter invocation: inline code options, script files (including python `__main__.py` and node `.js`/`index.js`),
// stdin programs, directory-changing options, and path arguments passed to writing code.
func (s *lockScope) program(verb string, args []string, w *where, seg *simple) string {
	family := programFamily(verb)
	run := readProgram(family, args)
	at := w
	for _, dir := range run.dirs {
		paths, known := s.expand(dir, at)
		if !known || len(paths) != 1 {
			paths = []string{""}
		}
		at = &where{dirs: paths, old: w.old}
	}
	from := at
	if family == "perl" {
		from = w
	}
	if code := strings.Join(run.code, "\n"); len(run.code) > 0 {
		if refusal := s.code(code, at); refusal != "" {
			return refusal
		}
		if refusal := s.handed(code, run.handed, at); refusal != "" {
			return refusal
		}
	}
	switch {
	case run.stdin:
		return s.stdinScript(seg, at, func(text string) string {
			if refusal := s.code(text, at); refusal != "" {
				return refusal
			}
			return s.handed(text, run.handed, at)
		})
	case run.file == "":
		return ""
	}
	tries := []string{run.file}
	switch {
	case family == "python":
		tries = append(tries, s.joinPath(run.file, "__main__.py"))
	case family == "node" && filepath.Ext(run.file) == "":
		tries = append(tries, run.file+".js", s.joinPath(run.file, "index.js"))
	}
	for _, try := range tries {
		text, ok := s.script(try, from)
		if !ok {
			continue
		}
		if refusal := s.fromFile(func() string { return s.code(text, at) }); refusal != "" {
			return refusal
		}
		return s.handed(text, run.handed, at)
	}
	return s.unsure(lockUnreadScript)
}

// programRun stores parsed inline code, working-directory flags, script file, stdin flag, and forwarded args for an interpreter call.
type programRun struct {
	code   []string
	dirs   []string
	file   string
	stdin  bool
	handed []string
}

// readProgram parses interpreter options for family using the shared shell.Interpreter and shell.AttachedEnd tables.
func readProgram(family string, args []string) programRun {
	var run programRun
	spec := shell.Interpreter(family)
	subcommands := family == "deno" || family == "bun"
	evaluated := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		next := func() string {
			if i+1 < len(args) {
				i++
				return args[i]
			}
			return ""
		}
		operand := arg == "" || arg == "-" || arg[0] != '-'
		if arg == "--" {
			if i+1 == len(args) {
				break
			}
			arg, operand = next(), true
		}
		if operand {
			switch {
			case evaluated:
				run.code, run.handed = append(run.code, arg), args[i+1:]
			case len(run.code) > 0 || run.file != "":
				run.handed = args[i:]
			case arg == "-":
				run.stdin, run.handed = true, args[i+1:]
			case subcommands && arg == "run":
				continue
			case family == "deno" && arg == "eval":
				evaluated = true
				continue
			case subcommands && !strings.ContainsAny(arg, "./"+string(os.PathSeparator)):
			default:
				run.file, run.handed = arg, args[i+1:]
			}
			return run
		}
		if option, long := strings.CutPrefix(arg, "--"); long {
			name, value, eq := strings.Cut(option, "=")
			if !eq && (slices.Contains(spec.CodeLong, name) || slices.Contains(spec.ValuedLong, name)) {
				value = next()
			}
			switch {
			case slices.Contains(spec.CodeLong, name):
				run.code = append(run.code, value)
			case family == "php" && (name == "file" || name == "process-file"):
				run.file = value
			case family == "bun" && name == "cwd":
				run.dirs = append(run.dirs, value)
			}
			continue
		}
		for j := 1; j < len(arg); j = shell.AttachedEnd(family, arg, j) {
			letter, rest := arg[j], arg[j+1:]
			value := func() string {
				if rest == "" {
					return next()
				}
				return rest
			}
			switch {
			case family == "python" && letter == 'm':
				return run
			case strings.IndexByte(spec.CodeShort, letter) >= 0:
				run.code = append(run.code, value())
				if (family == "node" || family == "bun") && rest != "" && strings.Trim(rest, spec.CodeShort) == "" {
					run.code = append(run.code, next())
				}
				if family == "python" {
					run.handed = args[min(i+1, len(args)):]
					return run
				}
			case family == "php" && (letter == 'f' || letter == 'F'):
				run.file = value()
			case family == "ruby" && (letter == 'C' || letter == 'X'):
				run.dirs = append(run.dirs, value())
			case family == "perl" && letter == 'x' && rest != "":
				run.dirs = append(run.dirs, rest)
			case strings.IndexByte(spec.ValuedShort, letter) >= 0:
				value()
			default:
				continue
			}
			break
		}
	}
	run.stdin = len(run.code) == 0 && run.file == "" && !evaluated
	return run
}

// awk checks inline and `-f`/`-E` awk programs for file redirections and checks file operands when gawk's `-i inplace` is enabled.
func (s *lockScope) awk(args []string, w *where) string {
	var programs, files []string
	inplace := false
	i := 0
	value := func() string {
		if i+1 < len(args) {
			i++
			return args[i]
		}
		return ""
	}
options:
	for ; i < len(args); i++ {
		arg := args[i]
		long, attached, eq := strings.Cut(arg, "=")
		switch {
		case arg == "--":
			i++
			break options
		case arg == "-f" || arg == "--file":
			files = append(files, value())
		case arg == "-E" || arg == "--exec":
			files = append(files, value())
			i++
			break options
		case eq && (long == "--file" || long == "--exec"):
			files = append(files, attached)
		case arg == "-e" || arg == "--source":
			programs = append(programs, value())
		case eq && long == "--source":
			programs = append(programs, attached)
		case arg == "-i" || arg == "--include":
			inplace = awkInplace(value()) || inplace
		case eq && long == "--include":
			inplace = inplace || awkInplace(attached)
		case slices.Contains([]string{"-v", "-F", "-l", "--assign", "--field-separator", "--load"}, arg):
			value()
		case len(arg) > 2 && arg[0] == '-' && arg[1] != '-':
			switch arg[1] {
			case 'f':
				files = append(files, arg[2:])
			case 'E':
				files = append(files, arg[2:])
				i++
				break options
			case 'e':
				programs = append(programs, arg[2:])
			case 'i':
				inplace = inplace || awkInplace(arg[2:])
			}
		case strings.HasPrefix(arg, "-") && arg != "-":
		default:
			break options
		}
	}
	ops := args[min(i, len(args)):]
	if len(programs) == 0 && len(files) == 0 && len(ops) > 0 {
		programs, ops = ops[:1], ops[1:]
	}
	for _, program := range programs {
		if refusal := s.awkProgram(program, w); refusal != "" {
			return refusal
		}
	}
	for _, file := range files {
		if refusal := s.scriptFile(file, w, func(text string) string { return s.awkProgram(text, w) }); refusal != "" {
			return refusal
		}
	}
	if !inplace {
		return ""
	}
	var targets []string
	for _, op := range ops {
		if op != "-" && !shellAssignment.MatchString(op) {
			targets = append(targets, op)
		}
	}
	return s.firstHit(targets, w, insideOnly)
}

// awkInplace reports whether an awk include name loads gawk's inplace extension.
func awkInplace(name string) bool {
	return strings.TrimSuffix(filepath.Base(name), ".awk") == "inplace"
}

// awkProgram checks an awk program containing output redirections as file-writing code.
func (s *lockScope) awkProgram(text string, w *where) string {
	if !awkWrite.MatchString(text) {
		return ""
	}
	return s.code(text, w)
}

// sedSandboxed reports whether `--sandbox` appears as a real option in args before `--` and before the first positional operand.
func sedSandboxed(args []string) bool {
	longValued := []string{"expression", "file", "line-length"}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			return false
		case strings.HasPrefix(arg, "--"):
			name, _, eq := strings.Cut(arg[2:], "=")
			if len(name) >= 3 && strings.HasPrefix("sandbox", name) && !eq {
				return true
			}
			if !eq && slices.Contains(longValued, name) {
				i++
			}
		case len(arg) > 1 && arg[0] == '-':
			for j := 1; j < len(arg); j++ {
				if strings.IndexByte("efl", arg[j]) >= 0 {
					if j == len(arg)-1 {
						i++
					}
					break
				}
			}
		default:
			return false
		}
	}
	return false
}

// sed checks sed scripts (`-e`, `-f`, or first operand) for `w`/`W`/`s///w` file writes unless `--sandbox` is active before operands.
func (s *lockScope) sed(args []string, w *where) string {
	if sedSandboxed(args) {
		return ""
	}
	scripts := valueOfAll(args, "e", []string{"expression"}, "efl")
	files := valueOfAll(args, "f", []string{"file"}, "efl")
	if len(scripts) == 0 && len(files) == 0 {
		if ops := parted(args, "efl", []string{"expression", "file", "line-length"}); len(ops) > 0 {
			scripts = ops[:1]
		}
	}
	for _, script := range scripts {
		if refusal := s.sedScript(script, w); refusal != "" {
			return refusal
		}
	}
	for _, file := range files {
		if refusal := s.scriptFile(file, w, func(text string) string { return s.sedScript(text, w) }); refusal != "" {
			return refusal
		}
	}
	return ""
}

// valueOfAll collects every value given to short option letters or long option names in args before `--`.
func valueOfAll(args []string, short string, long []string, valued string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		arg, value, found := args[i], "", false
		switch {
		case arg == "--":
			return out
		case strings.HasPrefix(arg, "--"):
			name, attached, eq := strings.Cut(arg[2:], "=")
			if !slices.Contains(long, name) {
				continue
			}
			if value, found = attached, true; !eq && i+1 < len(args) {
				value, i = args[i+1], i+1
			}
		case len(arg) > 1 && arg[0] == '-':
			for j := 1; j < len(arg); j++ {
				if strings.IndexByte(short, arg[j]) >= 0 {
					if value, found = arg[j+1:], true; value == "" && i+1 < len(args) {
						value, i = args[i+1], i+1
					}
					break
				}
				if strings.IndexByte(valued, arg[j]) >= 0 {
					break
				}
			}
		}
		if found && value != "" {
			out = append(out, value)
		}
	}
	return out
}

// sedScript checks files written by sed `w`, `W`, and `s///w` commands.
func (s *lockScope) sedScript(text string, w *where) string {
	for _, m := range sedWrite.FindAllStringSubmatch(text, -1) {
		file := strings.TrimSpace(m[1])
		if file == "/dev/stdout" || file == "/dev/stderr" {
			continue
		}
		if refusal := s.hit(file, w, insideOnly); refusal != "" {
			return refusal
		}
	}
	return ""
}

// recipes checks makefiles (`-f` or default GNUmakefile/makefile/Makefile in `-C` directory) by walking every recipe line as shell code.
func (s *lockScope) recipes(args []string, w *where, depth int, seg *simple) string {
	at := w
	var files []string
	for i := 0; i < len(args); i++ {
		arg, value := args[i], ""
		name, attached, eq := strings.Cut(arg, "=")
		switch {
		case arg == "--":
			i = len(args)
			continue
		case arg == "-n" || arg == "-q" || slices.Contains([]string{"--just-print", "--dry-run", "--recon", "--question"}, arg):
			return ""
		case arg == "-C" || arg == "--directory" || arg == "-f" || arg == "--file" || arg == "--makefile":
			if i+1 < len(args) {
				i++
				value = args[i]
			}
		case eq && (name == "--directory" || name == "--file" || name == "--makefile"):
			arg, value = name, attached
		case len(arg) > 2 && (arg[:2] == "-C" || arg[:2] == "-f"):
			arg, value = arg[:2], arg[2:]
		default:
			continue
		}
		if arg == "-C" || arg == "--directory" {
			paths, known := s.expand(value, at)
			if !known || len(paths) != 1 {
				paths = []string{""}
			}
			at = &where{dirs: paths, old: w.old}
			continue
		}
		files = append(files, value)
	}
	if refusal := s.hit(".", at, insideOnly); refusal != "" {
		return refusal
	}
	check := func(text string) string {
		for _, recipe := range shell.MakeRecipes(text) {
			if refusal := s.nested(recipe, at, depth, nil); refusal != "" {
				return refusal
			}
		}
		return ""
	}
	for _, file := range files {
		refusal := ""
		if file == "-" || file == "/dev/stdin" {
			refusal = s.stdinScript(seg, w, check)
		} else {
			refusal = s.scriptFile(file, at, check)
		}
		if refusal != "" {
			return refusal
		}
	}
	if len(files) > 0 {
		return ""
	}
	for _, name := range []string{"GNUmakefile", "makefile", "Makefile"} {
		if _, ok := s.script(name, at); ok {
			return s.scriptFile(name, at, check)
		}
	}
	return ""
}

// packageScripts checks package.json scripts (including pre/post hooks) executed by npm, pnpm, yarn, or bun.
func (s *lockScope) packageScripts(verb string, args []string, w *where, depth int) string {
	valued := []string{"prefix", "dir", "cwd", "workspace", "filter"}
	ops := parted(args, "Cw", valued)
	switch {
	case len(ops) == 0 && verb == "yarn":
		ops = []string{"install"}
	case len(ops) == 0:
		return ""
	}
	var names []string
	switch sub := ops[0]; {
	case sub == "run" || sub == "run-script" || sub == "rum" || sub == "urn":
		if len(ops) > 1 {
			names = []string{ops[1]}
		}
	case verb == "npm" && (sub == "test" || sub == "t" || sub == "tst"):
		names = []string{"test"}
	case verb == "npm" && (sub == "start" || sub == "stop" || sub == "restart"):
		names = []string{sub}
	case (sub == "install" || sub == "i" || sub == "ci" || sub == "add") && len(ops) == 1:
		names = []string{"preinstall", "install", "postinstall", "prepare"}
	case verb == "yarn" || verb == "pnpm":
		names = []string{sub}
	}
	if len(names) == 0 {
		return ""
	}
	at := w
	if dir := valueOf(args, "C", valued[:3], false, "w"); dir != "" {
		paths, known := s.expand(dir, w)
		if !known || len(paths) != 1 {
			paths = []string{""}
		}
		at = &where{dirs: paths, old: w.old}
	}
	text, ok := s.script("package.json", at)
	if !ok {
		return ""
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if json.Unmarshal([]byte(text), &pkg) != nil {
		return ""
	}
	return s.fromFile(func() string {
		for _, name := range names {
			for _, each := range []string{"pre" + name, name, "post" + name} {
				if script := pkg.Scripts[each]; script != "" {
					if refusal := s.nested(script, at, depth, nil); refusal != "" {
						return refusal
					}
				}
			}
		}
		return ""
	})
}

// executable inspects an executed script path (such as `./run.sh` or `bin/tool`) by reading its shebang and checking its body accordingly.
func (s *lockScope) executable(p string, args []string, w *where, depth int) string {
	if !strings.ContainsAny(p, "/"+string(os.PathSeparator)) {
		return ""
	}
	verb := verbOf(p)
	_, wrapper := shell.WrapperName(verb)
	paths, known := s.expand(p, w)
	if !known && (wrapper || s.modelled(verb) || readOnly(verb, args) || compressors[verb]) {
		return ""
	}
	made := s.wroteHere(p, w)
	if !made && known && len(paths) == 1 {
		if info, err := s.stat(paths[0]); err == nil && (info.Size() > mostScript || runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0) {
			return ""
		}
	}
	text, ok := s.script(p, w)
	switch {
	case !ok && made:
		return s.unsure(lockUnreadScript)
	case !ok:
		return ""
	}
	name, _, ok := shebang(text)
	params := append([]string{p}, args...)
	return s.fromFile(func() string {
		base := verbOf(name)
		_, posix := shell.ShellName(base)
		switch {
		case !ok || posix:
			return s.nested(text, w, depth, params)
		case awks[base]:
			return s.awkProgram(text, w)
		case base == "sed" || base == "gsed":
			return s.sedScript(text, w)
		case base == "make" || base == "gmake" || base == "bmake":
			for _, recipe := range shell.MakeRecipes(text) {
				if refusal := s.nested(recipe, w, depth, nil); refusal != "" {
					return refusal
				}
			}
			return ""
		}
		if refusal := s.code(text, w); refusal != "" {
			return refusal
		}
		return s.handed(text, args, w)
	})
}

// shebang parses a `#!` interpreter line, unwrapping `/usr/bin/env` flags, `-S`, and leading variable assignments.
func shebang(text string) (name string, args []string, ok bool) {
	line, _, _ := strings.Cut(text, "\n")
	rest, found := strings.CutPrefix(strings.TrimSuffix(line, "\r"), "#!")
	words := strings.Fields(rest)
	if !found || len(words) == 0 {
		return "", nil, false
	}
	if verbOf(words[0]) == "env" {
		words = words[1:]
		for len(words) > 0 && strings.HasPrefix(words[0], "-") {
			if split, ok := strings.CutPrefix(words[0], "-S"); ok && split != "" {
				words[0] = split
				break
			}
			words = words[1:]
		}
		for len(words) > 0 && shell.Assigns(words[0]) {
			words = words[1:]
		}
		if len(words) == 0 {
			return "", nil, false
		}
	}
	return words[0], words[1:], true
}

// sourced checks a script executed in the current shell by `source` or `.`, preserving its directory, variable, and function changes.
func (s *lockScope) sourced(args []string, w *where, depth int, seg *simple) string {
	if len(args) == 0 {
		return ""
	}
	check := func(text string) string { return s.inline(text, w, depth, false) }
	if args[0] == "/dev/stdin" || args[0] == "-" {
		return s.stdinScript(seg, w, check)
	}
	return s.scriptFile(args[0], w, check)
}

// code refuses inline scripts that perform file writes targeting a locked skill or skills record, or running from inside one or an unknown
// directory.
func (s *lockScope) code(code string, w *where) string {
	if !writesFiles(code) {
		return ""
	}
	return s.mentions(code, w)
}

// Checks arguments passed to file-writing code and refuses any argument targeting a locked skill or skills record.
func (s *lockScope) handed(code string, words []string, w *where) string {
	if len(words) == 0 || !writesFiles(code) {
		return ""
	}
	return s.passed(words, w)
}

// mentions refuses file-writing script text that references a locked skill or skills record, or runs in a locked or unknown directory.
func (s *lockScope) mentions(code string, w *where) string {
	for _, dir := range w.dirs {
		if dir == "" {
			return lockUnknownFolder
		}
		if refusal := s.hitPath(dir, insideOnly); refusal != "" {
			return refusal
		}
	}
	text := codePath(s.homed(code))
	shown := slices.ContainsFunc(s.shown, func(names []string) bool { return len(names) > 0 })
	if shown && (strings.Contains(text, ".usage.json") || slices.ContainsFunc(skills.Records(), func(name string) bool {
		return strings.Contains(text, "/"+codePath(name))
	})) {
		return recordRefusal
	}
	for _, l := range s.locked {
		if len(l.seen) == 0 {
			continue
		}
		rel := ""
		if s.skills != "" && fsx.Within(l.root, s.skills) {
			rel, _ = filepath.Rel(s.skills, l.root)
		}
		rel, base := codePath(rel), codePath(filepath.Base(l.root))
		named := slices.ContainsFunc(l.seen, func(name string) bool { return strings.Contains(text, codePath(name)) })
		if named || rel != "" && strings.Contains(text, "skills/"+rel) || strings.Contains(text, "skills/"+base) {
			return skills.LockRefusal(l.name)
		}
	}
	return ""
}

// codePath normalizes inline script paths to forward slashes and folded case for cross-platform matching.
func codePath(text string) string {
	return fsx.FoldAll(filepath.ToSlash(text))
}
