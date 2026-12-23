package slash

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/diagnostics"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Usage strings for /heapdump and /cpuprofile.
const (
	usage        = "[list]"
	profileUsage = "[<duration>]"
)

type commands struct {
	diagnostics *diagnostics.Diagnostics
}

func Register(registry *slash.Slash, di *diagnostics.Diagnostics) {
	registry.Register(commands{diagnostics: di})
}

func (c commands) Commands(*config.Config) []slash.Command {
	// Profiles and memory dumps are written on the server's computer and describe the whole process, every profile included, so neither a
	// chat nor a client elsewhere, such as a phone or a connection held to one profile, can start them or learn where they are: they go to
	// the callers DiagnosticsService serves them to.
	here := []slash.Who{{Callers: slash.Here, Host: true, Because: "writes files on the server's computer about every profile"}}
	return []slash.Command{
		{Name: "heapdump", Usage: usage, Help: "Save a heap profile to diagnose memory use", Run: c.run, Who: here},
		{Name: "cpuprofile", Usage: profileUsage, Help: "Record CPU use for a while and list the busiest functions", Run: c.profile, Who: here},
	}
}

// profile handles /cpuprofile: it records for the given duration (seconds or a duration such as 2m) and lists the busiest functions.
func (c commands) profile(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return "", err
	}
	if slash.Asked(words, 0) || len(words) == 1 && slash.Helping(words[0].Text) {
		return "Usage: /cpuprofile " + profileUsage, nil
	}
	given, err := slash.Parse("cpuprofile", "", profileUsage, slash.Options{}, call.Argument, words)
	if err != nil {
		return slash.Answered("", err)
	}
	var span time.Duration
	switch {
	case len(given.Words) > 1:
		return slash.Answered("", given.Wrong("/cpuprofile accepts one duration."))
	case len(given.Words) == 1:
		word := given.Words[0]
		if seconds, err := strconv.Atoi(word); err == nil && seconds > 0 {
			span = time.Duration(seconds) * time.Second
		} else if span, err = time.ParseDuration(word); err != nil || span <= 0 {
			return slash.Answered("", given.Wrong("Give the duration in seconds or as a duration such as 2m."))
		}
	}
	profiled, err := c.diagnostics.ProfileCPU(ctx, span)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	if profiled.Continuous {
		out.WriteString("**CPU profile so far**\n\nThe CPU profile from settings is recording, so this summarizes it instead of starting a second one.\n\n")
	} else {
		out.WriteString("**CPU profile recorded**\n\n")
	}
	fmt.Fprintf(&out, "- Recorded: %s, %s of CPU time sampled\n- Profile: %s\n- Text summary: %s\n", strs.Rounded(profiled.Recorded),
		profiled.Sampled.Round(time.Millisecond), filepath.Clean(profiled.Path), filepath.Clean(profiled.Text))
	if len(profiled.Busiest) > 0 {
		out.WriteString("\nBusiest functions by cumulative time:\n")
		for _, busy := range profiled.Busiest[:min(len(profiled.Busiest), 10)] {
			fmt.Fprintf(&out, "- %s: %s, %s in itself\n", busy.Name, busy.Cumulative.Round(time.Millisecond), busy.Flat.Round(time.Millisecond))
		}
	}
	out.WriteString("\nOpen the profile with go tool pprof for the full call graph.")
	return out.String(), nil
}

// run handles /heapdump and /heapdump list.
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

// list formats all saved memory dumps sorted newest first.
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

// said returns a short label for a dump trigger.
func said(trigger diagnostics.Trigger) string {
	switch trigger {
	case diagnostics.High:
		return "high memory threshold"
	case diagnostics.Last:
		return "out-of-memory shutdown"
	}
	return "manual"
}
