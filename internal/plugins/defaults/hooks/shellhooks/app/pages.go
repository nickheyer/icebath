package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	hooksconfig "github.com/nickheyer/icebath/v2/internal/hooks/config"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	hooksv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/hooks/v1/hooksv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// hookPages builds searchable subpages under Hooks for Settings search.
func hookPages(kit *tui.Kit, service hooksv1connect.HooksServiceClient, name string) []tui.Page {
	listing, err := service.List(kit.Env.Ctx, &hooksv1.ListRequest{Profile: name})
	if err != nil {
		return nil
	}
	var pages []tui.Page
	for _, hook := range listing.GetHooks() {
		point := shellconfig.PointOf(hook.GetEvent())
		pages = append(pages, tui.Page{Title: hook.GetCommand(), Trail: []string{point.Title}, About: "Hook that " + strs.Lower(point.About),
			Words: "hook " + hook.GetEvent(), Argument: hookOf + hook.GetEvent() + " " + hook.GetCommand()})
	}
	for _, f := range listing.GetFolders() {
		pages = append(pages, tui.Page{Title: f.GetTitle(), Trail: []string{foldersGroup}, About: "Hook folder at " + f.GetPath(),
			Words: "hook folder HOOK.yaml " + f.GetName() + " " + strings.Join(f.GetEvents(), " "), Argument: folderOf + f.GetName()})
	}
	for _, webhook := range listing.GetWebhooks() {
		pages = append(pages, tui.Page{Title: webhook.GetLabel(), Trail: []string{webhooksGroup}, About: "Webhook posting to " + webhook.GetUrl(),
			Words: "webhook " + webhook.GetUrl() + " " + eventWords(webhook.GetEvents()), Argument: webhookOf + webhook.GetKey(),
			Keys: []string{shellconfig.Outbound + "." + webhook.GetKey() + "."}})
	}
	if len(listing.GetHooks()) > 0 {
		pages = append(pages, tui.Page{Title: "Test an event", About: "Run every hook for an event once on a sample event", Argument: argTest},
			tui.Page{Title: "Check all hooks", About: "Verify that every hook is runnable, approved, and returns valid output", Words: "doctor",
				Argument: argCheck})
	}
	return append(pages, tui.Page{Title: "Long output", About: "Storage and retention for oversized hook output",
		Argument: sectionOf + hooksconfig.SpillKey, Keys: []string{hooksconfig.SpillKey + "."}})
}

// sectionPage opens a Hooks settings subsection.
func (p *page) sectionPage(key string) tea.Cmd {
	t := p.kit.Env.Theme
	info := p.options.Info(key)
	if info == nil {
		return p.hub.Fail("No section named " + key + " on the Hooks page.")
	}
	var shown []*configv1.Setting
	var advanced bool
	var view *cards.List
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   info.GetTitle(),
		Glyph:   t.Glyphs.Settings,
		Key:     Screen + ":" + key,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   func() []string { return []string{strs.Full(info.GetDescription())} },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			everyday, rare := p.options.Own(key)
			shown = everyday
			_, _, advanced = p.options.OwnAdvanced(key)
			if !advanced {
				shown = append(shown, rare...)
			}
			cells := make([][]string, 0, len(shown)+1)
			for _, setting := range shown {
				cells = append(cells, p.options.Cells(setting))
			}
			if advanced {
				row, _, _ := p.options.OwnAdvanced(key)
				cells = append(cells, row)
			}
			return cells
		},
		Detail: func(i int) []string {
			if i >= len(shown) {
				return nil
			}
			return p.options.Detail(shown[i])
		},
		Facts: func(i int) []render.Fact {
			if i >= len(shown) {
				return nil
			}
			return p.options.Facts(shown[i])
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case i < 0:
				return nil
			case i >= len(shown):
				return []wm.Hint{{Action: "hub.use", Label: "open"}}
			}
			return p.options.Hints(shown[i])
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i >= len(shown) {
					_, open, _ := p.options.OwnAdvanced(key)
					return open()
				}
				return p.options.Change(shown[i])
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i >= len(shown) {
					return nil
				}
				return p.options.Reset(l, shown[i])
			},
		},
	})
	view.ToggleDetail()
	p.options.Watch(view)
	return p.hub.Push(view)
}
