package detect

import "strings"

// launcher defines an exec-wrapper program and its short/long options that consume a separate value token.
type launcher struct {
	name  string
	short string
	long  []string
}

// Launchers that can appear in a pipeline before the target shell, ordered by match priority.
var launchers = []launcher{
	{"sudo", "ugUCDhpRrtT", []string{"user", "group", "other-user", "close-from", "chdir", "host", "prompt", "role", "type", "command-timeout",
		"chroot"}},
	{"doas", "uC", nil},
	// -S STRING is the executed command itself rather than a skipped option value.
	{"env", "uCa", []string{"unset", "chdir", "argv0"}},
	{"exec", "a", nil},
	{"command", "", nil},
	{"nohup", "", nil},
	{"nice", "n", []string{"adjustment"}},
	{"time", "fo", []string{"format", "output"}},
	{"timeout", "sk", []string{"signal", "kill-after"}},
	{"stdbuf", "ioe", []string{"input", "output", "error"}},
	{"busybox", "", nil},
	{"setsid", "", nil},
	{"ionice", "cnpPu", []string{"class", "classdata", "pid", "pgid", "uid"}},
}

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
