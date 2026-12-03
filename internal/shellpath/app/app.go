package app

import (
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/shellpath"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	shellpathv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/shellpath/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/shellpath/v1/shellpathv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the shell commands
const Screen = "path"

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := shellpathv1connect.NewShellPathServiceClient(conn)
	return []tui.Screen{{
		ID:    Screen,
		Group: tui.GroupApp,
		Order: 63,
		Title: "Shell commands",
		Short: "Type icebath and the commands of your profiles in every shell",
		Slash: []string{"path"},
		Usage: "[setup]",
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			return (&page{kit: kit, service: service}).open(strings.TrimSpace(argument) == "setup")
		},
	}}
}

// The page of the shell commands: how the shells of the computer find icebath, the commands of the profiles and the completions, read
// again after a set up
type page struct {
	kit     *tui.Kit
	service shellpathv1connect.ShellPathServiceClient
	hub     *cards.Hub
	list    *cards.List
	report  *shellpathv1.ReportResponse
	loaded  bool
	err     error
	// A set up runs from this page
	busy bool
}

func (p *page) open(setup bool) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Shell commands",
		Glyph:   t.Glyphs.Terminal,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{}, {}, {}},
		Rows:    p.cells,
		Group: func(i int) string {
			if items := p.items(); i >= 0 && i < len(items) {
				return items[i].GetGroup()
			}
			return ""
		},
		Detail: p.detail,
		Intro:  p.intro,
		Empty: func() string {
			if !p.loaded {
				return ""
			}
			return tui.Waiting(p.loaded, p.err, "Nothing of icebath is on this computer to look at.")
		},
		Free: map[string]bool{"hub.refresh": true},
		Hints: func(*cards.List, int) []wm.Hint {
			if p.report == nil || p.busy || len(p.files()) == 0 {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: "set up"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(*cards.List, int) tea.Cmd { return p.confirm() },
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.hub.Busy("Looking at your shells...")
				return p.load(false)
			},
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.hub.Busy("Looking at your shells...")
	return tea.Batch(cmd, p.load(setup))
}

func (p *page) items() []*shellpathv1.Item {
	if p.report == nil {
		return nil
	}
	return p.report.GetItems()
}

// Lines above the rows: the computer the report is of, what the first start after an install does now, and what to do for the shell
// this window was started from
func (p *page) intro() []string {
	if p.report == nil {
		return nil
	}
	t := p.kit.Env.Theme
	var out []string
	if !p.report.GetHere() {
		out = append(out, "The shells of the computer of the server this window reaches, not of the computer this window runs on.")
	}
	if settling := p.report.GetSettling(); settling != "" {
		out = append(out, render.Warm(settling+"...", t))
	}
	if running := p.report.GetRunning(); running != "" {
		out = append(out, render.Dim("This shell: "+running, t))
	}
	return out
}

// Rows of the report: what each thing is of and how it stands
func (p *page) cells() [][]string {
	t := p.kit.Env.Theme
	items := p.items()
	out := make([][]string, len(items))
	for i, it := range items {
		state := ""
		switch shellpath.State(it.GetState()) {
		case shellpath.Good:
			state = render.Good("Set up", t)
		case shellpath.Warn:
			state = render.Warm("Needs a look", t)
		case shellpath.Bad:
			state = render.Bad("Missing", t)
		}
		out[i] = []string{it.GetTitle(), strs.Clip(it.GetValue(), 80), state}
	}
	return out
}

// Lines under the list about a row
func (p *page) detail(i int) []string {
	items := p.items()
	if i < 0 || i >= len(items) {
		return nil
	}
	it := items[i]
	lines := []string{it.GetValue()}
	if detail := it.GetDetail(); detail != "" {
		lines = append(lines, detail)
	}
	if fix := it.GetFix(); fix != "" {
		lines = append(lines, render.Dim(fix, p.kit.Env.Theme))
	}
	return lines
}

// load reads the report again, and opens the file sheet when ask is true. A refused read keeps the earlier rows and shows why along the
// bottom.
func (p *page) load(ask bool) tea.Cmd {
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		report, err := p.service.Report(p.kit.Env.Ctx, &shellpathv1.ReportRequest{})
		return func() tea.Cmd {
			p.hub.Quiet()
			p.loaded = true
			if err != nil {
				p.err = err
				p.list.Refresh()
				return p.hub.Fail(tui.Reason(err))
			}
			p.err, p.report = nil, report
			p.list.Refresh()
			if ask {
				return p.confirm()
			}
			return nil
		}
	})
}

// files returns every file the setup writes for the report's rows, each once.
func (p *page) files() []string {
	var out []string
	for _, it := range p.items() {
		if !it.GetRepairs() {
			continue
		}
		for _, file := range it.GetFiles() {
			if !slices.Contains(out, file) {
				out = append(out, file)
			}
		}
	}
	return out
}

// confirm lists every file the setup writes, and sets the shells up after a Write choice.
func (p *page) confirm() tea.Cmd {
	files := p.files()
	if p.busy || len(files) == 0 {
		return nil
	}
	intro := []string{"Set up writes these files:"}
	for _, file := range files {
		intro = append(intro, "  "+fsx.Tilde(file))
	}
	choices := []tui.Choice{{ID: "write", Title: "Write them"}}
	return p.kit.PickFrom(p.hub, "Set up the shells", intro, "choose", choices, "", func(tui.Choice) tea.Cmd {
		return p.setup(files)
	})
}

// setup sets the shells up on a job page that shows each change and writes only the given files. It then says what this window's shell
// needs, and reads the report again.
func (p *page) setup(files []string) tea.Cmd {
	if p.busy {
		return nil
	}
	p.busy = true
	return p.kit.Job(p.hub, "Shell commands", func(out tui.Output) tui.Outcome {
		out.Status("Setting up your shells")
		response, err := p.service.SetUp(p.kit.Env.Ctx, &shellpathv1.SetUpRequest{Files: files})
		if err != nil {
			return tui.Outcome{Err: err}
		}
		problems := false
		for _, line := range response.GetLines() {
			tone := tui.ToneGood
			switch shellpath.State(line.GetState()) {
			case shellpath.Warn:
				tone = tui.ToneWarn
			case shellpath.Bad:
				tone, problems = tui.ToneBad, true
			}
			out.Line(line.GetText(), tone)
		}
		outcome := tui.Outcome{Problems: problems, Info: !problems, Note: "Your shells are set up."}
		if problems {
			outcome.Note = "Some of your shells could not be set up; what went wrong is said above."
		}
		if running := response.GetRunning(); running != "" {
			outcome.Note += " " + running
		}
		return outcome
	}, func() tea.Cmd {
		p.busy = false
		p.hub.Busy("Looking at your shells...")
		return p.load(false)
	})
}
