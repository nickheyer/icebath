package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	lspconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/lsp/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	lspv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/lsp/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// line is a row on a server page: an action, or one of the server options.
type line struct {
	act     *act
	setting *configv1.Setting
}

// page opens a server page over the area page: the server state in the trailer, then an install row when icebath can install the server,
// the switch that turns the server off or on, the command, variables and start options, and for a server the user added, the file types,
// project files, language name, description and a remove row.
func (p *page) page(id string) tea.Cmd {
	t := p.kit.Env.Theme
	var lines []line
	var view *cards.List
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   id,
		Glyph:   t.Glyphs.Terminal,
		Key:     Screen + ":" + id,
		Context: cards.HubContext,
		Primary: "hub.use",
		// The frame's trailer shows the server's state, so turning it on or off does not move any row.
		Status: func() string {
			if srv := p.server(id); srv != nil {
				if by := p.offWith(srv); by != "" && !p.switchedOff(srv) {
					return "Off while " + by + " is off"
				}
				return stateWords(srv)
			}
			return ""
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			lines = p.lines(id)
			cells := make([][]string, len(lines))
			for i, l := range lines {
				if l.setting != nil {
					cells[i] = p.options.Cells(l.setting)
					continue
				}
				cells[i] = []string{l.act.title, "", ""}
			}
			return cells
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(lines) {
				return nil
			}
			if l := lines[i]; l.setting != nil {
				return p.options.Detail(l.setting)
			}
			return []string{lines[i].act.about}
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(lines) {
				return nil
			}
			return p.options.Facts(lines[i].setting)
		},
		Empty: func() string { return "There is no language server " + id + " now." },
		// When the page returns to the top, it reads the server again and continues to watch it.
		OnFocus: func(*cards.List) tea.Cmd { return tea.Batch(p.load(), p.watch()) },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(lines) {
				return nil
			}
			if l := lines[i]; l.setting != nil {
				return p.options.Hints(l.setting)
			}
			return []wm.Hint{{Action: "hub.use", Label: lines[i].act.verb}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if lines[i].setting != nil {
					return p.options.Change(lines[i].setting)
				}
				return lines[i].act.run(l)
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if lines[i].setting != nil {
					return p.options.Reset(l, lines[i].setting)
				}
				return nil
			},
		},
	})
	view.ToggleDetail()
	p.options.Watch(view)
	p.views.Add(view)
	return p.hub.Push(view)
}

// stateWords returns a server page's trailer: how the server runs.
func stateWords(srv *lspv1.Server) string {
	switch srv.GetState() {
	case lspconfig.Running:
		return "Running in " + strings.Join(srv.GetRunning(), ", ")
	case lspconfig.Failed:
		return "Failed in " + strings.Join(srv.GetFailed(), ", ")
	case lspconfig.Installed:
		return "Installed, runs from " + srv.GetPath()
	case lspconfig.Off:
		return "Off"
	}
	return "Not installed"
}

// lines returns the rows for a server page in the current server state.
func (p *page) lines(id string) []line {
	srv := p.server(id)
	if srv == nil {
		return nil
	}
	var out []line
	if srv.GetInstallable() && srv.GetState() == lspconfig.NotInstalled {
		out = append(out, line{act: &act{"Install", "Install and show progress.", "install",
			func(*cards.List) tea.Cmd { return p.install(id) }}})
	}
	toggle := &act{"Disable", "Disable the server and its file checks.", "disable", func(*cards.List) tea.Cmd { return p.turn(srv, false) }}
	if p.switchedOff(srv) {
		about := "Start on the next edit to a supported file."
		if by := p.offWith(srv); by != "" {
			about = "Turn it on. It starts once " + by + " is on too."
		}
		toggle = &act{"Enable", about, "enable", func(*cards.List) tea.Cmd { return p.turn(srv, true) }}
	}
	out = append(out, line{act: toggle})
	// The options are the fields that lspconfig.Fields declares for the server entry, except the off switch, which the row above changes.
	// The page shows each option the same way the settings list does, and variable values stay masked.
	for _, field := range lspconfig.Fields(lspconfig.Servers+"."+id, srv.GetAdded()) {
		if field.Custom {
			continue
		}
		if setting := p.options.Setting(field.Key); setting != nil {
			out = append(out, line{setting: setting})
		}
	}
	if srv.GetAdded() {
		out = append(out, line{act: &act{"Remove", "Remove from icebath. Keep the installed program.", "remove",
			func(l *cards.List) tea.Cmd { return p.forget(l, srv) }}})
	}
	return out
}

// turn turns a server off or on.
func (p *page) turn(srv *lspv1.Server, on bool) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*lspv1.TurnResponse, error) {
		return p.service.Turn(p.kit.Env.Ctx, &lspv1.TurnRequest{Profile: p.profile, Server: srv.GetId(), On: on})
	}, func(*lspv1.TurnResponse) tea.Cmd {
		told := "Turned off " + srv.GetId() + "."
		if on {
			told = "Turned on " + srv.GetId() + "."
		}
		return tea.Batch(p.hub.Done(told), p.load(), p.options.Load(nil))
	})
}
