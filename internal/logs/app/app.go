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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the ID for the logs screen
const Screen = "logs"

// recordsContext is the keymap context for log records
const recordsContext = "logs.records"

var logsKeys = []keys.Action{
	{ID: "logs.level", Context: recordsContext, Label: "level", Doc: "Cycle the minimum level: all, info, warnings, errors",
		Default: []string{"l"}},
	{ID: "logs.part", Context: recordsContext, Label: "part", Doc: "Filter records by component",
		Default: []string{"o"}},
	{ID: "logs.session", Context: recordsContext, Label: "session", Doc: "Filter records by session",
		Default: []string{"s"}},
	{ID: "logs.since", Context: recordsContext, Label: "since", Doc: "Show the records written since a time",
		Default: []string{"t"}},
	{ID: "logs.search", Context: recordsContext, Label: "search", Doc: "Search the whole log for records with all the typed words",
		Default: []string{"f"}},
	{ID: "logs.older", Context: recordsContext, Label: "older", Doc: "Also read the rotated log files, or only the current log",
		Default: []string{"h"}},
	{ID: "logs.follow", Context: recordsContext, Label: "pause", Doc: "Stop following the log as it grows, or follow it again",
		Default: []string{"p"}},
	{ID: "logs.clear", Context: recordsContext, Label: "clear", Doc: "Clear every filter and show every record again", Default: []string{"x"}},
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
		Short: "Browse, follow and filter logs",
		Slash: []string{"logs"},
		Usage: "[list | <log>] [<lines>] [--level <level>] [--component <part>] [--session <id>] [--since <time>] [--search <words>] " +
			"[--older] [@profile]",
		Actions: logsKeys,
		Where:   map[string]string{recordsContext: "log records"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, words := profile.Split(argument)
			c := &catalog{kit: kit, service: service, profile: name}
			return c.open(strings.TrimSpace(words))
		},
	}}
}

// catalog is the log picker for one profile: the icebath logs, the crash reports and every feature log, each with its size and last
// write time
type catalog struct {
	kit     *tui.Kit
	service logsv1connect.LogsServiceClient
	// The profile for the logs, or the active profile when empty
	profile string
	hub     *cards.Hub
	list    *cards.List
	// while returns the context for the screen reads and follows, and that context ends when the user leaves the screen
	while  func() context.Context
	listed []*logsv1.File
	loaded bool
	err    error
}

// open shows the logs. When the words identify a log, it also opens the records in that log. When the words only set read options, it
// opens the icebath log records with those options.
func (c *catalog) open(words string) tea.Cmd {
	t := c.kit.Env.Theme
	c.list = cards.NewList(c.kit.Env, cards.ListSpec{
		Title:   "Logs",
		Glyph:   t.Glyphs.Output,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{}, {Flex: 1, Rank: -1}, {Right: true}, {Right: true}},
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
			return "Plugins & services"
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(c.listed) {
				return nil
			}
			return []string{c.listed[i].GetTitle()}
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(c.listed) {
				return nil
			}
			file := c.listed[i]
			older := ""
			if n := file.GetOlder(); n > 0 {
				older = strs.Number(float64(n))
			}
			label := "Path"
			if len(file.GetPaths()) > 1 {
				label = "Paths"
			}
			return []render.Fact{{Label: label, Value: strings.Join(file.GetPaths(), "\n")}, {Label: "Older files", Value: older}}
		},
		Empty: func() string { return tui.Waiting(c.loaded, c.err, "No logs yet.") },
		Free:  map[string]bool{"hub.refresh": true},
		Hints: func(*cards.List, int) []wm.Hint {
			return []wm.Hint{{Action: "hub.use", Label: "read"}, {Action: "hub.refresh", Label: "refresh"}}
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
	c.hub.Busy("Reading the logs...")
	return tui.AsyncTo(c.hub, func() func() tea.Cmd {
		listed, err := c.service.Files(c.kit.Env.Ctx, &logsv1.FilesRequest{Profile: c.profile})
		return func() tea.Cmd {
			c.hub.Quiet()
			c.loaded = true
			if err != nil {
				c.err = err
				c.list.Refresh()
				return c.hub.Fail(lang.Reason(err))
			}
			c.listed, c.err = listed.GetFiles(), nil
			c.list.Refresh()
			return nil
		}
	})
}

// cells returns the cells for a log: its name, its title, its size and its last write time
func (c *catalog) cells(file *logsv1.File) []string {
	t := c.kit.Env.Theme
	title := file.GetTitle()
	if strings.EqualFold(title, file.GetName()) {
		title = ""
	}
	if file.GetWritten() == nil {
		return []string{file.GetName(), render.Dim(title, t), "", render.Dim("Not written yet", t)}
	}
	return []string{file.GetName(), render.Dim(title, t), strs.Bytes(file.GetSize()), strs.Relative(file.GetWritten().AsTime())}
}

// read opens the log records over the list, with the reading options from the request
func (c *catalog) read(request *logsv1.ReadRequest) tea.Cmd {
	r := &records{kit: c.kit, service: c.service, profile: c.profile, hub: c.hub, while: c.while}
	return r.open(request)
}
