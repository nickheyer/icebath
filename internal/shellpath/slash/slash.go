package slash

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/shellpath"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const usage = "[setup [--yes]]"

// unchanged answers /path setup when no report item is repairable.
const unchanged = "The shell path needs no change."

// marks are the signs the report text shows before each item.
var marks = map[shellpath.State]string{shellpath.Good: "ok", shellpath.Warn: "!", shellpath.Bad: "x", shellpath.Note: "-"}

type commands struct {
	shells *shellpath.ShellPath
}

// Register adds /path, which reports and sets up how shells on the server's computer find icebath, to registry.
func Register(registry *slash.Slash, sh *shellpath.ShellPath) {
	registry.Register(commands{shells: sh})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "path", Usage: usage, Help: "See and set up how shells on the server's computer find icebath",
		Run: c.run, Sessionless: true, ReadOnly: true,
		// The startup files belong to every profile: a connection held to one profile is refused as ShellPathService refuses it, and a
		// chat or an automated run never writes them.
		Who: []slash.Who{{Verbs: []string{"setup"}, Callers: slash.Clients, Host: true,
			Because: "writes shell startup files on the server's computer"}}}}
}

// run handles /path: the report without words, the files that setting up writes after setup, and the repair after setup --yes.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return slash.Answered("", slash.Wrong("path", usage, strs.Sentence(err.Error())))
	}
	if slash.Asked(words, 0) {
		return help(), nil
	}
	verb := ""
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
	}
	takes := slash.Options{}
	if verb == "setup" {
		takes.Flags = "yes"
	}
	given, err := slash.Parse("path", verb, usage, takes, call.Argument, words)
	if err != nil {
		return slash.Answered("", err)
	}
	local := call.Commands == nil && surface.IsLocal(call.Platform)
	switch {
	case len(given.Words) == 0:
		return said(c.shells.Report(ctx), local), nil
	case slash.Helping(verb):
		return help(), nil
	case verb != "setup":
		return slash.Answered("", given.Wrong("/path takes setup or nothing, not "+given.Words[0]+"."))
	case len(given.Words) > 1:
		return slash.Answered("", given.Wrong("/path setup takes --yes and nothing else."))
	}
	files := c.shells.Report(ctx).Files()
	if len(files) == 0 {
		return unchanged, nil
	}
	if !given.Has("yes") {
		var b strings.Builder
		b.WriteString("Setting up the shell path writes these files:\n")
		for _, file := range files {
			b.WriteString("  " + filepath.Clean(file) + "\n")
		}
		b.WriteString("Run /path setup --yes to write them.")
		return b.String(), nil
	}
	lines, running, err := c.shells.SetUp(ctx, files)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, line := range lines {
		b.WriteString(marks[line.State] + " " + line.Text + "\n")
	}
	if running != "" {
		b.WriteString("\nFor a shell already open on the server's computer: " + strs.Lower(running) + "\n")
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// help returns the /path usage text.
func help() string {
	return "/path " + usage + "\n" +
		"Shows how shells on the computer that runs the icebath server find the icebath program and your profile launchers. setup " +
		"lists the files that setting up the shell path writes, and setup --yes writes them: it links icebath into its bin folder, puts " +
		"the icebath and launcher folders in your shells' PATH, and removes stale PATH entries and deleted profiles' launchers."
}

// said returns the report as text. local says the caller can set the shell path up itself.
func said(report shellpath.Report, local bool) string {
	var b strings.Builder
	b.WriteString("How shells on the server's computer find icebath:\n")
	group := ""
	for _, it := range report.Items {
		if it.Group != group {
			group = it.Group
			b.WriteString("\n" + strs.Capital(group) + ":\n")
		}
		b.WriteString(marks[it.State] + " " + it.Title + ": " + it.Value + "\n")
		if it.Detail != "" && it.State != shellpath.Good {
			b.WriteString("  " + it.Detail + "\n")
		}
		if it.Fix != "" {
			b.WriteString("  " + it.Fix + "\n")
		}
	}
	if report.Settling != "" {
		b.WriteString("\nRunning once after install: " + strs.Lower(report.Settling) + ".\n")
	}
	if files := report.Files(); len(files) > 0 {
		named := make([]string, len(files))
		for i, file := range files {
			named[i] = filepath.Clean(file)
		}
		if local {
			b.WriteString("\nRun /path setup --yes to write " + strs.And(named) + ".\n")
		} else {
			b.WriteString("\nSend /path setup --yes from an icebath client to write " + strs.And(named) + ".\n")
		}
	}
	if report.Running != "" {
		b.WriteString("\nFor a shell already open on the server's computer: " + strs.Lower(report.Running) + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}
