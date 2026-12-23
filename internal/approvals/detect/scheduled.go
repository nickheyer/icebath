package detect

import (
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
)

// Programs that run a command later rather than now hand it over as text: at and batch read a job's commands on standard input, crontab
// reads a table there, schtasks takes the command line of a task's action in /TR, and New-ScheduledTaskAction takes a program and its
// arguments. Each is read as the command it schedules, so a job that runs the icebath program is a start of an icebath server whatever
// it is named and wherever its files lie.

// scheduledPayloads yields the commands the scheduler at ws hands over as text: the program at or batch reads on standard input, the
// commands of the table crontab reads there, the command line schtasks /TR gives a task, and the program and arguments of
// New-ScheduledTaskAction. Standard input the reader cannot see marks the scan incomplete.
func scheduledPayloads(l shell.Lexer, command string, ws shell.Span, name string, args []string, payload func(string) bool) bool {
	switch name {
	case "at", "batch":
		if _, stdin := atInput(args); stdin {
			return stdinProgram(l, command, ws, "", payload)
		}
	case "crontab":
		if crontabTable(args) == "-" {
			return stdinProgram(l, command, ws, "", func(table string) bool { return payload(cronRuns(table)) })
		}
	case "schtasks":
		if line := taskCommand(args); line != "" {
			return payload(windowsCommand(line))
		}
	case "new-scheduledtaskaction":
		if line := taskAction(args); line != "" {
			return payload(line)
		}
	}
	return true
}

// taskCommand returns the command line a schtasks command gives the action of the task it creates or changes (/TR), or "".
func taskCommand(args []string) string {
	for i, arg := range args {
		if (strings.EqualFold(arg, "/tr") || strings.EqualFold(arg, "-tr")) && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// Parameters of New-ScheduledTaskAction, in their positional order first.
var actionParameters = []string{"execute", "argument", "workingdirectory", "id", "cimsession", "throttlelimit", "asjob"}

// taskAction returns the command a New-ScheduledTaskAction call makes the action of a task run: its program (-Execute, or the first
// positional word) and its arguments (-Argument, or the second), the Windows way of writing paths turned into forward slashes. A
// parameter may be shortened to any prefix no other parameter shares, and may carry its value after a colon.
func taskAction(args []string) string {
	values := map[string]string{}
	positional := 0
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if len(arg) < 2 || arg[0] != '-' {
			if positional < 3 {
				values[actionParameters[positional]] = arg
				positional++
			}
			continue
		}
		name, inline, attached := strings.Cut(arg[1:], ":")
		name = strings.ToLower(name)
		var matched []string
		for _, parameter := range actionParameters {
			if strings.HasPrefix(parameter, name) {
				matched = append(matched, parameter)
			}
		}
		if slices.Contains(matched, name) {
			matched = []string{name}
		}
		if len(matched) != 1 || matched[0] == "asjob" {
			continue
		}
		switch {
		case attached:
			values[matched[0]] = inline
		case i+1 < len(args):
			i++
			values[matched[0]] = args[i]
		}
	}
	program := values["execute"]
	if program == "" {
		return ""
	}
	line := shell.Join(windowsCommand(program))
	if argument := values["argument"]; argument != "" {
		line += " " + windowsCommand(argument)
	}
	return line
}

// fed is a file a command reads the program or the table it runs from on standard input, and what the walk reads it as.
type fed struct {
	path string
	as   reading
}

// fedFiles returns the files the commands of command read the program or the table they run from on standard input: a shell's script
// (sh < job.sh), an at or batch job (at now < job.sh), a crontab (crontab < table).
func fedFiles(command string, carried *shell.Carried) []fed {
	var out []fed
	l := shell.NewIn(command, carried)
	_ = l.Run(func() {
		for ws := range l.CommandWords(command) {
			words, ok := l.SpanWords(command, ws)
			if !ok {
				continue
			}
			tokens := shell.Values(words)
			if len(tokens) == 0 {
				continue
			}
			name := strings.TrimSuffix(pythonLowerName(shell.Base(l.Deobfuscate(ws.Word))), ".exe")
			args := tokens[1:]
			as := asScript
			switch {
			case name == "crontab":
				if crontabTable(args) != "-" {
					continue
				}
				as = asTable
			case name == "at" || name == "batch":
				if _, stdin := atInput(args); !stdin {
					continue
				}
			default:
				if _, isShell := shell.ShellName(name); !isShell ||
					!slices.ContainsFunc(l.Calls(name, args), func(call shell.Call) bool { return call.ReadsStdin(args) }) {
					continue
				}
			}
			// The null device holds no program.
			if in := l.Input(command, ws.Command); in.File != "" && in.File != "/dev/null" && !strings.EqualFold(in.File, "nul") {
				out = append(out, fed{path: in.File, as: as})
			}
		}
	})
	return out
}
