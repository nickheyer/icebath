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

// hookPages lists the pages inside Hooks that a Settings search finds: a page for each hook under its event, for each hook folder and for
// each webhook, the Long output page, and, while hooks exist, the pages that test an event and check every hook.
func hookPages(kit *tui.Kit, service hooksv1connect.HooksServiceClient, name string) []tui.Page {
	listing, err := service.List(kit.Env.Ctx, &hooksv1.ListRequest{Profile: name})
	if err != nil {
		return nil
	}
	var pages []tui.Page
	for _, hook := range listing.GetHooks() {
		point := shellconfig.PointOf(hook.GetEvent())
		pages = append(pages, tui.Page{Title: hook.GetCommand(), Trail: []string{point.Title}, About: "A hook that " + strs.Lower(point.About),
			Words: "hook " + hook.GetEvent(), Argument: hookOf + hook.GetEvent() + " " + hook.GetCommand()})
	}
	for _, f := range listing.GetFolders() {
		pages = append(pages, tui.Page{Title: f.GetTitle(), Trail: []string{foldersGroup}, About: "A hook folder at " + f.GetPath(),
			Words: "hook folder HOOK.yaml " + f.GetName() + " " + strings.Join(f.GetEvents(), " "), Argument: folderOf + f.GetName()})
	}
	for _, webhook := range listing.GetWebhooks() {
		pages = append(pages, tui.Page{Title: webhook.GetLabel(), Trail: []string{webhooksGroup}, About: "A webhook that posts to " + webhook.GetUrl(),
			Words: "webhook " + webhook.GetUrl() + " " + eventWords(webhook.GetEvents()), Argument: webhookOf + webhook.GetKey(),
			Keys: []string{shellconfig.Outbound + "." + webhook.GetKey() + "."}})
	}
	if len(listing.GetHooks()) > 0 {
		pages = append(pages, tui.Page{Title: "Test an event", About: "Run every hook for an event once on a sample event", Argument: argTest},
			tui.Page{Title: "Check every hook", About: "Whether each hook can run, is allowed and answers well", Words: "doctor",
				Argument: argCheck})
	}
	return append(pages, tui.Page{Title: "Long output", About: "Where long text from a hook is saved and what is kept",
		Argument: sectionOf + hooksconfig.SpillKey, Keys: []string{hooksconfig.SpillKey + "."}})
}

// sectionPage opens a Hooks settings section over the page. It lists the everyday settings, and lists the advanced settings in place while
// they are few or behind their own row otherwise.
func (p *page) sectionPage(key string) tea.Cmd {
	t := p.kit.Env.Theme
	info := p.options.Info(key)
	if info == nil {
		return p.hub.Fail("The Hooks page has no section " + key + ".")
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
