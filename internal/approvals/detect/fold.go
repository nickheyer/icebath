package detect

import (
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Shell metacharacters, quotes, and Python whitespace characters that delimit a path word.
const pathStop = strs.SpaceClass + `'"` + "`" + `;|&<>()`

// Regex capturing the subpath beneath a folded home so its separators can be normalized to /.
const pathTail = `(?<tail>(?:[/\\][^/\\` + pathStop + `]*)+)`

var (
	pathSeparators = native(`[/\\]+`)
	driveOnly      = native(`\A[A-Za-z]:\z`)
	driveSpelled   = native(`\A([A-Za-z]):[/\\](.+)\z`)
)

// Environment variables that can reference a home directory.
var homeVariables = []string{"HOME", "LOCALAPPDATA", "APPDATA", "USERPROFILE", "XDG_CONFIG_HOME"}

// fold rewrites one home-directory representation into its canonical ~ form.
type fold struct {
	re          *regexp2.Regexp
	replacement string
	// When true, replace the matched home directory itself without expecting a subpath.
	bare bool
	// When true, only apply if the command contains ~, $, or %.
	spelled bool
}

// components splits path on forward and backward slashes, discarding empty segments.
func components(path string) []string {
	var out []string
	for _, part := range pathSeparators().Split(path, -1) {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// spellComponent escapes a path component while allowing optional backslash-escaped spaces (e.g., Git Bash). A rune that is not
// printable is written as \x{hex}, which regexp2 reads back for every code point. regexp2.Escape writes such a rune from U+0100 up as
// \u followed by as many hex digits as the code point needs, and \u reads exactly four, so a home folder named with a rune such as
// U+200B or U+E0041 would fail to compile or match a different rune.
func spellComponent(component string) string {
	var b strings.Builder
	for _, r := range component {
		switch {
		case r == ' ':
			b.WriteString(`\\? `)
		case !unicode.IsPrint(r):
			b.WriteString(`\x{` + strconv.FormatInt(int64(r), 16) + `}`)
		case strings.ContainsRune(patternSyntax, r):
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// patternSyntax lists the runes regexp2 reads as syntax outside a character class, the same set regexp2.Escape escapes.
const patternSyntax = `\.+*?()|[]{}^$# `

// prefixPattern matches path as a directory prefix with a trailing subpath captured in tail.
// Empty paths and bare drive roots return nil so / or C: do not rewrite unrelated paths.
func prefixPattern(path string) *regexp2.Regexp {
	parts := components(path)
	if len(parts) == 0 || len(parts) == 1 && driveOnly().MatchString(parts[0]) {
		return nil
	}
	sep, tail := `[/\\]`, pathTail
	if len(parts) == 1 && runtime.GOOS != "windows" && strings.HasPrefix(path, "/") {
		sep, tail = `(?:\\?/)`, `(?<tail>(?:\\?/[^/\\`+pathStop+`]*)+)`
	}
	lead := sep + `*`
	if len(parts) == 1 {
		lead = `(?<![\p{L}\p{N}_.~$}/\\-])` + sep + `+`
	}
	spelled := make([]string, len(parts))
	for i, part := range parts {
		spelled[i] = spellComponent(part)
	}
	return regexp2.MustCompile(lead+strings.Join(spelled, sep+`+`)+tail, regexp2.None)
}

// barePattern matches path as a standalone token (at least two components).
func barePattern(path string) *regexp2.Regexp {
	parts := components(path)
	if len(parts) < 2 {
		return nil
	}
	spelled := make([]string, len(parts))
	for i, part := range parts {
		spelled[i] = spellComponent(part)
	}
	return regexp2.MustCompile(`(?<![^`+strs.SpaceClass+`'"`+"`"+`=;|&<>(])[/\\]*`+strings.Join(spelled, `[/\\]+`)+`[/\\]?(?=[`+pathStop+`*]|$)`, regexp2.None)
}

// msysSpellings returns Git Bash drive variants (/c/... and /C/...) for a Windows drive path.
func msysSpellings(path string) []string {
	m := driveSpelled().FindStringSubmatch(path)
	if m == nil {
		return nil
	}
	return []string{"/" + strings.ToLower(m[1]) + "/" + m[2], "/" + strings.ToUpper(m[1]) + "/" + m[2]}
}

// pathBelow returns path relative to root using / separators, or false if path is not under root.
func pathBelow(root, path string) (string, bool) {
	rootParts, pathParts := components(root), components(path)
	if len(rootParts) == 0 || len(pathParts) <= len(rootParts) {
		return "", false
	}
	for i, want := range rootParts {
		got := pathParts[i]
		if runtime.GOOS == "windows" {
			got, want = pythonLowerName(got), pythonLowerName(want)
		}
		if got != want {
			return "", false
		}
	}
	return strings.Join(pathParts[len(rootParts):], "/"), true
}

// homeSpellings expands paths into absolute forms (with MSYS variants) and variable-relative forms (~, $HOME, etc.).
func homeSpellings(paths []string) (absolute, relative []string) {
	for _, path := range paths {
		if path == "" {
			continue
		}
		for _, written := range append([]string{path}, msysSpellings(path)...) {
			if !slices.Contains(absolute, written) {
				absolute = append(absolute, written)
			}
		}
	}
	home := os.Getenv("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	type root struct{ prefix, path string }
	roots := []root{{"~", home}}
	for _, name := range homeVariables {
		value := os.Getenv(name)
		if name == "HOME" {
			value = home
		}
		for _, prefix := range []string{"$" + name, "${" + name + "}", "%" + name + "%"} {
			roots = append(roots, root{prefix, value})
		}
	}
	for _, r := range roots {
		if r.path == "" {
			continue
		}
		for _, spelled := range append([]string{r.path}, msysSpellings(r.path)...) {
			for _, candidate := range absolute {
				tail, ok := pathBelow(spelled, candidate)
				if written := r.prefix + "/" + tail; ok && !slices.Contains(relative, written) {
					relative = append(relative, written)
				}
			}
		}
	}
	return absolute, relative
}

// spelling records a home path pattern and whether it uses ~ or an environment variable.
type spelling struct {
	path    string
	spelled bool
}

// longestFirst deduplicates spellings and sorts them longest-first while preserving tie order.
func longestFirst(spellings []spelling) []spelling {
	var out []spelling
	for _, s := range spellings {
		if s.path != "" && !slices.ContainsFunc(out, func(o spelling) bool { return o.path == s.path }) {
			out = append(out, s)
		}
	}
	slices.SortStableFunc(out, func(a, b spelling) int { return utf8.RuneCountInString(b.path) - utf8.RuneCountInString(a.path) })
	return out
}

// icebathFolds builds fold rules mapping configured icebath home directories to ~/.icebath.
func icebathFolds(homes []string) []fold {
	absolute, relative := homeSpellings(homes)
	var spellings []spelling
	for _, path := range absolute {
		spellings = append(spellings, spelling{path, false})
	}
	for _, path := range relative {
		spellings = append(spellings, spelling{path, true})
	}
	sorted := longestFirst(spellings)
	var out []fold
	for _, s := range sorted {
		if re := prefixPattern(s.path); re != nil {
			out = append(out, fold{re: re, replacement: "~/.icebath", spelled: s.spelled})
		}
	}
	for _, s := range sorted {
		if re := barePattern(s.path); re != nil {
			out = append(out, fold{re: re, replacement: "~/.icebath", bare: true, spelled: s.spelled})
		}
	}
	return out
}

// userFolds builds fold rules mapping the user's home directory variants to ~.
func userFolds() []fold {
	home, _ := os.UserHomeDir()
	paths := []string{home, "", os.Getenv("HOME")}
	if home != "" {
		paths[1] = fsx.Resolved(home)
	}
	var spellings []spelling
	for _, path := range paths {
		spellings = append(spellings, spelling{path, false})
	}
	for _, path := range paths {
		for _, drive := range msysSpellings(path) {
			spellings = append(spellings, spelling{drive, false})
		}
	}
	var out []fold
	for _, s := range longestFirst(spellings) {
		if re := prefixPattern(s.path); re != nil {
			out = append(out, fold{re: re, replacement: "~"})
		}
	}
	return out
}

// apply rewrites matched home prefixes or standalone paths to f.replacement with / separators.
func (f fold) apply(command string) string {
	return foldMatches(f.re, command, func(m *regexp2.Match) string {
		if f.bare {
			return f.replacement
		}
		tail := ""
		if g := m.GroupByName("tail"); g != nil {
			tail = g.String()
		}
		return f.replacement + strings.ReplaceAll(strings.ReplaceAll(tail, `\/`, "/"), `\`, "/")
	})
}

// foldMatches replaces matches of re in command while respecting odd trailing backslashes before whitespace
// so sibling directory names like "icebath data backup" are not mis-folded.
func foldMatches(re *regexp2.Regexp, command string, replace func(m *regexp2.Match) string) string {
	m, err := re.FindStringMatch(command)
	if err != nil || m == nil {
		return command
	}
	var b strings.Builder
	last := 0
	for m != nil {
		start, n := m.ByteRange()
		end := start + n
		b.WriteString(command[last:start])
		b.WriteString(foldOne(re, command, m, start, end, replace))
		last = end
		if m, err = re.FindNextMatch(m); err != nil {
			break
		}
	}
	b.WriteString(command[last:])
	return b.String()
}

// foldOne computes the replacement for a single foldMatches match.
func foldOne(re *regexp2.Regexp, command string, m *regexp2.Match, start, end int, replace func(m *regexp2.Match) string) string {
	text, rest := command[start:end], command[end:]
	odd := (len(text)-len(strings.TrimRight(text, `\`)))%2 == 1
	if !odd || !strings.HasPrefix(rest, " ") && !strings.HasPrefix(rest, "\t") {
		return replace(m)
	}
	tail := ""
	if g := m.GroupByName("tail"); g != nil {
		tail = g.String()
	}
	if strings.Trim(tail, `\`) == "" {
		return text
	}
	shorter, err := re.FindStringMatchStartingAt(command[:end-1], start)
	if err != nil || shorter == nil {
		return text
	}
	at, n := shorter.ByteRange()
	if at != start {
		return text
	}
	return replace(shorter) + command[at+n:end]
}

// fold normalizes icebath home paths to ~/.icebath first, then user home paths to ~.
func (r *Reader) fold(command string) string {
	spelled := strings.ContainsAny(command, "~$%")
	for _, f := range r.icebath {
		if !f.spelled || spelled {
			command = f.apply(command)
		}
	}
	for _, f := range r.user {
		command = f.apply(command)
	}
	return command
}
