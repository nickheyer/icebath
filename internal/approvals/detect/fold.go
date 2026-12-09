package detect

import (
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Shell metacharacters, quotes and blanks that end a path word; the blanks are Python's whitespace, which regexp2's \s lacks part of
const pathStop = strs.SpaceClass + `'"` + "`" + `;|&<>()`

// Path below a folded home, captured so its separators can be rewritten to /
const pathTail = `(?<tail>(?:[/\\][^/\\` + pathStop + `]*)+)`

var (
	pathSeparators = regexp.MustCompile(`[/\\]+`)
	driveOnly      = regexp.MustCompile(`\A[A-Za-z]:\z`)
	driveSpelled   = regexp.MustCompile(`\A([A-Za-z]):[/\\](.+)\z`)
)

// Variables a shell names a home folder through, read for the spellings of the icebath home below them
var homeVariables = []string{"HOME", "LOCALAPPDATA", "APPDATA", "USERPROFILE", "XDG_CONFIG_HOME"}

// Fold of one spelling of a home folder into the form the rules match
type fold struct {
	re          *regexp2.Regexp
	replacement string
	// The home as a word of its own folds whole; otherwise the path below it is kept after the replacement
	bare bool
	// Spelled through ~ or a variable, tried only on commands that write one of ~, $ or %
	spelled bool
}

// Components of a path, split on either separator
func components(path string) []string {
	var out []string
	for _, part := range pathSeparators.Split(path, -1) {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// Component as a pattern, an escaped space written in front of a space matching too: Git Bash writes /c/Users/John\ Smith for the
// folder John Smith
func spellComponent(component string) string {
	return strings.ReplaceAll(regexp2.Escape(component), `\ `, `\\? `)
}

// Pattern of the path as a folder prefix of a word, the path below captured. A path with no components or a bare drive folds nothing,
// so a stray HOME of / or C: rewrites no other path. A one component home such as /root folds too, but only after a separator that starts
// a path, so a relative root/file and /data/root/x stay as written; on POSIX it splits only on / or \/, since /root\* names /root*
func prefixPattern(path string) *regexp2.Regexp {
	parts := components(path)
	if len(parts) == 0 || len(parts) == 1 && driveOnly.MatchString(parts[0]) {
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

// Pattern of the path as a whole word, a separator after it allowed; nil for a path of fewer than two components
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

// The Git Bash spellings /c/Users/me and /C/Users/me of C:\Users\me; none for a path without a drive
func msysSpellings(path string) []string {
	m := driveSpelled.FindStringSubmatch(path)
	if m == nil {
		return nil
	}
	return []string{"/" + strings.ToLower(m[1]) + "/" + m[2], "/" + strings.ToUpper(m[1]) + "/" + m[2]}
}

// Path relative to root when it sits below it, either separator, case folded on Windows; false when it is not below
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

// The paths as written with their Git Bash drive forms, then the same places written through ~, $HOME, ${HOME}, %HOME% and the other
// home variables. A home inside the user's folder is reached as ~/AppData/Local/icebath or $LOCALAPPDATA/icebath in Git Bash, so those
// spellings fold too. ~ is $HOME in Git Bash, so HOME wins over the native reading of the user's folder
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

// Spelling of a home and whether it goes through ~ or a variable
type spelling struct {
	path    string
	spelled bool
}

// The spellings, longest first and each once; spellings of equal length keep their order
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

// Folds of the icebath homes to ~/.icebath: every spelling as the prefix of a path, then every spelling as a word of its own, so moving
// or deleting the home itself (mv /opt/data /tmp/x) meets the home rules too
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

// Folds of the user's home to ~: as the system names it, resolved, as HOME says, and their Git Bash drive forms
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

// Command with the fold applied: each path below the home becomes the replacement and the path with / separators, or the bare home the
// replacement alone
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

// Every match of the pattern replaced, except where a match ends on the last backslash of an odd run with a blank after it: that backslash
// escapes the blank, so the last name goes on past the match. Right after the home, the home's own last name goes on (icebath\ data\ backup
// is a sibling of the home icebath data) and nothing folds; in a name below the home (My\ Documents) the home is a real prefix, so it folds
// and the rest of the word is kept as written. An escaped space inside the home always folds, quoted or not: telling quoted from unquoted
// takes a full shell parse, and a quoted one costs a prompt where a misread unquoted one would lose the guard on the policy file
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

// Replacement of one match of foldMatches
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

// Command with the icebath homes folded to ~/.icebath and the user's home to ~, the forms the rules match. The icebath homes fold first:
// on Windows they sit below the user's folder, and folding that first would eat the prefix they need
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
