package slash

import (
	"context"
	"errors"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/shellpath"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What /path takes
const usage = "[setup]"

type commands struct {
	shells *shellpath.ShellPath
}

func Register(registry *slash.Slash, sh *shellpath.ShellPath) {
	registry.Register(commands{shells: sh})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "path", Usage: usage, Help: "See how your shells find icebath, and set them up", Run: c.run}}
}

// How the shells of the computer the server runs on find icebath, the commands of the profiles and the completions, as text; with setup,
// what setting them up did. A window opens the Shell commands screen for /path instead, so this answers the sessions and chats of the
// agent. Setting up changes the startup files of the person's shells, so a person a chat limits to some of its commands is refused it
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return slash.Answered("", slash.Wrong("path", usage, strs.Sentence(err.Error())))
	}
	given, err := slash.Parse("path", "", usage, slash.Options{}, call.Argument, words)
	if err != nil {
		return slash.Answered("", err)
	}
	setup := false
	for _, word := range given.Words {
		switch {
		case slash.Helping(word):
			return help(), nil
		case word == "setup":
			setup = true
		default:
			return slash.Answered("", given.Wrong(word+" is nothing /path does."))
		}
	}
	if !setup {
		return said(c.shells.Report(ctx)), nil
	}
	if call.Commands != nil {
		return "", errors.New("Setting up the shells changes the files of whoever owns this computer, so this chat does not offer it. Run " +
			"/path setup in a window of icebath on this computer.")
	}
	lines, running, err := c.shells.SetUp(ctx)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("Set up the shells of this computer:\n")
	for _, line := range lines {
		b.WriteString("- " + line.Text + "\n")
	}
	if running != "" {
		b.WriteString("\n" + running)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// What /path takes and does
func help() string {
	return "/path " + usage + "\n" +
		"Says how the shells of this computer find icebath, the commands of your profiles and the completions.\n" +
		"  setup: puts right what it finds wrong: the command icebath, the lines of your shells' startup files or the user PATH of " +
		"Windows, the completions"
}

// The report as text, by its parts, with what to do about each thing that is wrong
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
	if report.Repairable() {
		b.WriteString("\n/path setup puts right what is marked ! or x and can be set up.")
	}
	if report.Running != "" {
		b.WriteString("\nThis shell: " + report.Running)
	}
	return strings.TrimRight(b.String(), "\n")
}
