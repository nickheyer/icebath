package app

import (
	"cmp"
	"slices"
	"strconv"

	tea "charm.land/bubbletea/v2"

	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	browserv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/browser/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/browser/v1/browserv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// placeRow is a row on a service page: the Use row, an option, a key setting outside the service section, or the advanced options row.
type placeRow struct {
	use      bool
	setting  *configv1.Setting
	key      *configv1.Setting
	advanced bool
}

// place returns the place with the given name from the last reading, or nil when that place is gone.
func (p *page) place(name string) *browserv1.Service {
	return p.byName[name]
}

// placePage opens a service page over the first view, with the service state, the Use row, the service options and the keys that the
// service shares with other features.
func (p *page) placePage(name string) tea.Cmd {
	place := p.place(name)
	if place == nil {
		return nil
	}
	t := p.kit.Env.Theme
	var cost []string
	if said := place.GetCost(); said != "" {
		cost = []string{said}
	}
	var shown []placeRow
	var view *cards.List
	// opened reports whether the page opened a view over itself. The page reads the service again when that view closes
	opened := false
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		// When the page is back on top after a view over it closed, the page reads the browser again, because an option changed in that view
		// may have changed the browser state. The options keep the values from that view, so the page does not read them again
		OnFocus: func(*cards.List) tea.Cmd {
			if !opened || p.hub.Top() != view {
				return nil
			}
			opened = false
			return p.load(false, nil)
		},
		Title:   place.GetTitle(),
		Glyph:   t.Glyphs.Fetch,
		Key:     Screen + ":" + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		// The intro is the service's cost, which never changes while the page is open. The service's state and live view show on the frame,
		// so a change to them does not move any row.
		Intro:   func() []string { return cost },
		Status:  func() string { return p.placeStatus(name) },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			var advanced []string
			shown, advanced = p.placeRows(name)
			cells := make([][]string, len(shown))
			for i, r := range shown {
				cells[i] = p.placeCells(r, advanced)
			}
			return cells
		},
		Group: func(i int) string {
			if shown[i].use {
				return ""
			}
			return "Options"
		},
		Detail: func(i int) []string {
			switch r := shown[i]; {
			case r.use:
				return []string{"Open the agent's web pages in " + place.GetTitle() + " from now on."}
			case r.setting != nil:
				return p.options.Detail(r.setting)
			case r.key != nil:
				return []string{r.key.GetDescription(), render.Dim("The same key serves other features too, so it is kept with them.", t)}
			}
			return []string{"Advanced " + place.GetTitle() + " settings."}
		},
		Facts: func(i int) []render.Fact { return p.options.Facts(shown[i].setting) },
		Empty: func() string { return tui.Waiting(p.loaded, p.err, place.GetTitle()+" is no longer there.") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return nil
			}
			switch r := shown[i]; {
			case r.use:
				return []wm.Hint{{Action: "hub.use", Label: "use"}}
			case r.key != nil, r.advanced:
				return []wm.Hint{{Action: "hub.use", Label: "open"}}
			}
			return p.options.Hints(shown[i].setting)
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				switch r := shown[i]; {
				case r.use:
					return p.use(name)
				case r.setting != nil:
					opened = true
					return p.options.Change(r.setting)
				case r.key != nil:
					opened = true
					return p.options.Change(r.key)
				}
				if _, _, open := p.placeOptions(name); open != nil {
					opened = true
					return open()
				}
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if setting := shown[i].setting; setting != nil {
					return p.options.Reset(l, setting)
				}
				return nil
			},
		},
	})
	view.ToggleDetail()
	p.watch(view)
	return p.hub.Push(view)
}

// placeStatus returns a service page's trailer: whether the agent's web pages open in the service, or the service's state, then its live
// view address when the service shows a live view.
func (p *page) placeStatus(name string) string {
	place := p.place(name)
	if place == nil {
		return ""
	}
	status := place.GetState()
	switch {
	// Under Automatic, the service is in use because its key is set, and choosing a place changes that
	case place.GetChosen() && p.places.GetChosen() == "":
		status = "In use under Automatic"
	case place.GetChosen():
		status = "In use"
	}
	if watch := place.GetWatch(); watch != "" {
		status += " · live view at " + watch
	}
	return status
}

// placeRows returns the rows on a service page, and the cells for the advanced options row when the page has that row.
func (p *page) placeRows(name string) ([]placeRow, []string) {
	place := p.place(name)
	if place == nil {
		return nil, nil
	}
	var rows []placeRow
	// A service in use only under Automatic keeps its Use row, so the user can choose the service and keep it in use regardless of what is
	// set up later
	if !place.GetChosen() || p.places.GetChosen() == "" {
		rows = append(rows, placeRow{use: true})
	}
	shown, advanced, _ := p.placeOptions(name)
	for _, setting := range shown {
		rows = append(rows, placeRow{setting: setting})
	}
	for _, key := range place.GetKeys() {
		if setting := p.options.Setting(key); setting != nil {
			rows = append(rows, placeRow{key: setting})
		}
	}
	if advanced != nil {
		rows = append(rows, placeRow{advanced: true})
	}
	return rows, advanced
}

// placeOptions returns the options in the service section only, plus the cells for the advanced options row and the function that opens
// the advanced options. While the advanced options are few, they show among the other options and the page has no advanced row.
func (p *page) placeOptions(name string) (shown []*configv1.Setting, advanced []string, open func() tea.Cmd) {
	place := p.place(name)
	if place == nil || place.GetSection() == "" {
		return nil, nil, nil
	}
	everyday, rare := p.options.Own(place.GetSection(), place.GetKeys()...)
	if cells, open, ok := p.options.OwnAdvanced(place.GetSection(), place.GetKeys()...); ok {
		return everyday, cells, open
	}
	return append(everyday, rare...), nil, nil
}

// placeCells returns the cells for a service page row. The advanced options row uses the cells in advanced.
func (p *page) placeCells(r placeRow, advanced []string) []string {
	t := p.kit.Env.Theme
	switch {
	case r.use:
		return []string{"Use", "", ""}
	case r.setting != nil:
		return p.options.Cells(r.setting)
	case r.key != nil:
		return []string{"API key", render.Dim(t.Glyphs.Forward, t), p.options.Cells(r.key)[2]}
	}
	return advanced
}

// use saves the service as the place where the agent's web pages open, like a pick in the Location picker.
func (p *page) use(name string) tea.Cmd {
	place := p.place(name)
	if place == nil {
		return nil
	}
	value := strconv.Quote(name)
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*configv1.SetResponse, error) {
		return p.settings.Set(p.kit.Env.Ctx, &configv1.SetRequest{Profile: p.profile, Key: browserconfig.CloudProvider, Value: value})
	}, func(*configv1.SetResponse) tea.Cmd {
		var changed tea.Cmd
		if p.profile == "" {
			changed = p.kit.Changed(browserconfig.CloudProvider, value)
		}
		note := "The agent's web pages now open in " + place.GetTitle() + "."
		if !place.GetReady() {
			note = "The agent's web pages now open in " + place.GetTitle() + ", once it has what it needs."
		}
		return tea.Batch(changed, p.hub.Done(note), p.load(true, nil))
	})
}

// pickPlace picks where pages open: this computer, Automatic, the cloud services and the browsers with their own pages, each with its
// state. Picking a ready place chooses it, and picking a place that is not ready opens its page, where the user can set the key.
func pickPlace(kit *tui.Kit, hub *cards.Hub, service browserv1connect.BrowserServiceClient, ask tui.Ask) tea.Cmd {
	hub.Busy("Reading where pages can open...")
	return tui.Call(hub, func() (*browserv1.ServicesResponse, error) {
		return service.Services(kit.Env.Ctx, &browserv1.ServicesRequest{Profile: ask.Profile})
	}, func(response *browserv1.ServicesResponse) tea.Cmd {
		hub.Quiet()
		var choices []tui.Choice
		current := ""
		ready := map[string]bool{}
		for _, place := range response.GetServices() {
			detail := place.GetAbout()
			if !place.GetReady() {
				detail += " · " + place.GetState()
			}
			choices = append(choices, tui.Choice{ID: place.GetName(), Title: place.GetTitle(), Detail: detail, Group: place.GetGroup()})
			ready[place.GetName()] = place.GetReady()
			if place.GetChosen() {
				current = place.GetName()
			}
		}
		// Automatic follows this computer in the list, and is current while the setting reads auto
		auto := tui.Choice{ID: browserconfig.Auto, Title: browserconfig.AutoTitle, Detail: "Use a configured cloud browser, otherwise a local browser"}
		if len(choices) > 0 {
			auto.Group = choices[0].Group
		}
		choices = slices.Insert(choices, min(1, len(choices)), auto)
		ready[browserconfig.Auto] = true
		if response.GetChosen() == "" {
			current = browserconfig.Auto
		}
		intro := ask.Intro
		if len(intro) == 0 {
			intro = []string{"Where the agent's web pages open."}
		}
		return kit.PickAsked(hub, ask, cmp.Or(ask.Title, "Location"), intro, "choose", choices, current, func(choice tui.Choice) tea.Cmd {
			if !ready[choice.ID] {
				return kit.Open(Screen, profile.Join(ask.Profile, choice.ID))
			}
			return ask.Done(map[string]string{cmp.Or(ask.Key, browserconfig.CloudProvider): strconv.Quote(choice.ID)})
		})
	})
}
