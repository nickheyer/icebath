package browser

import (
	"errors"
	"os"
	"slices"
	"strings"
	"unicode/utf8"
)

// urlVariable stores the target URL for shell launchers so URL characters are never parsed as shell syntax.
const urlVariable = "BROWSER_URL"

// cmdSyntax lists characters that cmd.exe interprets as syntax even inside arguments.
const cmdSyntax = "\"%!^&|<>()\r\n"

// errCmdSyntax indicates cmd.exe would interpret URL characters as shell syntax.
var errCmdSyntax = errors.New("cmd.exe would parse URL characters as syntax")

// interpreter identifies how a command argument is parsed.
type interpreter uint8

const (
	// Plain data argument.
	plain interpreter = iota
	// POSIX/csh-family shells ($NAME, '...', "...").
	posixShell
	// fish shell ($NAME without word splitting, '...', "...").
	fishShell
	// PowerShell ('...' and "..." including typographic quotes).
	powerShell
	// cmd.exe and batch scripts (parse all subsequent arguments).
	cmdShell
)

// command substitutes target for %s in l.Args according to each argument's interpreter context.
func (l Launcher) command(target string) (argv, env []string, err error) {
	argv = slices.Clone(l.Args)
	kinds := codeKinds(argv)
	for i, arg := range argv {
		if !strings.Contains(arg, "%s") {
			continue
		}
		switch kinds[i] {
		case posixShell, fishShell:
			argv[i] = shellReferenced(arg, kinds[i] == fishShell)
			env = urlEnvironment(target)
		case powerShell:
			argv[i] = powerShellQuoted(arg, target)
		case cmdShell:
			if strings.ContainsAny(target, cmdSyntax) {
				return nil, nil, errCmdSyntax
			}
			argv[i] = strings.ReplaceAll(arg, "%s", target)
		default:
			argv[i] = strings.ReplaceAll(arg, "%s", target)
		}
	}
	return argv, env, nil
}

// urlEnvironment returns env entries exposing target via BROWSER_URL and WSLENV.
func urlEnvironment(target string) []string {
	wslenv := urlVariable
	if existing := os.Getenv("WSLENV"); existing != "" {
		wslenv = strings.TrimSuffix(existing, ":") + ":" + urlVariable
	}
	return []string{urlVariable + "=" + target, "WSLENV=" + wslenv}
}

// programName returns the lowercased basename of arg, handling both / and \ separators.
func programName(arg string) string {
	return strings.ToLower(arg[strings.LastIndexAny(arg, `/\`)+1:])
}

// interpreterOf identifies the interpreter for an executable path or name.
func interpreterOf(arg string) interpreter {
	name := programName(arg)
	if strings.HasSuffix(name, ".bat") || strings.HasSuffix(name, ".cmd") {
		return cmdShell
	}
	switch strings.TrimSuffix(name, ".exe") {
	case "sh", "bash", "rbash", "dash", "zsh", "ksh", "ksh93", "mksh", "oksh", "pdksh", "ash", "hush", "yash", "posh", "csh", "tcsh":
		return posixShell
	case "fish":
		return fishShell
	case "powershell", "pwsh":
		return powerShell
	case "cmd":
		return cmdShell
	}
	return plain
}

// codeKinds maps each argument index to the interpreter that executes it, accounting for wrapper commands.
func codeKinds(args []string) []interpreter {
	kinds := make([]interpreter, len(args))
	mark := func(kind interpreter, indexes []int) {
		for _, j := range indexes {
			if kinds[j] == plain {
				kinds[j] = kind
			}
		}
	}
	for i, arg := range args {
		switch kind := interpreterOf(arg); kind {
		case posixShell, fishShell:
			mark(kind, shellCode(args, i, kind == fishShell))
		case powerShell:
			mark(kind, powerShellCode(args, i))
		case cmdShell:
			for j := i + 1; j < len(args); j++ {
				kinds[j] = cmdShell
			}
		}
	}
	return kinds
}

// shellCode returns argument indices executed as code by a POSIX/fish shell at args[at].
func shellCode(args []string, at int, fish bool) []int {
	var code []int
	command := false
	for j := at + 1; j < len(args); j++ {
		a := args[j]
		switch {
		case a == "--" || a == "-":
			if command && j+1 < len(args) {
				return append(code, j+1)
			}
			return code
		case strings.HasPrefix(a, "--"):
			name, _, inline := strings.Cut(a[2:], "=")
			switch name {
			case "command", "init-command":
				if inline {
					code = append(code, j)
				} else if name == "command" {
					command = true
				} else if j+1 < len(args) {
					j++
					code = append(code, j)
				}
			case "rcfile", "init-file":
				if !inline {
					j++
				}
			}
		case len(a) > 1 && (a[0] == '-' || a[0] == '+'):
			for _, c := range a[1:] {
				switch c {
				case 'c':
					command = true
				case 'o', 'O':
					j++
				case 'C':
					if fish && j+1 < len(args) {
						j++
						code = append(code, j)
					}
				}
			}
		default:
			if command {
				return append(code, j)
			}
			return code
		}
	}
	return code
}

// powerShellCode returns argument indices executed as code by PowerShell at args[at].
func powerShellCode(args []string, at int) []int {
	pwsh := strings.TrimSuffix(programName(args[at]), ".exe") == "pwsh"
	rest := func(from int) []int {
		var code []int
		for j := from; j < len(args); j++ {
			code = append(code, j)
		}
		return code
	}
	for j := at + 1; j < len(args); j++ {
		name, option := powerShellOption(args[j])
		switch {
		case !option:
			if pwsh && strings.HasSuffix(strings.ToLower(args[j]), ".ps1") {
				return nil
			}
			return rest(j)
		case name == "cwa" || abbreviates("commandwithargs", name, 8):
			if j+1 < len(args) {
				return []int{j + 1}
			}
			return nil
		case name == "c" || abbreviates("command", name, 2):
			if j+1 < len(args) && args[j+1] == "-" {
				return nil
			}
			return rest(j + 1)
		case abbreviates("file", name, 1):
			return nil
		case powerShellValued(name):
			j++
		}
	}
	return nil
}

// powerShellOption returns the lowercased PowerShell option name, or false for positional args.
func powerShellOption(arg string) (string, bool) {
	switch {
	case strings.HasPrefix(arg, "--") && len(arg) > 2:
		return strings.ToLower(arg[2:]), true
	case strings.HasPrefix(arg, "-") && len(arg) > 1:
		return strings.ToLower(arg[1:]), true
	case strings.HasPrefix(arg, "/") && len(arg) > 1 && !strings.ContainsAny(arg[1:], `/\.`):
		return strings.ToLower(arg[1:]), true
	}
	return "", false
}

// abbreviates reports whether name is a prefix of option of at least least characters.
func abbreviates(option, name string, least int) bool {
	return len(name) >= least && strings.HasPrefix(option, name)
}

// powerShellValued reports whether PowerShell option name consumes the following argument.
func powerShellValued(name string) bool {
	switch name {
	case "e", "ec", "ea", "ep", "if", "of", "o", "v", "wd", "w":
		return true
	}
	for _, option := range [...]struct {
		full  string
		least int
	}{{"encodedcommand", 2}, {"encodedarguments", 8}, {"executionpolicy", 2}, {"inputformat", 3}, {"outputformat", 2},
		{"version", 2}, {"windowstyle", 2}, {"workingdirectory", 2}, {"configurationname", 4}, {"settingsfile", 2},
		{"custompipename", 2}, {"psconsolefile", 2}} {
		if abbreviates(option.full, name, option.least) {
			return true
		}
	}
	return false
}

// shellReferenced replaces %s in script with a properly quoted reference to urlVariable.
func shellReferenced(script string, fish bool) string {
	var b strings.Builder
	b.Grow(len(script) + 32)
	stack := []byte{0}
	push := func(c byte) { stack = append(stack, c) }
	pop := func() {
		if len(stack) > 1 {
			stack = stack[:len(stack)-1]
		}
	}
	for i := 0; i < len(script); i++ {
		top := stack[len(stack)-1]
		c := script[i]
		if c == '%' && i+1 < len(script) && script[i+1] == 's' {
			b.WriteString(shellReference(top, fish))
			i++
			continue
		}
		b.WriteByte(c)
		var next byte
		if i+1 < len(script) {
			next = script[i+1]
		}
		// Whether the next byte is consumed as part of an escape or $( sequence.
		takeNext := false
		switch top {
		case '\'':
			switch {
			case c == '\'':
				pop()
			case fish && c == '\\' && (next == '\'' || next == '\\'):
				takeNext = true
			}
		case '"':
			switch {
			case c == '\\':
				takeNext = true
			case c == '"':
				pop()
			case c == '$' && next == '(':
				takeNext = true
				push('(')
			case c == '`' && !fish:
				push('`')
			}
		default:
			switch {
			case c == '\\':
				takeNext = true
			case c == '\'':
				push('\'')
			case c == '"':
				push('"')
			case c == '`' && !fish:
				if top == '`' {
					pop()
				} else {
					push('`')
				}
			case c == '(':
				push('(')
			case c == ')' && top == '(':
				pop()
			}
		}
		if takeNext && i+1 < len(script) {
			i++
			b.WriteByte(script[i])
		}
	}
	return b.String()
}

// shellReference formats a BROWSER_URL variable reference for the active quoting context.
func shellReference(context byte, fish bool) string {
	switch {
	case fish && context == '\'':
		return `'"$` + urlVariable + `"'`
	case fish:
		return `"$` + urlVariable + `"`
	case context == '\'':
		return `'"${` + urlVariable + `}"'`
	case context == '"':
		return "${" + urlVariable + "}"
	}
	return `"${` + urlVariable + `}"`
}

// powerShellQuoted replaces %s in code with target quoted for the active PowerShell string context.
func powerShellQuoted(code, target string) string {
	var b strings.Builder
	b.Grow(len(code) + 2*len(target))
	stack := []rune{0}
	push := func(r rune) { stack = append(stack, r) }
	pop := func() {
		if len(stack) > 1 {
			stack = stack[:len(stack)-1]
		}
	}
	for i := 0; i < len(code); {
		top := stack[len(stack)-1]
		if strings.HasPrefix(code[i:], "%s") {
			switch top {
			case '\'':
				b.WriteString(powerShellSingle(target))
			case '"':
				b.WriteString(powerShellDouble(target))
			default:
				b.WriteByte('\'')
				b.WriteString(powerShellSingle(target))
				b.WriteByte('\'')
			}
			i += 2
			continue
		}
		r, size := utf8.DecodeRuneInString(code[i:])
		b.WriteString(code[i : i+size])
		i += size
		next, nextSize := utf8.DecodeRuneInString(code[i:])
		// Whether the next rune is consumed as an escape, doubled quote, or $( sequence.
		takeNext := false
		switch top {
		case '\'':
			if isPowerShellSingleQuote(r) {
				if nextSize > 0 && isPowerShellSingleQuote(next) {
					takeNext = true
				} else {
					pop()
				}
			}
		case '"':
			switch {
			case r == '`':
				takeNext = true
			case isPowerShellDoubleQuote(r):
				if nextSize > 0 && isPowerShellDoubleQuote(next) {
					takeNext = true
				} else {
					pop()
				}
			case r == '$' && next == '(':
				takeNext = true
				push('(')
			}
		default:
			switch {
			case r == '`':
				takeNext = true
			case isPowerShellSingleQuote(r):
				push('\'')
			case isPowerShellDoubleQuote(r):
				push('"')
			case r == '(' || r == '{':
				push(r)
			case (r == ')' && top == '(') || (r == '}' && top == '{'):
				pop()
			}
		}
		if takeNext && nextSize > 0 {
			b.WriteString(code[i : i+nextSize])
			i += nextSize
		}
	}
	return b.String()
}

// isPowerShellSingleQuote reports whether r is an ASCII or typographic single quote.
func isPowerShellSingleQuote(r rune) bool {
	return r == '\'' || r == '‘' || r == '’' || r == '‚' || r == '‛'
}

// isPowerShellDoubleQuote reports whether r is an ASCII or typographic double quote.
func isPowerShellDoubleQuote(r rune) bool { return r == '"' || r == '“' || r == '”' || r == '„' }

// powerShellSingle escapes single quotes inside a single-quoted PowerShell literal.
func powerShellSingle(s string) string {
	var b strings.Builder
	for _, r := range s {
		if isPowerShellSingleQuote(r) {
			b.WriteRune(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}

// powerShellDouble escapes backticks, variables, and double quotes inside a double-quoted PowerShell literal.
func powerShellDouble(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r == '`' || r == '$' || isPowerShellDoubleQuote(r) {
			b.WriteByte('`')
		}
		b.WriteRune(r)
	}
	return b.String()
}
