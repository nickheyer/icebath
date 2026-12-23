package detect

import (
	"regexp"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
)

// launcher defines an exec-wrapper program and its short/long options that consume a separate value token.
type launcher struct {
	name  string
	short string
	long  []string
}

// Launchers that can precede a target shell in a pipeline, longest name first: every wrapper in the shell table that runs its next word
// directly after options, plus timeout (matched with its duration by launcherPattern). Option values come from the wrapper table, except
// env -S and its long form where the argument string is the executed command itself.
var launchers = func() []launcher {
	var out []launcher
	for _, name := range append(shell.Prefixes(), "timeout") {
		short, long := shell.ValuedOptions(name)
		if base, _ := shell.WrapperName(name); base == "env" {
			short = strings.ReplaceAll(short, "S", "")
			long = slices.DeleteFunc(long, func(option string) bool { return option == "split-string" })
		}
		for i, option := range long {
			long[i] = regexp.QuoteMeta(option)
		}
		out = append(out, launcher{regexp.QuoteMeta(name), regexp.QuoteMeta(short), long})
	}
	return out
}()

// Optional drive letter and directory prefix before a program name (e.g., /usr/bin/, C:\msys64\usr\bin\, ./).
const pipePathPrefix = `(?>(?:[a-zA-Z]:)?(?:[.\w~-]*+[/\\])*+)`

// Matches any chain of path-qualified launchers followed by whitespace before a pipeline target.
var pipeWrappers = launcherChain(`\s`)

// launcherPattern builds a possessive linear-time regex for one launcher and its options/assignments/durations.
func launcherPattern(l launcher, ws string) string {
	var args []string
	if l.short != "" {
		args = append(args, `(?-i:-[^\W`+l.short+`\d-]*+[`+l.short+`])`+ws+`++[^\s|;&<>]++`)
	}
	if len(l.long) > 0 {
		args = append(args, `--(?:`+strings.Join(l.long, "|")+`)`+ws+`++[^\s|;&<>]++`)
	}
	args = append(args, `-[^\s|;&<>]++`, `\w++=[^\s|;&<>]*+`, `(?:infinity|\d++(?:\.\d++)?(?:e\d++)?|\.\d++)[smhd]?(?=\s)`)
	return l.name + `(?:` + ws + `++(?>` + strings.Join(args, "|") + `))*+`
}

// launcherChain builds a possessive regex matching zero or more path-qualified launchers separated by ws.
func launcherChain(ws string) string {
	names := make([]string, len(launchers))
	for i, l := range launchers {
		names[i] = launcherPattern(l, ws)
	}
	return `(?>` + pipePathPrefix + `(?:` + strings.Join(names, "|") + `)` + ws + `++)*+`
}
