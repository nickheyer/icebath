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

// Represents a row on a server detail page (either an action or a setting).
type line struct {
	act     *act
	setting *configv1.Setting
}

// Opens the detail page for server id.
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
		// Show server state in the footer so toggling does not shift rows.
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
		Empty: func() string { return "Language server " + id + " is not available." },
		// Refresh status and resume polling when the page regains focus.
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

// Formats the server status footer string.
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

// Builds the action and setting rows for a server detail page.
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
			about = "Enable this server. It starts only when " + by + " is also enabled."
		}
		toggle = &act{"Enable", about, "enable", func(*cards.List) tea.Cmd { return p.turn(srv, true) }}
	}
	out = append(out, line{act: toggle})
	// Append config fields from lspconfig.Fields (excluding Disabled, handled by the toggle row above).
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

// Enables or disables srv via the service API.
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
