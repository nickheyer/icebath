package slash

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/shellpath"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct {
	shells *shellpath.ShellPath
}

func Register(registry *slash.Slash, sh *shellpath.ShellPath) {
	registry.Register(commands{shells: sh})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "path", Help: "See how your shells find icebath", Run: c.run}}
}

// run answers /path for the sessions run without a terminal and the chat apps. It reports and changes nothing.
// Only the /path page of a terminal sets the shells up, after it names each file.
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
	return slash.Answered("", given.Wrong(given.Words[0]+" is nothing /path does."))
}

// help returns what /path does.
func help() string {
	return "/path\nSays how the shells of this computer find icebath, the commands of your profiles and the completions."
}

// said returns the report as text, by its parts, with what to do about each thing that is wrong.
func said(report shellpath.Report) string {
	var b strings.Builder
	b.WriteString("How the shells of this computer find icebath:\n")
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
		b.WriteString("\n" + report.Settling + " now.\n")
	}
	if files := report.Files(); len(files) > 0 {
		named := make([]string, len(files))
		for i, file := range files {
			named[i] = fsx.Tilde(file)
		}
		b.WriteString("\nThe /path page of a terminal of icebath on this computer writes " + strs.And(named) + ".")
	}
	if report.Running != "" {
		b.WriteString("\nThis shell: " + report.Running)
	}
	return strings.TrimRight(b.String(), "\n")
}
