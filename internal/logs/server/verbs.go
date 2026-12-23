package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	logsconfig "github.com/lotekrelay/icebath/v2/internal/logs/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// mainLog is the default log name when none is specified.
const mainLog = "icebath"

// Default and maximum line counts for log reads across callers.
const (
	linesMost    = 5000
	defaultLines = 500
	hereLines    = 100
	chatLines    = 30
)

// Verbs implements /logs commands and shared log read queries.
type Verbs struct {
	config *config.Config
	logs   *logs.Logs
}

// From describes the caller context for a /logs invocation.
type From struct {
	// Config is the active profile's configuration.
	Config *config.Config
	// Here is set for a call from an icebath client program (surface.IsInteractive), which reads logs whatever logging.chats says, with
	// no further masking, and reads the shared logs unless Profiled is set.
	Here bool
	// Profiled confines a caller to the logs inside the profile folder, as a connection held to one profile is (server.Scoped), even
	// from an icebath client: the shared logs hold the records of every profile.
	Profiled bool
	// Limited is set for a caller whose commands are limited, such as a chat app user who is not a command admin, who reads no logs
	// outside an icebath client.
	Limited bool
}

// usage describes the options and arguments of /logs.
const usage = "[list | <log>] [<lines>] [--level <level>] [--component <part>] [--session <id>] [--since <time>] [--search <words>] [--older]"

// guide is the help response returned by /logs help.
const guide = "**/logs** - read icebath and service logs.\n" +
	"\n" +
	"  `/logs`                  Recent icebath log entries\n" +
	"  `/logs list`             Log files, sizes and modification times\n" +
	"  `/logs <log> [<lines>]`   Recent entries from errors, gateway, tool_calls or another log\n" +
	"  `--level <level>`        Minimum level: debug, info, warn or error\n" +
	"  `--component <part>`     Filter by component, such as gateway, telegram or mcp\n" +
	"  `--session <id>`         Filter by session ID or prefix\n" +
	"  `--since <time>`         Entries since 30m, 2h, 1d, 2026-12-01 09:30 or 09:30\n" +
	"  `--search <words>`       Entries containing every search word\n" +
	"  `--older`                Include rotated log files\n" +
	"\n" +
	"In chat apps, only command admins can read logs, limited to this profile. Secrets, email addresses and phone numbers are masked. " +
	"Your icebath client can follow live output."

// Asked stores parsed arguments for a /logs command.
type Asked struct {
	// List requests the log file catalog instead of reading log entries.
	List bool
	// File specifies the target log, defaulting to mainLog when empty.
	File string
	// Count sets the maximum lines to return, defaulting per caller when zero.
	Count int
	// Older includes rotated log files in the query.
	Older bool
	// Filter criteria for log entries.
	Level, Component, Session, Since, Search string
}

// Ask parses the arguments of a /logs command into Asked.
func Ask(line string) (Asked, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return Asked{}, err
	}
	given, err := slash.Parse("logs", "", usage, slash.Options{Flags: "older", Values: "level component session since search lines"}, line,
		words)
	if err != nil {
		return Asked{}, err
	}
	asked := Asked{Older: given.Has("older"), Level: given.Value("level"), Component: given.Value("component"),
		Session: given.Value("session"), Since: given.Value("since"), Search: given.Value("search")}
	if lines := given.Value("lines"); lines != "" {
		n, err := strconv.Atoi(lines)
		if err != nil || n <= 0 {
			return Asked{}, given.Wrong("--lines requires a positive integer count, such as 50.")
		}
		asked.Count = n
	}
	for _, word := range given.Words {
		n, err := strconv.Atoi(word)
		switch {
		case err == nil && n > 0 && asked.Count == 0:
			asked.Count = n
		case strings.EqualFold(word, "list") && asked.File == "" && !asked.List:
			asked.List = true
		case asked.File == "" && !asked.List:
			asked.File = word
		default:
			return Asked{}, given.Wrong("/logs reads one log at a time: unexpected argument " + strs.Typed(word) + ".")
		}
	}
	return asked, nil
}

// filter converts Asked filter fields into a logs.Filter.
func (a Asked) filter() (logs.Filter, error) {
	filter := logs.Filter{Component: strings.TrimSpace(a.Component), Session: strings.TrimSpace(a.Session), Search: a.Search}
	if strings.TrimSpace(a.Level) != "" {
		level, ok := logs.Weight(a.Level)
		if !ok {
			return logs.Filter{}, fmt.Errorf("%s is not a valid log level. Use debug, info, warn, or error.", strconv.Quote(a.Level))
		}
		filter.Level = level
	}
	if strings.TrimSpace(a.Since) != "" {
		since, err := logs.Since(a.Since, time.Now())
		if err != nil {
			return logs.Filter{}, err
		}
		filter.Since = since
	}
	return filter, nil
}

// reading is what a read of a log found: the log, the query as it applied, and what logs.Tail read.
type reading struct {
	file  logs.Log
	asked Asked
	logs.Reading
	// parts are the components of the records that match the query but its component, filled when the component asked for matched none
	parts []string
}

// read queries records from the target log. Unless shared is set, which only an icebath client that reaches every profile has, it reads
// only the files inside the profile folder.
func (v *Verbs) read(ctx context.Context, cfg *config.Config, asked Asked, shared bool, count int) (reading, error) {
	name := cmp.Or(strings.TrimSpace(asked.File), mainLog)
	file, found := v.logs.Find(cfg, name)
	if !found {
		return reading{}, connect.NewError(connect.CodeNotFound, fmt.Sprintf("Log %s not found. Run /logs list to see logs for profile %s.",
			strs.Typed(name), cfg.Profile()))
	}
	if !shared {
		if file, found = logs.Inside(cfg, file); !found {
			return reading{}, connect.NewError(connect.CodePermissionDenied, fmt.Sprintf("%s is outside the profile folder and holds the "+
				"records of every profile, so only an icebath client connected for every profile can read it.", file.Title))
		}
	}
	filter, err := asked.filter()
	if err != nil {
		return reading{}, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	asked.File = file.Name
	if asked.Count <= 0 {
		asked.Count = count
	}
	asked.Count = min(asked.Count, linesMost)
	read, err := logs.Tail(ctx, file.Paths, cfg.GetInt(logsconfig.Backups), asked.Older, filter, asked.Count)
	switch {
	case ctx.Err() != nil:
		return reading{}, ctx.Err()
	case err != nil:
		return reading{}, connect.NewError(connect.CodeInternal, file.Title+" could not be read. "+strs.Full(err.Error()))
	}
	return reading{file: file, asked: asked, Reading: read}, nil
}

// Run executes a /logs command and returns formatted output, enforcing admin access and secret redaction for a caller that is not one
// of icebath's own clients.
func (v *Verbs) Run(ctx context.Context, from From, line string) (string, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return "", err
	}
	if len(words) > 0 && slash.Helping(words[0].Text) || slash.Asked(words, 0) {
		return guide, nil
	}
	cfg := from.Config
	if !from.Here {
		if cfg.GetString(logsconfig.Chats) == logsconfig.Nobody {
			return "", errors.New("Logs can only be read from an icebath client. Set /settings " + logsconfig.Chats + " to Command admins " +
				"to let command admins read them here.")
		}
		if from.Limited {
			return "", errors.New("Only command admins can read logs here.")
		}
	}
	asked, err := Ask(line)
	if err != nil {
		return "", err
	}
	// Only an icebath client that reaches every profile reads the shared logs beside the profile's own.
	shared := from.Here && !from.Profiled
	if asked.List {
		return v.list(cfg, shared), nil
	}
	count := hereLines
	if !from.Here {
		count = chatLines
	}
	read, err := v.read(ctx, cfg, asked, shared, count)
	if failure, ok := errors.AsType[*connect.Error](err); ok {
		return "", errors.New(failure.Message())
	}
	if err != nil {
		return "", err
	}
	if len(read.Records) == 0 && strings.TrimSpace(asked.Component) != "" {
		// Component names come from source folders, so name the ones whose records match the rest of the query.
		wide := asked
		wide.Component = ""
		if all, err := v.read(ctx, cfg, wide, shared, count); err == nil {
			read.parts = all.Components
		}
	}
	return v.shown(cfg, from.Here, read), nil
}

// shown formats log read results as markdown, masking secrets and personal identifiers for a caller that is not an icebath client.
func (v *Verbs) shown(cfg *config.Config, here bool, read reading) string {
	head := "**" + read.file.Title + "**, " + described(read)
	if len(read.Records) == 0 {
		if read.file.Written.IsZero() || (read.file.Size == 0 && read.file.Older == 0) {
			return head + "\n\nLog is empty."
		}
		if read.file.Size == 0 && !read.asked.Older && read.file.Older > 0 {
			return head + "\n\nCurrent log file is empty. Pass --older to include rotated files."
		}
		if len(read.parts) > 0 {
			return head + "\n\nNo records from component " + strs.Typed(strings.TrimSpace(read.asked.Component)) +
				". Components with matching records: " + strings.Join(read.parts, ", ") + "."
		}
		return head + "\n\nNo matching records."
	}
	lines := make([]string, len(read.Records))
	for i, record := range read.Records {
		lines[i] = record.Line()
	}
	if here {
		return head + "\n```\n" + strings.Join(lines, "\n") + "\n```"
	}
	return head + "\n```\n" + redact.Shared(strings.Join(lines, "\n"), v.logs.Known(cfg)...) + "\n```"
}

// described summarizes the active query filters and record count for the response header.
func described(read reading) string {
	said := "last " + strs.Count(len(read.Records), "record")
	if read.asked.Older {
		said += " including rotated files"
	}
	if level := read.asked.Level; level != "" {
		if weight, ok := logs.Weight(level); ok {
			said += ", " + weight + " and up"
		}
	}
	if part := strings.TrimSpace(read.asked.Component); part != "" {
		said += ", component " + part
	}
	if session := strings.TrimSpace(read.asked.Session); session != "" {
		said += ", session " + session
	}
	if since := strings.TrimSpace(read.asked.Since); since != "" {
		said += ", since " + since
	}
	if search := strings.TrimSpace(read.asked.Search); search != "" {
		said += ", matching " + strconv.Quote(search)
	}
	return said
}

// list formats the profile's available logs with sizes and modification times, the shared logs only when shared is set.
func (v *Verbs) list(cfg *config.Config, shared bool) string {
	var out strings.Builder
	out.WriteString("**" + cfg.Profile() + " logs**\n\n")
	for _, file := range v.logs.Catalog(cfg) {
		if !shared {
			var inside bool
			if file, inside = logs.Inside(cfg, file); !inside {
				continue
			}
		}
		line := "- `" + file.Name + "`"
		if !strings.EqualFold(file.Title, file.Name) {
			line += " " + file.Title
		}
		if file.Written.IsZero() {
			line += ": empty"
		} else {
			line += ": " + strs.Size(float64(file.Size)) + ", written " + file.Written.Local().Format("2006-01-02 15:04")
		}
		if file.Older > 0 {
			line += ", " + strs.Count(file.Older, "older file")
		}
		out.WriteString(line + "\n")
	}
	out.WriteString("\nUse /logs <log> to read a log, for example: /logs errors 50 --since 1h.")
	return out.String()
}
