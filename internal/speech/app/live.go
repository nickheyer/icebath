package app

import (
	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// liveRow is one setting on the Live voice page and the group it is listed under.
type liveRow struct {
	setting *configv1.Setting
	group   string
}

// liveRows lists the Live voice settings, then each live voice service's own settings under the service's title.
func (p *page) liveRows() []liveRow {
	if !p.loaded || p.err != nil {
		return nil
	}
	var rows []liveRow
	everyday, advanced := p.options.Section(speechconfig.Live)
	for _, setting := range append(everyday, advanced...) {
		rows = append(rows, liveRow{setting: setting})
	}
	for _, option := range p.options.Setting(speechconfig.LiveService).GetOptions() {
		key := speechconfig.Live + "." + option.GetValue()
		info := p.options.Info(key)
		if option.GetValue() == speechconfig.AutoLive || info == nil {
			continue
		}
		everyday, advanced := p.options.Section(key)
		for _, setting := range append(everyday, advanced...) {
			rows = append(rows, liveRow{setting: setting, group: info.GetTitle()})
		}
	}
	return rows
}

// livePage opens the Live voice settings page.
func (p *page) livePage() tea.Cmd {
	t := p.kit.Env.Theme
	var shown []liveRow
	list := cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   partTitle[speechconfig.Live],
		Glyph:   t.Glyphs.Session,
		Key:     "voice:" + speechconfig.Live,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: configapp.Columns,
		Rows: func() [][]string {
			shown = p.liveRows()
			cells := make([][]string, len(shown))
			for i, row := range shown {
				cells[i] = p.options.Cells(row.setting)
			}
			return cells
		},
		Group:  func(i int) string { return shown[i].group },
		Detail: func(i int) []string { return p.options.Detail(shown[i].setting) },
		Facts:  func(i int) []render.Fact { return p.options.Facts(shown[i].setting) },
		Empty:  func() string { return tui.Waiting(p.loaded, p.err, "") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return nil
			}
			return p.options.Hints(shown[i].setting)
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use":    func(_ *cards.List, i int) tea.Cmd { return p.options.Change(shown[i].setting) },
			"hub.remove": func(l *cards.List, i int) tea.Cmd { return p.options.Reset(l, shown[i].setting) },
		},
	})
	list.ToggleDetail()
	p.watch(list)
	return p.hub.Push(list)
}
