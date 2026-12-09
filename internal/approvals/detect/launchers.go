package detect

import "strings"

// One launcher that runs the words after its own as a command, with its short option letters and long option names that take a separate
// value word. Each launcher has its own: one shared table made a bare flag (time -p, exec -a x) take the shell's name as its value, where
// -p is bare for time and command and takes a value for sudo
type launcher struct {
	name  string
	short string
	long  []string
}

// Launchers a pipe may feed through before the shell it runs, in the order their patterns are tried
var launchers = []launcher{
	{"sudo", "ugUCDhpRrtT", []string{"user", "group", "other-user", "close-from", "chdir", "host", "prompt", "role", "type", "command-timeout",
		"chroot"}},
	{"doas", "uC", nil},
	// -S STRING is the command itself, split into words, never a value it takes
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

// Drive and folders a program name may start with, as in /usr/bin/, C:\msys64\usr\bin\ or ./
const pipePathPrefix = `(?>(?:[a-zA-Z]:)?(?:[.\w~-]*+[/\\])*+)`

// Every chain of path-qualified launchers in front of the program a pipe feeds, each followed by blanks
var pipeWrappers = launcherChain(`\s`)

// Pattern of one launcher and the words it takes before the command it runs, each blank between them read as ws. A word is, tried in
// order: a case-sensitive bundle of value-less letters ending in a letter that takes a value, then that value (-iu root; -pl is -p with
// the value l); a long option that takes a value, then the value; any other flag, bare; an assignment; or a duration (timeout 60, timeout
// infinity, nice's number). Each word is atomic and the run possessive, so every token has one parse and the scan stays linear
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

// Pattern of any chain of path-qualified launchers, each followed by blanks read as ws: \s for a pipe's sink, [^\S\n] for a run that
// never crosses a line
func launcherChain(ws string) string {
	names := make([]string, len(launchers))
	for i, l := range launchers {
		names[i] = launcherPattern(l, ws)
	}
	return `(?>` + pipePathPrefix + `(?:` + strings.Join(names, "|") + `)` + ws + `++)*+`
}
