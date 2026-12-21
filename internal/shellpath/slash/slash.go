package slash

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/shellpath"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct {
	shells *shellpath.ShellPath
}

func Register(registry *slash.Slash, sh *shellpath.ShellPath) {
	registry.Register(commands{shells: sh})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "path", UiAction: slash.OpenView("path"), Help: "See how your shells find icebath", Run: c.run}}
}

// run handles /path in non-terminal sessions, reporting PATH status without modifying files.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return slash.Answered("", slash.Wrong("path", "", strs.Sentence(err.Error())))
	}
	given, err := slash.Parse("path", "", "", slash.Options{}, call.Argument, words)
	if err != nil {
		return slash.Answered("", err)
	}
	switch {
	case len(given.Words) == 0:
		return said(c.shells.Report(ctx)), nil
	case slash.Helping(given.Words[0]):
		return help(), nil
	}
	return slash.Answered("", given.Wrong("Unknown /path subcommand: "+given.Words[0]+"."))
}

// help returns the usage summary for /path.
func help() string {
	return "/path\nShows how shells on this machine find icebath, profile commands, and completions."
}

// said formats the shell PATH report as plain text with remediation hints.
func said(report shellpath.Report) string {
	var b strings.Builder
	b.WriteString("Shell PATH status:\n")
	group := ""
	for _, it := range report.Items {
		if it.Group != group {
			group = it.Group
			b.WriteString("\n" + strs.Capital(group) + ":\n")
		}
		mark := map[shellpath.State]string{shellpath.Good: "ok", shellpath.Warn: "!", shellpath.Bad: "x", shellpath.Note: "-"}[it.State]
		b.WriteString(mark + " " + it.Title + ": " + it.Value + "\n")
		if it.Detail != "" && it.State != shellpath.Good {
			b.WriteString("  " + it.Detail + "\n")
		}
		if it.Fix != "" {
			b.WriteString("  " + it.Fix + "\n")
		}
	}
	if report.Settling != "" {
		b.WriteString("\n" + report.Settling + " in progress.\n")
	}
	if files := report.Files(); len(files) > 0 {
		named := make([]string, len(files))
		for i, file := range files {
			named[i] = filepath.Clean(file)
		}
		b.WriteString("\nOpen /path in an icebath terminal on this machine to write " + strs.And(named) + ".")
	}
	if report.Running != "" {
		b.WriteString("\nThis shell: " + report.Running)
	}
	return strings.TrimRight(b.String(), "\n")
}
