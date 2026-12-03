package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/logs"
	logsconfig "github.com/nickheyer/icebath/v2/internal/logs/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Name of the log of every record, which a read naming none reads
const mainLog = "icebath"

// Records a read gives at most, and as many as each place shows when none are asked for: a read of the service, the terminal app, any other place
const (
	linesMost    = 5000
	defaultLines = 500
	hereLines    = 100
	chatLines    = 30
)

// Longest answer one message of a chat app takes
const chatLimit = 3500

// The words of /logs as the sessions and the chat apps run them, answered in text a person reads
type Verbs struct {
	config *config.Config
	logs   *logs.Logs
}

// Who runs words of /logs
type From struct {
	// Settings of the session the words were typed in, of its profile
	Config *config.Config
	// Typed in the terminal app, on the computer icebath runs on, where every log of the profile and of the icebath folder is read
	Here bool
	// A person a chat app limits to some of its commands
	Limited bool
}

// What /logs takes
const usage = "[list | <log>] [<lines>] [--level <level>] [--component <part>] [--session <id>] [--since <time>] [--search <words>] [--older]"

// The words of /logs a person uses, each with what it does
const guide = "**/logs** — read the logs of icebath and of what it runs.\n" +
	"\n" +
	"  `/logs`                  The last records of the log of icebath\n" +
	"  `/logs list`             The logs, each with its size and when it was written\n" +
	"  `/logs <log> [<lines>]`  The last records of one log, such as errors, gateway or tool_calls\n" +
	"  `--level <level>`        Records from debug, info, warn or error up\n" +
	"  `--component <part>`     Records of one part, such as gateway, telegram or mcp\n" +
	"  `--session <id>`         Records of one session, by its id or the start of it\n" +
	"  `--since <time>`         Records from a time on: 30m, 2h, 1d, 2026-12-01 09:30 or 09:30\n" +
	"  `--search <words>`       Records that hold every word\n" +
	"  `--older`                The files the log turned over to as well\n" +
	"\n" +
	"Away from the terminal app the command admins read the logs of this profile alone, every secret, email address and phone number masked. The Logs " +
	"screen of the terminal app follows a log as it grows."

// What words of /logs ask for
type Asked struct {
	// The list of the logs rather than the records of one
	List bool
	// Log named, the log of icebath when empty
	File string
	// Records asked for, the place's own count when zero
	Count int
	// The files the log turned over to are read too
	Older bool
	// Filter as the words give it: a level, a part, a session, a time and words
	Level, Component, Session, Since, Search string
}

// Reads the words of /logs; a usage error a person reads for words it does not take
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
			return Asked{}, given.Wrong("--lines takes a count of records, such as 50.")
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
			return Asked{}, given.Wrong("/logs reads one log at a time, so " + strs.Typed(word) + " is a word too many.")
		}
	}
	return asked, nil
}

// The filter the words ask for; an error a person reads for a level or a time they say wrong
func (a Asked) filter() (logs.Filter, error) {
	filter := logs.Filter{Component: strings.TrimSpace(a.Component), Session: strings.TrimSpace(a.Session), Search: a.Search}
	if strings.TrimSpace(a.Level) != "" {
		level, ok := logs.Weight(a.Level)
		if !ok {
			return logs.Filter{}, fmt.Errorf("%s is no level. Give debug, info, warn or error.", strconv.Quote(a.Level))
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

// What a read found: the log, the words as they came to, its records, whether more pass before them, and where following it goes on from
// in each of its files
type reading struct {
	file    logs.Log
	asked   Asked
	records []logs.Record
	cut     bool
	ends    []int64
}

// Reads the records the words ask for of a log of the profile of the settings: here, on the computer icebath runs on, every log; from
// elsewhere only the files inside the folder of the profile. Count is the place's own for words that ask for none
func (v *Verbs) read(cfg *config.Config, asked Asked, here bool, count int) (reading, error) {
	name := cmp.Or(strings.TrimSpace(asked.File), mainLog)
	file, found := v.logs.Find(cfg, name)
	if !found {
		return reading{}, connect.NewError(connect.CodeNotFound, fmt.Sprintf("There is no log named %s. /logs list names the logs of the "+
			"profile %s.", strs.Typed(name), cfg.Profile()))
	}
	if !here {
		if file, found = logs.Inside(cfg, file); !found {
			return reading{}, connect.NewError(connect.CodePermissionDenied, fmt.Sprintf("%s is kept outside the folder of the profile, so it "+
				"is read in the terminal app of the computer icebath runs on.", file.Title))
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
	ends := logs.Ends(file.Paths)
	paths, limits := file.Paths, ends
	if asked.Older {
		paths = file.Every(cfg.GetInt(logsconfig.Backups))
		limits = make([]int64, len(paths))
		for i, at := range paths {
			limits[i] = -1
			if j := slices.Index(file.Paths, at); j >= 0 {
				limits[i] = ends[j]
			}
		}
	}
	records, cut := logs.Tail(paths, limits, filter, asked.Count)
	return reading{file: file, asked: asked, records: records, cut: cut, ends: ends}, nil
}

// Runs the words of /logs; what they answered, or an error the person reads. Read from elsewhere than the terminal app, the logs are read
// only as the settings let them be and by a person who may run every command there, only those inside the folder of the profile, and
// with every secret, email address and phone number masked
func (v *Verbs) Run(_ context.Context, from From, line string) (string, error) {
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
			return "", errors.New("The logs are read in the terminal app of the computer icebath runs on. Read from other places under Logs in " +
				"/settings lets the command admins read them here.")
		}
		if from.Limited {
			return "", errors.New("Only the command admins may read the logs here.")
		}
	}
	asked, err := Ask(line)
	if err != nil {
		return "", err
	}
	if asked.List {
		return v.list(cfg, from.Here), nil
	}
	count := hereLines
	if !from.Here {
		count = chatLines
	}
	read, err := v.read(cfg, asked, from.Here, count)
	if failure, ok := errors.AsType[*connect.Error](err); ok {
		return "", errors.New(failure.Message())
	}
	if err != nil {
		return "", err
	}
	return v.shown(cfg, from.Here, read), nil
}

// The records of a read as a reply: what was read, then each record as a line, those one message of a chat app can't hold left out from the oldest on
func (v *Verbs) shown(cfg *config.Config, here bool, read reading) string {
	head := "**" + read.file.Title + "**, " + described(read)
	if len(read.records) == 0 {
		if read.file.Written.IsZero() {
			return head + "\n\nNothing is written in it yet."
		}
		return head + "\n\nNo record of it passes."
	}
	lines := make([]string, len(read.records))
	for i, record := range read.records {
		lines[i] = record.Line()
	}
	if here {
		return head + "\n```\n" + strings.Join(lines, "\n") + "\n```"
	}
	body := redact.Shared(strings.Join(lines, "\n"), v.logs.Known(cfg)...)
	room := chatLimit - len(head) - len("\n```\n\n```")
	for len(body) > room {
		at := strings.IndexByte(body, '\n')
		if at < 0 {
			body = strs.Clip(body, room)
			break
		}
		body = body[at+1:]
	}
	return head + "\n```\n" + body + "\n```"
}

// What a read read, in words: how many records and which
func described(read reading) string {
	said := "the last " + strs.Count(len(read.records), "record")
	if read.asked.Older {
		said += " of it and the files it turned over to"
	}
	if level := read.asked.Level; level != "" {
		if weight, ok := logs.Weight(level); ok {
			said += ", " + weight + " and up"
		}
	}
	if part := strings.TrimSpace(read.asked.Component); part != "" {
		said += ", of " + part
	}
	if session := strings.TrimSpace(read.asked.Session); session != "" {
		said += ", of the session " + session
	}
	if since := strings.TrimSpace(read.asked.Since); since != "" {
		said += ", since " + since
	}
	if search := strings.TrimSpace(read.asked.Search); search != "" {
		said += ", holding " + strconv.Quote(search)
	}
	return said
}

// The logs of the profile as a reply, each with its size and when it was written: here every one, from elsewhere those inside the folder
// of the profile
func (v *Verbs) list(cfg *config.Config, here bool) string {
	var out strings.Builder
	out.WriteString("**Logs of " + cfg.Profile() + "**\n\n")
	for _, file := range v.logs.Catalog(cfg) {
		if !here {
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
			line += ": not written yet"
		} else {
			line += ": " + strs.Size(float64(file.Size)) + ", written " + file.Written.Local().Format("2006-01-02 15:04")
		}
		if file.Older > 0 {
			line += ", " + strs.Count(file.Older, "older file")
		}
		out.WriteString(line + "\n")
	}
	out.WriteString("\n/logs <log> reads one, such as /logs errors 50 --since 1h.")
	return out.String()
}
