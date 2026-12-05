package slash

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/diagnostics"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Words /heapdump takes
const usage = "[list]"

type commands struct {
	diagnostics *diagnostics.Diagnostics
}

func Register(registry *slash.Slash, di *diagnostics.Diagnostics) {
	registry.Register(commands{diagnostics: di})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "heapdump", Usage: usage, Help: "Save a heap profile to diagnose memory use", Run: c.run},
	}
}

// run answers /heapdump, which writes a memory dump for the icebath that runs the session, its heap profile and its memory facts, and says
// where they are. /heapdump list lists every dump in the folder.
func (c commands) run(_ context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return "", err
	}
	if slash.Asked(words, 0) || len(words) == 1 && slash.Helping(words[0].Text) {
		return "Usage: /heapdump " + usage, nil
	}
	given, err := slash.Parse("heapdump", "", usage, slash.Options{}, call.Argument, words)
	if err != nil {
		return slash.Answered("", err)
	}
	switch verb := strings.ToLower(strs.First(given.Words)); {
	case len(given.Words) > 1:
		return slash.Answered("", given.Wrong("/heapdump does not accept arguments."))
	case verb == "list":
		return c.list(), nil
	case verb != "":
		return slash.Answered("", given.Wrong("Use /heapdump to save a dump or /heapdump list to list saved dumps."))
	}
	dump, err := c.diagnostics.Dump(diagnostics.Manual)
	if err != nil {
		return "", err
	}
	return "**Memory dump written**\n\n- Heap profile: " + filepath.Clean(dump.Profile) + "\n- Memory facts: " + filepath.Clean(dump.Facts) + "\n" +
		"\n" +
		"Open the profile with go tool pprof, or share both files with support. They contain code symbols and memory statistics, without your messages or agent responses.", nil
}

// list returns every dump in the folder, newest first, each with its time, what wrote it and its size.
func (c commands) list() string {
	dumps := c.diagnostics.Dumps()
	folder := filepath.Clean(c.diagnostics.Folder())
	if len(dumps) == 0 {
		return "No memory dumps in " + folder + ". Use /heapdump to save one."
	}
	lines := []string{"**Memory dumps** in " + folder}
	for _, dump := range dumps {
		lines = append(lines, "- "+dump.At.Local().Format(time.DateTime)+", "+said(dump.Trigger)+", "+strs.Size(float64(dump.Size))+
			": "+filepath.Clean(dump.Main()))
	}
	return strings.Join(lines, "\n")
}

// What wrote a dump, in words
func said(trigger diagnostics.Trigger) string {
	switch trigger {
	case diagnostics.High:
		return "high memory threshold"
	case diagnostics.Last:
		return "out-of-memory shutdown"
	}
	return "manual"
}
