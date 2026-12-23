package tools

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/connections"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// The consent line says what an MCP row will run or contact before the user approves it. The prompt exists so the user consents to what
// runs, so hiding execution is worse than showing a secret: the line is never cut, and a value is masked only when its own name says
// it is secret (a long flag such as --api-key, a GITHUB_TOKEN= assignment, a docker-style -e KEY=, an Authorization, Cookie or API key
// header, a URL password, a secret-named query value). Positionals, short flags, packages, images, scripts and URL paths are always
// shown, and the program an interpreter runs inline is never masked, so a secret name inside code cannot hide the code. An argument is
// quoted when it would not read back as exactly that one argument, and one holding control or invisible code points is a $'...' word.

// urlPattern matches a URL with a scheme, and needsQuote matches a character that keeps an argument from reading back as one word.
var (
	urlPattern = lazyRegexp(`\b[A-Za-z][A-Za-z0-9+.-]*://\S+`)
	needsQuote = lazyRegexp("[\\s'\"\\\\;|&$`<>(){}]")
)

// secretWords end a flag or query name segment when its value is a secret, after camelCase and snake_case fold to kebab case.
var secretWords = []string{"token", "secret", "password", "passwd", "apikey", "credential", "credentials", "privatekey", "bearer"}

// valueSuffixes and switchPrefixes name where a secret lives or how it is supplied rather than the secret itself.
var (
	valueSuffixes  = []string{"file", "path", "dir", "env", "var", "name", "url", "uri", "stdin", "prompt", "type", "mode", "method", "scheme", "helper", "cmd", "command"}
	switchPrefixes = []string{"no", "disable", "enable", "skip", "use", "with", "without"}
)

// secretHeaders are header names whose value is masked, longest first so a longer name wins.
var secretHeaders = []string{"x-goog-api-key", "x-access-token", "x-auth-token", "x-api-token", "x-api-key", "api-key", "apikey", "cookie"}

// interpreters lists programs that execute inline code besides shells and PowerShell (handled by the approvals reader).
// versioned lists interpreter stems that may carry a numeric version suffix.
var (
	interpreters = []string{"node", "nodejs", "deno", "bun", "tsx", "ts-node", "ruby", "lua", "luajit", "osascript", "tclsh", "r", "rscript",
		"elixir"}
	versioned = []string{"python", "pypy", "perl", "php"}
)

// kebab folds a flag or query name to lowercase kebab segments.
func kebab(name string) []string {
	var b strings.Builder
	runes := []rune(name)
	for i, r := range runes {
		if i > 0 && unicode.IsUpper(r) && (unicode.IsLower(runes[i-1]) || unicode.IsDigit(runes[i-1])) {
			b.WriteByte('-')
		}
		switch r {
		case '_', '.':
			b.WriteByte('-')
		default:
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return strings.Split(b.String(), "-")
}

// secretFlag reports whether a flag's or query parameter's own name says its value is a secret.
func secretFlag(name string) bool {
	segments := kebab(name)
	last := len(segments) - 1
	if last > 0 && (slices.Contains(valueSuffixes, segments[last]) || slices.Contains(switchPrefixes, segments[0])) {
		return false
	}
	if whole := strings.Join(segments, "-"); whole == "pass" || whole == "pwd" {
		return true
	}
	for i, segment := range segments {
		if segment == "auth" || segment == "authorization" {
			return true
		}
		if slices.ContainsFunc(secretWords, func(word string) bool { return strings.HasSuffix(segment, word) }) {
			return true
		}
		if segment == "key" && i > 0 && (strings.HasSuffix(segments[i-1], "api") || strings.HasSuffix(segments[i-1], "private")) {
			return true
		}
	}
	return false
}

// secretEnv reports whether an env variable name says its value is a secret. AUTH counts unless it is the start of AUTHOR, and AUTHORIZ
// counts again.
func secretEnv(key string) bool {
	upper := strings.ToUpper(key)
	for _, word := range []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "APIKEY", "API_KEY", "CREDENTIAL", "PRIVATEKEY", "PRIVATE_KEY"} {
		if strings.Contains(upper, word) {
			return true
		}
	}
	for at := 0; ; {
		i := strings.Index(upper[at:], "AUTH")
		if i < 0 {
			return false
		}
		rest := upper[at+i+4:]
		if !strings.HasPrefix(rest, "OR") || strings.HasPrefix(rest, "ORIZ") {
			return true
		}
		at += i + 4
	}
}

// plainValue reports whether a value can only be data: no line break, separator, substitution, quote, bracket or redirection.
func plainValue(value string) bool {
	return value != "" && !strings.ContainsFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(";|&$`<>(){}'\"\\", r)
	})
}

// assignment splits a KEY=VALUE whose key is the identifier ending right before the first '=', keeping any prefix such as a short flag.
func assignment(text string) (prefix, key, value string, ok bool) {
	eq := strings.IndexByte(text, '=')
	if eq <= 0 || strings.ContainsFunc(text[:eq], unicode.IsSpace) {
		return "", "", "", false
	}
	start := eq
	for start > 0 && identByte(text[start-1]) {
		start--
	}
	for start < eq && text[start] >= '0' && text[start] <= '9' {
		start++
	}
	if start == eq {
		return "", "", "", false
	}
	return text[:start], text[start:eq], text[eq+1:], true
}

func identByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// maskAssignment masks the value of a KEY=VALUE whose key names a secret. Force masks it whatever the value holds; otherwise only a
// plain data value is masked, so a bare KEY=VALUE that is really an interpreter's inline code is shown.
func maskAssignment(text string, force bool) string {
	prefix, key, value, ok := assignment(text)
	if ok && secretEnv(key) && (force || plainValue(value)) {
		return prefix + key + "=***"
	}
	return text
}

// secretHeader splits a header argument, alone or as --header=... or an attached -H..., into its kept head and the value to mask.
func secretHeader(arg string) (head, value string, ok bool) {
	lower := strings.ToLower(arg)
	i := 0
	switch {
	case strings.HasPrefix(lower, "--header"):
		i = len("--header")
		if i < len(arg) && (arg[i] == '=' || arg[i] == ':') {
			i++
		}
	case strings.HasPrefix(lower, "-h"):
		i = 2
	}
	blanks := func(at int) int {
		for at < len(arg) && (arg[at] == ' ' || arg[at] == '\t') {
			at++
		}
		return at
	}
	colon := func(at int) (int, bool) {
		at = blanks(at)
		if at >= len(arg) || arg[at] != ':' {
			return at, false
		}
		return blanks(at + 1), true
	}
	i = blanks(i)
	matched := false
	for _, name := range []string{"proxy-authorization", "authorization"} {
		if strings.HasPrefix(lower[i:], name) {
			at, found := colon(i + len(name))
			if !found {
				return "", "", false
			}
			i, matched = at, true
			for _, scheme := range []string{"bearer", "basic", "token", "digest"} {
				if strings.HasPrefix(lower[i:], scheme) {
					after := i + len(scheme)
					if next := blanks(after); next > after && next < len(arg) {
						i = next
					}
					break
				}
			}
			break
		}
	}
	if !matched {
		for _, name := range secretHeaders {
			if strings.HasPrefix(lower[i:], name) {
				at, found := colon(i + len(name))
				if !found {
					return "", "", false
				}
				i, matched = at, true
				break
			}
		}
	}
	if !matched || i >= len(arg) || unicode.IsSpace(rune(arg[i])) {
		return "", "", false
	}
	return arg[:i], arg[i:], true
}

// maskArg returns how one argv entry is shown and whether the next entry is a secret value. Interpreter is true while argv[0] is an
// interpreter and its own options are being read: a named-secret flag then shows its value, which may be the script or its code, but
// an attached --flag= secret is still masked.
func maskArg(arg string, interpreter bool) (string, bool) {
	if head, value, ok := secretHeader(arg); ok && !strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return head + "***", false
	}
	if strings.HasPrefix(arg, "--") {
		body := arg[2:]
		end := strings.IndexAny(body, "=:")
		if end == 0 || body == "" {
			return arg, false
		}
		name, sep := body, ""
		if end > 0 {
			name, sep = body[:end], body[end:end+1]
		}
		flag := "--" + name + sep
		if secretFlag(name) {
			if sep == "" {
				return arg, !interpreter
			}
			return flag + "***", false
		}
		if sep != "" {
			return flag + maskAssignment(arg[len(flag):], true), false
		}
		return arg, false
	}
	return maskAssignment(arg, false), false
}

func baseWord(word string) string {
	if at := strings.LastIndexAny(word, `/\`); at >= 0 {
		return word[at+1:]
	}
	return word
}

// interpreter reports whether word is a program that executes inline code: any shell or PowerShell recognized by the approvals reader
// (allowing paths, version suffixes, and .exe), or another listed interpreter.
func interpreter(word string) bool {
	if _, ok := shell.ShellName(word); ok {
		return true
	}
	if _, ok := shell.PowerShellName(word); ok {
		return true
	}
	name := strings.TrimSuffix(strings.ToLower(baseWord(word)), ".exe")
	if slices.Contains(interpreters, name) {
		return true
	}
	for _, stem := range versioned {
		if rest, ok := strings.CutPrefix(name, stem); ok && strings.Trim(rest, "0123456789.") == "" {
			return true
		}
	}
	return false
}

// inlineRead records where the approvals reader detects inline code execution in a launch command.
type inlineRead struct {
	// Indices in args where a wrapped or package-run interpreter may start
	starts []int
	// Whether the executed command may be an interpreter, so a later -e is its eval flag rather than a docker-style env var
	code bool
	// Whether the launch exceeds the reader's depth or length limits so any argument could belong to an interpreter
	unread bool
}

// vector identifies the slice of args a wrapper runs along with any find-style {} substitutions applied along the way.
type vector struct {
	at, end int
	fills   string
}

// readInline inspects a launch command for the consent display. It traces the command and nested wrappers or package runners across all
// option interpretations in the approvals reader, marking any path that launches an interpreter. Wrappers passing strings to a shell,
// building commands dynamically, or executing stdin also count as inline code so the consent line keeps code unmasked. Launches that hit
// reader limits treat all arguments as potential code.
func readInline(command string, args []string) inlineRead {
	read := inlineRead{code: interpreter(command)}
	l := shell.New(shell.Join(slices.Concat([]string{command}, args)...))
	seen := map[vector]bool{}
	var follow func(name string, words []string, base int, fills string)
	follow = func(name string, words []string, base int, fills string) {
		l.Enter()
		defer l.Leave()
		for _, run := range l.Runs(name, words) {
			if run.Shell || run.Unknown != "" || run.Executes() {
				read.code = true
			}
			argv := run.Argv(words)
			if len(argv) == 0 {
				continue
			}
			filled := fills
			if run.Fill != "" {
				filled += run.Fill + "\x00"
			}
			id := vector{base + run.At, base + run.At + len(argv), filled}
			if seen[id] {
				continue
			}
			seen[id] = true
			if interpreter(argv[0]) {
				read.starts, read.code = append(read.starts, id.at), true
				continue
			}
			follow(argv[0], argv[1:], id.at+1, filled)
		}
	}
	if err := l.Run(func() { follow(command, args, 0, "") }); err != nil || l.Incomplete() != "" {
		read.code, read.unread = true, true
	}
	return read
}

// inlineCode matches an interpreter's inline-program flag (-c, -e, -E, -p, -r, --eval, --print, --command, and -command through its
// -c) and reports whether the program is attached to it.
func inlineCode(arg string) (matched, attached bool) {
	lower := strings.ToLower(arg)
	rest := ""
	switch {
	case len(arg) >= 2 && arg[0] == '-' && strings.IndexByte("cepr", lower[1]) >= 0:
		rest = arg[2:]
	case strings.HasPrefix(lower, "--eval"):
		rest = arg[len("--eval"):]
	case strings.HasPrefix(lower, "--print"):
		rest = arg[len("--print"):]
	case strings.HasPrefix(lower, "--command"):
		rest = arg[len("--command"):]
	default:
		return false, false
	}
	return true, rest != ""
}

func maskFlagValues(command string, args []string) []string {
	out := make([]string, 0, len(args))
	interp := interpreter(command)
	read := readInline(command, args)
	envForce := !read.code
	codeNext, maskNext, envNext := false, false, false
	for i, arg := range args {
		if read.unread || slices.Contains(read.starts, i-1) {
			// Enable inline-code display once we pass a wrapped interpreter name so its eval flags stay unmasked.
			interp = true
		}
		if codeNext {
			out = append(out, arg)
			codeNext, interp = false, false
			continue
		}
		if maskNext {
			maskNext = false
			if !strings.HasPrefix(arg, "-") {
				out = append(out, "***")
				continue
			}
		}
		if envNext {
			out = append(out, maskAssignment(arg, true))
			envNext = false
			continue
		}
		if interp {
			if matched, attached := inlineCode(arg); matched {
				out = append(out, arg)
				codeNext = !attached
				interp = codeNext
				continue
			}
			if !strings.HasPrefix(arg, "-") {
				interp = false
			}
		}
		if envForce && (arg == "-e" || arg == "--env") {
			out = append(out, arg)
			envNext = true
			continue
		}
		shown, next := maskArg(arg, interp)
		out = append(out, shown)
		maskNext = next
	}
	return out
}

// maskURL masks a userinfo password and secret-named query values. Host, path, other query values and the fragment stay, because the
// path of a script URL is the code that runs.
func maskURL(link string) string {
	head, rest, _ := strings.Cut(link, "://")
	rest, fragment, hashed := strings.Cut(rest, "#")
	rest, query, questioned := strings.Cut(rest, "?")
	authority, path, slashed := strings.Cut(rest, "/")
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		if user, _, ok := strings.Cut(authority[:at], ":"); ok {
			authority = user + ":***@" + authority[at+1:]
		}
	}
	var b strings.Builder
	b.WriteString(head)
	b.WriteString("://")
	b.WriteString(authority)
	if slashed {
		b.WriteByte('/')
		b.WriteString(path)
	}
	if questioned {
		pairs := strings.Split(query, "&")
		for i, pair := range pairs {
			if key, _, eq := strings.Cut(pair, "="); eq && (strings.EqualFold(key, "key") || secretFlag(key)) {
				pairs[i] = key + "=***"
			}
		}
		b.WriteByte('?')
		b.WriteString(strings.Join(pairs, "&"))
	}
	if hashed {
		b.WriteByte('#')
		b.WriteString(fragment)
	}
	return b.String()
}

func maskURLs(text string) string {
	return urlPattern().ReplaceAllStringFunc(text, maskURL)
}

// scrub shows one value as written with named secrets in URLs masked, never cut. Tabs and line breaks become escapes because the consent
// line is one line, and every hidden or combining code point is made visible.
func scrub(text string) string {
	shown := tools.Visible(strings.NewReplacer("\t", `\t`, "\n", `\n`).Replace(maskURLs(text)))
	var b strings.Builder
	for _, r := range shown {
		if r == 0xfffc || unicode.In(r, unicode.Mn, unicode.Me) {
			b.WriteString(escapeRune(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// hiddenRune reports a control, format, non-space separator or combining code point.
func hiddenRune(r rune) bool {
	return !unicode.IsPrint(r) || unicode.In(r, unicode.Mn, unicode.Me, unicode.Mc) || r == 0xfffc
}

func escapeRune(r rune) string {
	switch r {
	case '\n':
		return `\n`
	case '\t':
		return `\t`
	case '\r':
		return `\r`
	}
	switch {
	case r <= 0xff:
		return fmt.Sprintf(`\x%02x`, r)
	case r <= 0xffff:
		return fmt.Sprintf(`\u%04x`, r)
	}
	return fmt.Sprintf(`\U%08x`, r)
}

// word renders one argv entry as one shell word: a pair of single quotes for an empty argument, quotes around one a shell would split, and a $'...' word with
// visible escapes for one holding hidden code points, so a real newline never reads as the literal text \n.
func word(arg string) string {
	shown := maskURLs(arg)
	if strings.ContainsFunc(shown, hiddenRune) {
		var b strings.Builder
		b.WriteString("$'")
		for _, r := range shown {
			switch {
			case r == '\\':
				b.WriteString(`\\`)
			case r == '\'':
				b.WriteString(`\'`)
			case hiddenRune(r):
				b.WriteString(escapeRune(r))
			default:
				b.WriteRune(r)
			}
		}
		b.WriteString("'")
		return b.String()
	}
	if shown == "" || needsQuote().MatchString(shown) {
		return "'" + strings.ReplaceAll(shown, "'", `'"'"'`) + "'"
	}
	return shown
}

// launchTarget describes a server entry for the consent line. A URL wins over a command, as the transport choice does; a stdio entry
// also names the env vars it adds and its working directory.
func launchTarget(raw map[string]any) *connections.Launch {
	if link, ok := raw["url"].(string); ok && strings.TrimSpace(link) != "" {
		return &connections.Launch{Kind: "remote", Target: scrub(strings.TrimSpace(link))}
	}
	command, ok := raw["command"].(string)
	if !ok || strings.TrimSpace(command) == "" {
		return nil
	}
	var argv []string
	switch args := raw["args"].(type) {
	case string:
		argv = []string{args}
	case []any:
		for _, a := range args {
			if a != nil {
				argv = append(argv, fmt.Sprint(a))
			}
		}
	case []string:
		argv = args
	}
	words := []string{word(command)}
	for _, arg := range maskFlagValues(command, argv) {
		words = append(words, word(arg))
	}
	out := &connections.Launch{Kind: "stdio", Target: strings.Join(words, " ")}
	for _, key := range slices.Sorted(maps.Keys(envOf(raw["env"]))) {
		if strings.TrimSpace(key) != "" {
			out.Env = append(out.Env, scrub(key))
		}
	}
	if cwd, ok := raw["cwd"].(string); ok && strings.TrimSpace(cwd) != "" {
		out.Cwd = word(cwd)
	}
	return out
}
