package slash

import (
	"context"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/diagnostics"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Words /heapdump takes
const usage = "[list]"

// Most dumps /heapdump list names
const listed = 10

type commands struct {
	diagnostics *diagnostics.Diagnostics
}

func Register(registry *slash.Slash, di *diagnostics.Diagnostics) {
	registry.Register(commands{diagnostics: di})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "heapdump", Usage: usage, Help: "Write a dump of the memory of icebath, to find what holds it", Run: c.run},
	}
}

// /heapdump writes a dump of the memory of the icebath that runs the session, its heap profile and its memory facts, and says where they
// are; /heapdump list lists the newest dumps of the folder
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
		return slash.Answered("", given.Wrong("/heapdump takes no more words."))
	case verb == "list":
		return c.list(), nil
	case verb != "":
		return slash.Answered("", given.Wrong("/heapdump takes list, or nothing to write a dump."))
	}
	dump, err := c.diagnostics.Dump(diagnostics.Manual)
	if err != nil {
		return "", err
	}
	return "**Memory dump written**\n\n- Heap profile: " + fsx.Tilde(dump.Profile) + "\n- Memory facts: " + fsx.Tilde(dump.Facts) + "\n\n" +
		"Read the profile with go tool pprof, or share both with the person who helps you. They hold the names of the code of icebath " +
		"and its numbers, never what you or the agent wrote.", nil
}

// The newest dumps of the folder, each with its time, what wrote it and its size
func (c commands) list() string {
	dumps := c.diagnostics.Dumps()
	folder := fsx.Tilde(c.diagnostics.Folder())
	if len(dumps) == 0 {
		return "No memory dump is in " + folder + ". /heapdump writes one."
	}
	lines := []string{"**Memory dumps** in " + folder}
	for _, dump := range dumps[:min(len(dumps), listed)] {
		lines = append(lines, "- "+dump.At.Local().Format(time.DateTime)+", "+said(dump.Trigger)+", "+strs.Size(float64(dump.Size))+
			": "+fsx.Tilde(dump.Main()))
	}
	if more := len(dumps) - listed; more > 0 {
		lines = append(lines, "- and "+strs.Count(more, "older dump"))
	}
	return strings.Join(lines, "\n")
}

// What wrote a dump, in words
func said(trigger diagnostics.Trigger) string {
	switch trigger {
	case diagnostics.High:
		return "the memory watch at its high level"
	case diagnostics.Last:
		return "the memory watch as icebath ended for lack of memory"
	}
	return "asked for"
}
