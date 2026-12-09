package app

import (
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	extensionsapp "github.com/nickheyer/icebath/v2/internal/extensions/app"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	generatev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/generate/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// serviceRow is a row on a service page: the use row, the provider account row, the setup row for the extension that brings the service
// while that extension needs values, an option row, or the advanced options row.
type serviceRow struct {
	use, account, setup bool
	setting             *configv1.Setting
	advanced            bool
}

// extensionOf returns the extension that brings the service. It reads the extension name from the service settings section, which is the
// extension section or a section under it, and returns an empty string when no extension brings the service.
func extensionOf(s *generatev1.Service) string {
	name, under := strings.CutPrefix(s.GetSection(), extensionsconfig.Section(""))
	if !under {
		return ""
	}
	name, _, _ = strings.Cut(name, ".")
	return name
}

// servicePage opens a service page over the first view: the service status in the trailer, the use row, the model, the key or account,
// and the other options. It reads the model titles while the page opens, so the model row shows the model by name.
func (p *page) servicePage(name string) tea.Cmd {
	s := p.find(name)
	if s == nil {
		return nil
	}
	t := p.kit.Env.Theme
	var shown []serviceRow
	var view *cards.List
	// opened reports whether a view is open over the page. When that view closes, the page reads the services again because the view may
	// have changed them.
	opened := false
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		// When the page returns to the top after a view over it closes, the page reads the services again because a change in that view
		// may have changed them. The options already have their changed values, so the page does not read them again.
		OnFocus: func(*cards.List) tea.Cmd {
			if !opened || p.hub.Top() != view {
				return nil
			}
			opened = false
			return p.load(false, nil)
		},
		Title:   s.GetTitle(),
		Glyph:   t.Glyphs.Write,
		Key:     p.kind.id + ":" + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		// The frame's trailer shows the service's status, so a change in it does not move any row.
		Status:  func() string { return p.serviceStatus(name) },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			var advanced []string
			shown, advanced = p.serviceRows(name)
			cells := make([][]string, len(shown))
			for i, r := range shown {
				cells[i] = p.serviceCells(name, r, advanced)
			}
			return cells
		},
		Group: func(i int) string {
			if shown[i].setting != nil || shown[i].advanced {
				return "Options"
			}
			return ""
		},
		Detail: func(i int) []string { return p.serviceDetail(name, shown[i]) },
		Facts:  func(i int) []render.Fact { return p.options.Facts(shown[i].setting) },
		Empty:  func() string { return tui.Waiting(p.loaded, p.err, s.GetTitle()+" is no longer there.") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return nil
			}
			switch r := shown[i]; {
			case r.use:
				return []wm.Hint{{Action: "hub.use", Label: "use"}}
			case r.account, r.setup, r.advanced:
				return []wm.Hint{{Action: "hub.use", Label: "open"}}
			}
			return p.options.Hints(shown[i].setting)
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				switch r := shown[i]; {
				case r.use:
					return p.use(name, &opened)
				case r.account:
					if now := p.find(name); now != nil {
						opened = true
						return p.openAccount(now)
					}
				case r.setup:
					if now := p.find(name); now != nil {
						opened = true
						return p.kit.Open(extensionsapp.Screen, profile.Join(p.profile, extensionOf(now)))
					}
				case r.setting != nil:
					opened = true
					return p.options.Change(r.setting)
				case r.advanced:
					if _, _, open := p.serviceOptions(name); open != nil {
						opened = true
						return open()
					}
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
	return tea.Batch(p.hub.Push(view), p.readTitles(name))
}

// readTitles reads the service models so the model row shows the model by name, then draws the lists again.
func (p *page) readTitles(name string) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.Models(p.kit.Env.Ctx, &generatev1.ModelsRequest{Profile: p.profile, Kind: p.kind.proto, Service: name})
		return func() tea.Cmd {
			if err == nil {
				p.titles.keep(p.kind.models, name, response)
				p.refresh()
			}
			return nil
		}
	})
}

// openAccount opens the service provider in Providers, where the user manages the provider account. When the profile has no provider with
// the needed kind, it opens the add page for that kind.
func (p *page) openAccount(s *generatev1.Service) tea.Cmd {
	if provider := s.GetProvider(); provider != "" {
		return p.kit.Open(providerapp.Screen, profile.Join(p.profile, providerapp.LoginsOf+provider))
	}
	return p.kit.Open(providerapp.Screen, profile.Join(p.profile, providerapp.AddOf+s.GetProviderKind()))
}

// serviceStatus returns a service page's trailer: the service's status.
func (p *page) serviceStatus(name string) string {
	s := p.find(name)
	switch {
	case s == nil:
		return ""
	case s.GetState() == generatev1.State_STATE_IN_USE:
		return "In use"
	case s.GetState() == generatev1.State_STATE_NEEDS_SETUP:
		return "Needs setup"
	// A chosen and ready service that is not in use means the user switched off making this kind. Only videos have that switch.
	case s.GetChosen() && ready(s) && p.kind.id == Videos:
		return "Chosen, makes " + p.kind.noun + " once Videos is on"
	case s.GetChosen() && ready(s):
		return "Chosen, makes " + p.kind.noun + " once making them is on"
	case s.GetChosen():
		return "Chosen"
	case s.GetState() == generatev1.State_STATE_FREE:
		return "Ready to use, and free"
	case ready(s):
		return "Ready to use"
	}
	return "Not set up"
}

// serviceRows returns the rows for a service page, and the cells for its advanced options row when the page has that row.
func (p *page) serviceRows(name string) ([]serviceRow, []string) {
	s := p.find(name)
	if s == nil {
		return nil, nil
	}
	var rows []serviceRow
	if !s.GetChosen() {
		rows = append(rows, serviceRow{use: true})
	}
	if s.GetKey() == "" && s.GetProviderKind() != "" {
		rows = append(rows, serviceRow{account: true})
	}
	if s.GetState() == generatev1.State_STATE_NEEDS_SETUP && extensionOf(s) != "" {
		rows = append(rows, serviceRow{setup: true})
	}
	shown, advanced, _ := p.serviceOptions(name)
	for _, setting := range shown {
		rows = append(rows, serviceRow{setting: setting})
	}
	if advanced != nil {
		rows = append(rows, serviceRow{advanced: true})
	}
	return rows, advanced
}

// serviceOptions returns the service options: the model, the API key, then the other settings in the service section only, plus the cells
// for the advanced options row and the function that opens that row. When the advanced options are few, the page shows them in place
// without a row.
func (p *page) serviceOptions(name string) (shown []*configv1.Setting, advanced []string, open func() tea.Cmd) {
	s := p.find(name)
	if s == nil {
		return nil, nil, nil
	}
	var leave []string
	for _, key := range []string{s.GetModelSetting(), s.GetKey()} {
		if key == "" {
			continue
		}
		leave = append(leave, key)
		if setting := p.options.Setting(key); setting != nil && !setting.GetInternal() && !slices.Contains(shown, setting) {
			shown = append(shown, setting)
		}
	}
	everyday, rare := p.options.Own(s.GetSection(), leave...)
	shown = append(shown, everyday...)
	behind := func() []*configv1.Setting {
		_, rare := p.options.Own(s.GetSection(), leave...)
		return rare
	}
	if cells, open, ok := p.options.AdvancedOf(p.kind.id+":"+name+":advanced", s.GetTitle(), shown, behind); ok {
		return shown, cells, open
	}
	return append(shown, rare...), nil, nil
}

// serviceCells returns the cells for a row on a service page. The advanced options row uses the given cells.
func (p *page) serviceCells(name string, r serviceRow, advanced []string) []string {
	s := p.find(name)
	t := p.kit.Env.Theme
	switch {
	case r.use:
		return []string{"Use", "", ""}
	case r.account:
		state := render.Warm("Not connected", t)
		if ready(s) {
			state = "Connected"
		}
		return []string{"Account", render.Dim(t.Glyphs.Forward, t), state}
	case r.setup:
		return []string{"Extension", render.Dim(t.Glyphs.Forward, t), render.Warm(s.GetWords(), t)}
	case r.setting != nil:
		return p.options.Cells(r.setting)
	}
	return advanced
}

// serviceDetail returns the lines under the service page rows that describe the current row.
func (p *page) serviceDetail(name string, r serviceRow) []string {
	s := p.find(name)
	if s == nil {
		return nil
	}
	switch {
	case r.use && s.GetState() == generatev1.State_STATE_IN_USE:
		return []string{"Keep " + s.GetTitle() + " in use even when another service is ready."}
	case r.use:
		line := "Use " + s.GetTitle() + " to make " + p.kind.noun + " for the agent, with the model below."
		if !ready(s) && s.GetKey() != "" {
			line += " It asks for the API key first."
		}
		return []string{line}
	case r.account:
		if s.GetProvider() == "" {
			return []string{"Add " + s.GetProviderTitle() + " to your providers. " + s.GetTitle() + " uses an account from that provider."}
		}
		return []string{s.GetTitle() + " uses the account from the " + s.GetProviderTitle() + " provider."}
	case r.setup:
		return []string{"The extension page for " + s.GetTitle() + ", with the values it needs."}
	case r.setting != nil:
		return p.options.Detail(r.setting)
	}
	return []string{"Advanced " + s.GetTitle() + " settings."}
}

// use puts the service in use. A service that needs a provider account opens Providers first. A service without its API key asks for the
// key first, in a one-step flow that saves the key and the choice only after the user types the key.
func (p *page) use(name string, opened *bool) tea.Cmd {
	s := p.find(name)
	if s == nil {
		return nil
	}
	if !ready(s) && s.GetKey() == "" && s.GetProviderKind() != "" {
		if opened != nil {
			*opened = true
		}
		return p.openAccount(s)
	}
	if ready(s) || s.GetKey() == "" {
		return p.choose(name)
	}
	f := p.kit.Flow(p.hub, "Use "+s.GetTitle())
	return f.Ask("", []cards.Field{keyField(s)}, "Use", func(values map[string]string) tea.Cmd {
		typed := strings.TrimSpace(values["key"])
		p.hub.Busy("Saving...")
		return tui.Call(p.hub, func() (*generatev1.ChooseResponse, error) {
			ctx := p.kit.Env.Ctx
			if _, err := p.settings.Set(ctx, &configv1.SetRequest{Profile: p.profile, Key: s.GetKey(), Value: strconv.Quote(typed)}); err != nil {
				return nil, err
			}
			return p.service.Choose(ctx, &generatev1.ChooseRequest{Profile: p.profile, Kind: p.kind.proto, Service: name})
		}, func(response *generatev1.ChooseResponse) tea.Cmd {
			return tea.Batch(p.hub.Done(response.GetNote()), f.End(), p.load(true, p.changed))
		})
	})
}

// keyField returns a service's API key field, with help that mentions the service and gives the link for getting a key
func keyField(s *generatev1.Service) cards.Field {
	help := "Your " + s.GetTitle() + " API key."
	if link := s.GetLink(); link != "" {
		help += " Get a key at " + link + "."
	}
	return cards.Field{ID: "key", Label: "API key", Kind: cards.FieldSecret, Required: true, Help: help}
}
