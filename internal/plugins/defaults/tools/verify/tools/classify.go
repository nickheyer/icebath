package tools

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// adHocCommand is the canonical command recorded for agent-written verification scripts.
const adHocCommand = "ad-hoc verification script"

// summaryChars is the maximum number of output characters retained in the ledger.
const summaryChars = 2000

var (
	// adHocPrefixes identifies temporary verification scripts created when a project defines no checks.
	adHocPrefixes = []string{"icebath-verify-", "icebath-ad-hoc-"}
	// Windows program suffixes, which interpreterOf drops.
	exeSuffix = lazyRegexp(`(?i)\.(?:exe|bat|cmd)$`)
	// Interpreters besides the shells, which the approvals reader names.
	interpreter = lazyRegexp(`^(?:python3|python|node|ruby|perl|py)(?:[0-9]+(?:\.[0-9]+)*)?$`)
	version     = lazyRegexp(`[0-9.]+$`)
	// Python flags after which the next argument is still the target module.
	harmlessFlag = lazyRegexp(`^-(?:[IBuEsSOd]+|3(?:\.\d+)?|[WX].*)$`)
	dotSlash     = lazyRegexp(`^(?:\./)+`)
	// Arguments that indicate a targeted test run rather than the full suite.
	targetExtensions = []string{".py", ".js", ".jsx", ".ts", ".tsx", ".rs", ".go", ".java"}
	targetPrefixes   = []string{"test_", "tests", "spec", "__tests__"}
	// Command keywords mapped to check kinds, matched in order.
	kinds = []struct {
		words []string
		kind  string
	}{
		{[]string{"lint", "eslint", "ruff"}, "lint"},
		{[]string{"typecheck", "tsc", "mypy", "pyright", "ty"}, "typecheck"},
		{[]string{"build"}, "build"},
		{[]string{"fmt", "format"}, "format"},
	}
	// Command prefixes that invoke pytest.
	pytests = [][]string{{"python", "-m", "pytest"}, {"python3", "-m", "pytest"}, {"uv", "run", "pytest"}, {"poetry", "run", "pytest"},
		{"pipenv", "run", "pytest"}}
	// Wrappers that run their command in place and hand back its exit status, by the name the approvals reader reads them under.
	statusWrappers = []string{"env", "command", "time", "timeout", "nice", "nohup", "stdbuf"}
)

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// segment represents one top-level command in a shell line and its trailing control operator.
type segment struct {
	words    []string
	operator string
}

// segments splits a shell line into top-level commands and operators, respecting quotes and escapes.
func segments(command string, posix bool) []segment {
	type piece struct{ raw, operator string }
	var pieces []piece
	start, i := 0, 0
	var quote byte
	escaped := false
	for i < len(command) {
		c := command[i]
		if escaped || c == '\\' && quote != '\'' {
			escaped = !escaped
			i++
			continue
		}
		if quote != 0 || c == '\'' || c == '"' {
			switch {
			case c == quote:
				quote = 0
			case quote == 0:
				quote = c
			}
			i++
			continue
		}
		operator := ""
		rest := command[i:]
		switch {
		case strings.HasPrefix(rest, "&&") || strings.HasPrefix(rest, "||") || strings.HasPrefix(rest, "|&"):
			operator = rest[:2]
		case c == '\n':
			operator = ";"
		case c == ';' || c == '|' || c == '&' && (i == 0 || command[i-1] != '<' && command[i-1] != '>') && !strings.HasPrefix(rest, "&>"):
			operator = string(c)
		}
		if operator == "" {
			i++
			continue
		}
		raw := strings.TrimSpace(command[start:i])
		if raw == "" {
			return nil
		}
		pieces = append(pieces, piece{raw, operator})
		if c == '\n' {
			i++
		} else {
			i += len(operator)
		}
		start = i
	}
	if quote != 0 || escaped {
		return nil
	}
	if trailing := strings.TrimSpace(command[start:]); trailing != "" {
		pieces = append(pieces, piece{trailing, ""})
	} else if len(pieces) > 0 && pieces[len(pieces)-1].operator != ";" {
		return nil
	}
	out := make([]segment, 0, len(pieces))
	for _, p := range pieces {
		split := strs.Shell
		if !posix {
			split = literalSplit
		}
		words, err := split(p.raw)
		if err != nil || len(words) == 0 {
			return nil
		}
		out = append(out, segment{words, p.operator})
	}
	return out
}

// literalSplit splits a command line into words, stripping quotes while preserving backslashes (for Windows paths).
func literalSplit(line string) ([]string, error) {
	var words []string
	var word strings.Builder
	in := false
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case c == '\'' || c == '"':
			end := strings.IndexByte(line[i+1:], c)
			if end < 0 {
				return nil, fmt.Errorf("No closing quotation")
			}
			word.WriteString(line[i+1 : i+1+end])
			in, i = true, i+1+end
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if in {
				words = append(words, word.String())
				word.Reset()
				in = false
			}
		default:
			word.WriteByte(c)
			in = true
		}
	}
	if in {
		words = append(words, word.String())
	}
	return words, nil
}

// ownStatus returns the exit status for the segment at index when unambiguously attributed by the shell.
// It returns false for backgrounded commands, segments before the last ';', '||' chains, and non-initial pipeline stages.
func ownStatus(segs []segment, at, code int, pipeline []int) (int, bool) {
	if len(segs) == 0 || at < 0 || at >= len(segs) {
		return 0, false
	}
	for _, s := range segs {
		if s.operator == "&" {
			return 0, false
		}
	}
	start := 0
	for i, s := range segs[:len(segs)-1] {
		if s.operator == ";" {
			start = i + 1
		}
	}
	if at < start {
		return 0, false
	}
	sequence := segs[start : len(segs)-1]
	operators := map[string]bool{}
	for _, s := range sequence {
		operators[s.operator] = true
	}
	switch {
	case operators["||"]:
		return 0, false
	case operators["|"] || operators["|&"]:
		first := start
		for i, s := range sequence {
			if s.operator != "|" && s.operator != "|&" {
				first = start + i + 1
			}
		}
		ran := !operators["&&"] || code == 0
		if ran && len(pipeline) >= 2 && at == first {
			return pipeline[0], true
		}
		return 0, false
	case len(operators) == 0:
		return code, true
	case len(operators) == 1 && operators["&&"] && code == 0:
		return code, true
	}
	return 0, false
}

// canonicalWords splits a canonical command and strips leading "./" prefixes.
func canonicalWords(canonical string) []string {
	words, err := strs.Shell(canonical)
	if err != nil {
		return nil
	}
	var out []string
	leading := dotSlash()
	for _, w := range words {
		if w != "" {
			out = append(out, leading.ReplaceAllString(strings.TrimSpace(w), ""))
		}
	}
	return out
}

// unwrapped returns the command index in words for the status-preserving wrapper at i, parsing options via the approvals
// reader. Returns false if words[i] is not a supported wrapper, does not run an explicit command, invokes a shell string, constructs a
// command dynamically, fails option parsing, or yields conflicting command indices across option interpretations.
func unwrapped(words []string, i int) (int, bool) {
	if name, ok := shell.WrapperName(words[i]); !ok || !slices.Contains(statusWrappers, name) {
		return 0, false
	}
	runs := shell.Runs(words[i], words[i+1:])
	if len(runs) == 0 {
		return 0, false
	}
	for _, run := range runs {
		if run.Shell || run.Unknown != "" || run.Rejected || run.Feed != "" || run.At != runs[0].At {
			return 0, false
		}
	}
	return i + 1 + runs[0].At, true
}

// stripPrefix removes leading assignments, the noglob modifier and the status-preserving wrappers in front of a command.
func stripPrefix(words []string) []string {
	i := 0
	for i < len(words) && strings.Contains(words[i], "=") && !strings.HasPrefix(words[i], "-") {
		i++
	}
	for i < len(words) {
		if words[i] == "noglob" {
			i++
			continue
		}
		next, ok := unwrapped(words, i)
		if !ok {
			break
		}
		i = next
	}
	return slices.Clone(words[min(i, len(words)):])
}

// base returns the final path component, treating backslashes as forward slashes.
func base(word string) string {
	name := strings.ReplaceAll(word, `\`, "/")
	return name[strings.LastIndex(name, "/")+1:]
}

// interpreterOf returns the normalized interpreter family for word, or "" if unrecognized. Shell names are normalized via the approvals
// reader across paths, version suffixes, and restricted-shell variants.
func interpreterOf(word string) string {
	name := exeSuffix().ReplaceAllString(dotSlash().ReplaceAllString(base(word), ""), "")
	if family, ok := shell.ShellName(name); ok {
		return family
	}
	if !interpreter().MatchString(name) {
		return ""
	}
	if family := version().ReplaceAllString(name, ""); family != "py" {
		return family
	}
	return "python"
}

// normalize canonicalizes command tokens by stripping "./", normalizing interpreter families, and dropping harmless Python flags.
func normalize(words []string) []string {
	out := make([]string, 0, len(words))
	leading, harmless := dotSlash(), harmlessFlag()
	for i := 0; i < len(words); {
		family := interpreterOf(words[i])
		if family != "" {
			out = append(out, family)
		} else {
			out = append(out, leading.ReplaceAllString(words[i], ""))
		}
		i++
		if family == "python" {
			for i < len(words) && harmless.MatchString(words[i]) {
				if words[i] == "-W" || words[i] == "-X" {
					i += 2
				} else {
					i++
				}
			}
		}
	}
	return out
}

// spellings returns equivalent command invocations for a canonical command.
func spellings(needle []string) [][]string {
	out := [][]string{needle}
	if len(needle) >= 3 && needle[1] == "run" && slices.Contains([]string{"npm", "pnpm", "yarn", "bun"}, needle[0]) {
		out = append(out, []string{needle[0], needle[2]})
	}
	if len(needle) == 1 && needle[0] == "pytest" {
		out = append(out, pytests...)
	}
	return out
}

// scriptRun returns the script path and trailing arguments when words invokes a shell on a script file, parsing shell options via the
// approvals reader. Returns false when words does not start with a shell or when any option interpretation runs an inline command, reads
// stdin, or resolves a different script position.
func scriptRun(words []string) ([]string, bool) {
	if len(words) < 2 {
		return nil, false
	}
	if _, ok := shell.ShellName(words[0]); !ok {
		return nil, false
	}
	args := words[1:]
	calls := shell.Calls(words[0], args)
	if len(calls) == 0 {
		return nil, false
	}
	for _, call := range calls {
		if _, ok := call.Script(args); !ok || call.Operand != calls[0].Operand {
			return nil, false
		}
	}
	return args[calls[0].Operand:], true
}

// match represents a matched canonical command, its trailing arguments, and its attributed exit status.
type match struct {
	canonical string
	trailing  []string
	status    int
	known     bool
}

// findCanonical returns the first segment matching a canonical command, optionally requiring an attributed exit status.
func findCanonical(command string, canonicals []string, code int, pipeline []int, attributed bool) *match {
	segs := segments(command, true)
	for _, canonical := range canonicals {
		needle := canonicalWords(canonical)
		if len(needle) == 0 {
			continue
		}
		for i, seg := range segs {
			status, known := ownStatus(segs, i, code, pipeline)
			if !known && attributed {
				continue
			}
			stripped := stripPrefix(seg.words)
			readings := [][]string{normalize(stripped)}
			// A recipe that is a script path is also run by a shell given that script.
			if script, ok := scriptRun(stripped); ok && len(needle) == 1 && strings.Contains(needle[0], "/") {
				readings = append(readings, normalize(script))
			}
			for _, spelling := range spellings(needle) {
				spelling = normalize(spelling)
				for _, words := range readings {
					if len(words) >= len(spelling) && slices.Equal(words[:len(spelling)], spelling) {
						return &match{canonical, words[len(spelling):], status, known}
					}
				}
			}
		}
	}
	return nil
}

// kindOf classifies a canonical command as lint, typecheck, build, format, check, or test.
func kindOf(canonical string) string {
	lower := strings.ToLower(canonical)
	for _, group := range kinds {
		for _, word := range group.words {
			if strings.Contains(lower, word) {
				return group.kind
			}
		}
	}
	if strings.Contains(lower, "check") && !strings.Contains(lower, "test") {
		return "check"
	}
	return "test"
}

// target reports whether a trailing argument specifies a test target rather than a flag.
func target(arg string) bool {
	if arg == "" || strings.HasPrefix(arg, "-") || strings.Contains(arg, "=") {
		return false
	}
	if strings.ContainsAny(arg, `/\`) || strings.Contains(arg, "::") {
		return true
	}
	return slices.ContainsFunc(targetExtensions, func(ext string) bool { return strings.HasSuffix(arg, ext) }) ||
		slices.ContainsFunc(targetPrefixes, func(prefix string) bool { return strings.HasPrefix(arg, prefix) })
}

// under reports whether path is an absolute path equal to or inside folder.
func under(path, folder string) bool {
	if folder == "" || !filepath.IsAbs(fsx.ExpandHome(path)) {
		return false
	}
	return fsx.Within(fsx.Written(path), fsx.Written(folder))
}

// tempScript reports whether word points to a temporary verification script outside the project root.
func tempScript(word, root string, temps []string) bool {
	name := base(word)
	if !slices.ContainsFunc(adHocPrefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) {
		return false
	}
	return slices.ContainsFunc(temps, func(temp string) bool { return under(word, temp) }) && !under(word, root)
}

// interpreterWord reports whether word invokes a known interpreter.
func interpreterWord(word string) bool {
	return interpreterOf(word) != ""
}

// adHocRun reports whether a segment executes a temporary verification script directly or via an interpreter.
func adHocRun(words []string, root string, temps []string) bool {
	words = stripPrefix(words)
	if len(words) == 0 {
		return false
	}
	command := words[0]
	if tempScript(command, root, temps) {
		return true
	}
	if !interpreterWord(command) {
		return false
	}
	for _, word := range words[1:] {
		if tempScript(word, root, temps) {
			return true
		}
		if word != "--" && !strings.HasPrefix(word, "-") {
			return false
		}
	}
	return false
}

// adHoc reports whether command executes a temporary verification script with an attributed exit status.
func adHoc(command, root string, code int, temps []string) bool {
	for _, posix := range []bool{true, false} {
		segs := segments(command, posix)
		for i, seg := range segs {
			if _, known := ownStatus(segs, i, code, nil); known && adHocRun(seg.words, root, temps) {
				return true
			}
		}
	}
	return false
}

// summarize trims output and elides the middle when it exceeds summaryChars.
func summarize(output string) string {
	output = strings.TrimSpace(output)
	n := utf8.RuneCountInString(output)
	if n <= summaryChars {
		return output
	}
	head := summaryChars / 3
	return fmt.Sprintf("%s\n... [%d chars omitted] ...\n%s", strs.Head(output, head), n-summaryChars, strs.Tail(output, summaryChars-head))
}
