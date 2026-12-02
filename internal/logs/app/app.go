package app

import (
	"context"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	logsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/logs/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/logs/v1/logsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the logs
const Screen = "logs"

// Keymap context of the records of a log
const recordsContext = "logs.records"

var logsKeys = []keys.Action{
	{ID: "logs.level", Context: recordsContext, Label: "level", Doc: "Show the records from the next level up: every one, info, warnings, errors",
		Default: []string{"l"}},
	{ID: "logs.part", Context: recordsContext, Label: "part", Doc: "Show the records of one part of icebath, or of every part",
		Default: []string{"o"}},
	{ID: "logs.session", Context: recordsContext, Label: "session", Doc: "Show the records of one session, or of every session",
		Default: []string{"s"}},
	{ID: "logs.since", Context: recordsContext, Label: "since", Doc: "Show the records from a time on, such as 30m, 2h or 09:30",
		Default: []string{"t"}},
	{ID: "logs.search", Context: recordsContext, Label: "search", Doc: "Show the records of the whole log that hold every word you type",
		Default: []string{"f"}},
	{ID: "logs.older", Context: recordsContext, Label: "older", Doc: "Read the files the log turned over to as well, or the log alone",
		Default: []string{"h"}},
	{ID: "logs.follow", Context: recordsContext, Label: "pause", Doc: "Stop following the log as it grows, or follow it again",
		Default: []string{"p"}},
	{ID: "logs.clear", Context: recordsContext, Label: "clear", Doc: "Show every record again, nothing filtered", Default: []string{"x"}},
	{ID: "logs.copy", Context: recordsContext, Label: "copy", Doc: "Copy the records shown, each as a line", Default: []string{"c"}},
}

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := logsv1connect.NewLogsServiceClient(conn)
	return []tui.Screen{{
		ID:    Screen,
		Group: tui.GroupApp,
		Order: 64,
		Title: "Logs",
		Short: "Read the logs of icebath: pick one, follow it as it grows, filter it",
		Slash: []string{"logs"},
		Usage: "[list | <log>] [<lines>] [--level <level>] [--component <part>] [--session <id>] [--since <time>] [--search <words>] " +
			"[--older] [@profile]",
		Actions: logsKeys,
		Where:   map[string]string{recordsContext: "the records of a log"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, words := profile.Split(argument)
			c := &catalog{kit: kit, service: service, profile: name}
			return c.open(strings.TrimSpace(words))
		},
	}}
}

// The logs of one profile to pick from: those of icebath, the crash reports and every log a feature keeps, each with its size and when it
// was written
type catalog struct {
	kit     *tui.Kit
	service logsv1connect.LogsServiceClient
	// Profile whose logs are read, the one in use when empty
	profile string
	hub     *cards.Hub
	list    *cards.List
	// Context of what the screen reads and follows, which ends once it leaves the screen
	while  func() context.Context
	listed []*logsv1.File
	loaded bool
	err    error
}

// Shows the logs, and the records of the log the words name, or of the log of icebath for words that name only what to read of it
func (c *catalog) open(words string) tea.Cmd {
	t := c.kit.Env.Theme
	c.list = cards.NewList(c.kit.Env, cards.ListSpec{
		Title:   "Logs",
		Glyph:   t.Glyphs.Output,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{Max: 32}, {Flex: 1}, {Right: true}, {Right: true}},
		Yield:   []int{1},
		Intro: func() []string {
			return []string{"The logs of icebath and of what it runs on this computer. Open one to read it as it grows."}
		},
		Rows: func() [][]string {
			out := make([][]string, len(c.listed))
			for i, file := range c.listed {
				out[i] = c.cells(file)
			}
			return out
		},
		Group: func(i int) string {
			if i < 0 || i >= len(c.listed) {
				return ""
			}
			if c.listed[i].GetOwn() {
				return "icebath"
			}
			return "Kept by the features"
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(c.listed) {
				return nil
			}
			file := c.listed[i]
			lines := []string{file.GetTitle()}
			for _, path := range file.GetPaths() {
				lines = append(lines, render.Dim(path, t))
			}
			if older := file.GetOlder(); older > 0 {
				lines = append(lines, strs.Count(int(older), "older file")+" kept beside it.")
			}
			return lines
		},
		Empty: func() string { return tui.Waiting(c.loaded, c.err, "No log is written yet.") },
		Free:  map[string]bool{"hub.refresh": true},
		Hints: func(*cards.List, int) []wm.Hint {
			return []wm.Hint{{Action: "hub.use", Label: "read"}, {Action: "hub.refresh", Label: "again"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(c.listed) {
					return nil
				}
				return c.read(&logsv1.ReadRequest{Profile: c.profile, File: c.listed[i].GetName()})
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return c.load() },
		},
	})
	hub, cmd := c.kit.Show(Screen, c.list)
	c.hub = hub
	c.while = c.kit.While(hub)
	cmds := []tea.Cmd{cmd, c.load()}
	if words != "" && !strings.EqualFold(words, "list") {
		cmds = append(cmds, c.read(&logsv1.ReadRequest{Profile: c.profile, Line: words}))
	}
	return tea.Batch(cmds...)
}

// Reads the logs again
func (c *catalog) load() tea.Cmd {
	c.hub.Busy("Reading the logs…")
	return tui.AsyncTo(c.hub, func() func() tea.Cmd {
		listed, err := c.service.Files(c.kit.Env.Ctx, &logsv1.FilesRequest{Profile: c.profile})
		return func() tea.Cmd {
			c.hub.Quiet()
			c.loaded = true
			if err != nil {
				c.err = err
				c.list.Refresh()
				return c.hub.Fail(tui.Reason(err))
			}
			c.listed, c.err = listed.GetFiles(), nil
			c.list.Refresh()
			return nil
		}
	})
}

// Cells of a log: its name, what it is, how big and when it was last written
func (c *catalog) cells(file *logsv1.File) []string {
	t := c.kit.Env.Theme
	title := file.GetTitle()
	if strings.EqualFold(title, file.GetName()) {
		title = ""
	}
	if file.GetWritten() == nil {
		return []string{file.GetName(), render.Dim(title, t), "", render.Dim("Not written yet", t)}
	}
	return []string{file.GetName(), render.Dim(title, t), render.Bytes(file.GetSize()), render.Relative(file.GetWritten().AsTime())}
}

// Opens the records of a log over the list, read as the request asks
func (c *catalog) read(request *logsv1.ReadRequest) tea.Cmd {
	r := &records{kit: c.kit, service: c.service, profile: c.profile, hub: c.hub, while: c.while}
	return r.open(request)
}
