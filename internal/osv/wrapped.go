package osv

import (
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
)

// Maximum nesting depth of wrappers and shells scanned for package runners.
const wrapDepth = 8

// Targets returns every package a command would fetch through a package runner, including nested wrappers
// (such as env, sudo, timeout, or another runner), cmd /c, PowerShell, and shell command strings.
func Targets(command string, args []string) []Named {
	var out []Named
	targets(command, args, wrapDepth, &out, map[string]bool{})
	return out
}

// targets appends packages from one command to out, descending through at most depth wrappers and shells.
// seen tracks visited command slices so ambiguous wrapper options do not rescan identical commands.
func targets(command string, args []string, depth int, out *[]Named, seen map[string]bool) {
	key := command + "\x00" + strings.Join(args, "\x00")
	if seen[key] {
		return
	}
	seen[key] = true
	if ecosystem := Ecosystem(command); ecosystem != "" {
		for _, token := range Packages(command, args) {
			if found := (Named{Launcher: command, Ecosystem: ecosystem, Token: token}); !slices.Contains(*out, found) {
				*out = append(*out, found)
			}
		}
	}
	// Continue descending through runners too, since one runner may invoke another (e.g. "uv run npx name").
	if depth == 0 {
		return
	}
	if shell.CmdName(command) {
		for _, line := range shell.CmdRuns(args) {
			codeTargets(line, depth-1, out, seen)
		}
		return
	}
	if _, ok := shell.PowerShellName(command); ok {
		scripts, _ := shell.PowerShellCode(command, args)
		for _, script := range scripts {
			codeTargets(script, depth-1, out, seen)
		}
		return
	}
	for _, call := range shell.Calls(command, args) {
		if call.Has {
			codeTargets(call.Code, depth-1, out, seen)
		}
	}
	for _, run := range shell.Runs(command, args) {
		switch {
		case run.Shell:
			codeTargets(run.Code, depth-1, out, seen)
		case run.At >= 0 && run.At < run.End && run.End <= len(args):
			targets(args[run.At], args[run.At+1:run.End], depth-1, out, seen)
		}
	}
}

// shellControl reports whether word is a leading shell control keyword or group token that can precede a command.
func shellControl(word string) bool {
	switch word {
	case "if", "then", "elif", "else", "do", "while", "until", "!", "{":
		return true
	}
	return false
}

// codeTargets appends packages from every simple command in a shell snippet, skipping leading control keywords and variable assignments.
func codeTargets(code string, depth int, out *[]Named, seen map[string]bool) {
	for _, line := range strings.Split(shell.JoinContinuations(code), "\n") {
		words, err := shell.SplitCommands(line, true)
		if err != nil {
			words = strings.Fields(line)
		}
		var simple []string
		flush := func() {
			for len(simple) > 0 && (shellControl(simple[0]) || shell.Assignment(simple[0])) {
				simple = simple[1:]
			}
			if len(simple) > 0 {
				targets(simple[0], simple[1:], depth, out, seen)
			}
			simple = nil
		}
		for _, word := range words {
			if word != "" && strings.Trim(word, ";&|()") == "" {
				flush()
				continue
			}
			simple = append(simple, word)
		}
		flush()
	}
}
