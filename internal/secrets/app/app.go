// Package app implements the Secret stores settings screen, store pages, ordering, and shared options.
package app

import (
	"maps"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	secretsconfig "github.com/nickheyer/icebath/v2/internal/secrets/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	secretsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1/secretsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen identifies the secret stores screen and settings area.
const Screen = "secrets"

// OrderOf and VariablesOf are screen arguments for store ordering and mapped store variables.
const (
	OrderOf     = "order"
	VariablesOf = ":variables"
)

// Store defines optional UI customizations for a secret store.
type Store struct {
	// Source is the secret store name.
	Source string
	// Setup runs the store's interactive setup flow, or nil if none is needed.
	Setup func(p *Page, source *secretsv1.Source) tea.Cmd
	// Token runs the store's token replacement flow, or nil if the store has no token.
	Token func(p *Page, source *secretsv1.Source) tea.Cmd
	// Parts lists sub-sections shown on the store page.
	Parts []Part
	// Pickers maps picker keys to item pickers for store settings such as accounts.
	Pickers map[string]tui.Picker
}

// Part identifies a sub-section under a store's settings section.
type Part struct {
	Section, Title string
}

type Registrant interface {
	Stores(conn *connect.Client) []Store
}

type Registry struct {
	registrants []Registrant
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

func (r *Registry) Stores(conn *connect.Client) []Store {
	var stores []Store
	for _, registrant := range r.registrants {
		stores = append(stores, registrant.Stores(conn)...)
	}
	return stores
}

// Stores aggregates Store UI definitions from registrants.
type Stores struct {
	Registry
}

func New() *Stores {
	return &Stores{}
}

type screens struct {
	stores *Stores
}

func Register(host *app.App, stores *Stores) {
	host.Register(screens{stores: stores})
}

func (s screens) Screens(conn *connect.Client) []tui.Screen {
	service := secretsv1connect.NewSecretServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	pickers := map[string]tui.Picker{}
	for _, store := range s.stores.Stores(conn) {
		maps.Copy(pickers, store.Pickers)
	}
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupSecrets,
		Order:   10,
		Title:   "Secret stores",
		Short:   "Load API keys from a password manager or a command",
		Slash:   []string{"secrets"},
		Usage:   "[@profile] [store or words to search]",
		Area:    secretsconfig.Key,
		Pickers: pickers,
		Pages: func(kit *tui.Kit, name string) []tui.Page {
			return storePages(kit, service, s.stores.Stores(conn), name)
		},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, target := profile.Split(argument)
			p := &page{kit: kit, service: service, settings: settings, stores: s.stores.Stores(conn), profile: name}
			return p.open(target)
		},
	}}
}

// Page provides context to store setup and token flows. Done displays a note and reloads store state.
type Page struct {
	Kit     *tui.Kit
	Hub     *cards.Hub
	Profile string
	page    *page
}

// Done displays a notification and reloads store state.
func (p *Page) Done(note string) tea.Cmd {
	return tea.Batch(p.Hub.Done(note), p.page.load(nil))
}

// page manages the Secret stores screen state for a profile.
type page struct {
	kit      *tui.Kit
	service  secretsv1connect.SecretServiceClient
	settings configv1connect.ConfigServiceClient
	stores   []Store
	// profile selects the target profile, or "" for the active profile.
	profile string
	hub     *cards.Hub
	root    *cards.List
	options *configapp.Rows
	views   cards.Watched
	state   *secretsv1.SourcesResponse
	loaded  bool
	err     error
	// opened tracks whether a sub-view was pushed so returning reloads the root list.
	opened bool
	// asked, heard, and told sequence async store loads; told tracks the active reload request.
	asked, heard, told uint64
	// note is the hub busy-indicator ID for the active reload.
	note int
}

// row represents an item in the root Secret stores list.
type row struct {
	source   *secretsv1.Source
	order    bool
	setting  *configv1.Setting
	advanced bool
	cells    []string
}

func (p *page) open(target string) tea.Cmd {
	t := p.kit.Env.Theme
	var shown []row
	p.root = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Secret stores",
		Glyph:   t.Glyphs.Keys,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: configapp.Columns,
		Rows: func() [][]string {
			shown = p.rows()
			cells := make([][]string, len(shown))
			for i, r := range shown {
				cells[i] = p.cells(r)
			}
			return cells
		},
		Group: func(i int) string {
			if shown[i].source != nil {
				return "Stores"
			}
			return "Options"
		},
		Words: func(i int) string {
			if s := shown[i].source; s != nil {
				return s.GetName()
			}
			return ""
		},
		Detail: func(i int) []string { return p.detail(shown[i]) },
		Facts:  func(i int) []render.Fact { return p.options.Facts(shown[i].setting) },
		Empty:  func() string { return tui.Waiting(p.loaded, p.err, "No secret stores yet.") },
		Free:   map[string]bool{"hub.refresh": true},
		OnFocus: func(*cards.List) tea.Cmd {
			if !p.opened || p.hub.Depth() > 0 {
				return nil
			}
			p.opened = false
			return p.load(nil)
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return nil
			}
			if setting := shown[i].setting; setting != nil {
				return p.options.Hints(setting)
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				p.opened = true
				switch r := shown[i]; {
				case r.source != nil:
					return p.storePage(r.source.GetName())
				case r.order:
					return p.orderPage()
				case r.setting != nil:
					return p.options.Change(r.setting)
				}
				if _, _, open := p.areaOptions(); open != nil {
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
			"hub.refresh": func(*cards.List, int) tea.Cmd { return p.reload() },
		},
	})
	p.root.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.root)
	p.hub = hub
	p.options = configapp.NewRows(p.kit, hub, p.settings, p.profile)
	p.watch(p.root)
	return tea.Batch(cmd, p.load(func() tea.Cmd { return p.reach(target) }))
}

// rows builds the rows for the root list.
func (p *page) rows() []row {
	if !p.loaded || p.err != nil {
		return nil
	}
	var rows []row
	for _, source := range p.state.GetSources() {
		rows = append(rows, row{source: source})
	}
	rows = append(rows, row{order: true})
	shown, advanced, _ := p.areaOptions()
	for _, setting := range shown {
		rows = append(rows, row{setting: setting})
	}
	if advanced != nil {
		rows = append(rows, row{advanced: true, cells: advanced})
	}
	return rows
}

// areaOptions returns shared secret settings and an optional advanced-settings row.
func (p *page) areaOptions() (shown []*configv1.Setting, advanced []string, open func() tea.Cmd) {
	everyday, rare := p.options.Own(secretsconfig.Key)
	if cells, open, ok := p.options.OwnAdvanced(secretsconfig.Key); ok {
		return everyday, cells, open
	}
	return append(everyday, rare...), nil, nil
}

func (p *page) cells(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.source != nil:
		return []string{r.source.GetLabel(), "", standing(r.source, t)}
	case r.order:
		return []string{"Order", render.Dim(t.Glyphs.Forward, t), p.orderWords()}
	case r.setting != nil:
		return p.options.Cells(r.setting)
	}
	return r.cells
}

// standing returns a short, color-coded status summary for a store.
func standing(source *secretsv1.Source, t theme.Theme) string {
	switch {
	case !source.GetEnabled():
		return "Off"
	case source.GetNeeds() != "":
		return render.Warm(source.GetNeeds(), t)
	}
	return render.Good("On", t) + " · " + strs.Count(int(source.GetFills()), "variable")
}

// orderWords formats store labels in priority order.
func (p *page) orderWords() string {
	var labels []string
	for _, source := range p.state.GetSources() {
		labels = append(labels, source.GetLabel())
	}
	return strings.Join(labels, ", ")
}

// detail returns description lines for the selected root row.
func (p *page) detail(r row) []string {
	switch {
	case r.source != nil:
		return p.storeAbout(r.source)
	case r.order:
		return []string{"Choose which store to check first when several stores supply the same variable."}
	case r.setting != nil:
		return p.options.Detail(r.setting)
	}
	return nil
}

// storeAbout returns description and missing-prerequisite lines for a store.
func (p *page) storeAbout(source *secretsv1.Source) []string {
	var lines []string
	if info := p.options.Info(source.GetSection()); info != nil {
		lines = append(lines, strs.Full(info.GetDescription()))
	}
	switch lacks := strs.Full(source.GetLacks()); {
	case lacks == "":
	case source.GetEnabled():
		lines = append(lines, render.Warm(lacks, p.kit.Env.Theme))
	default:
		lines = append(lines, render.Dim(lacks, p.kit.Env.Theme))
	}
	return lines
}

// reach navigates to the page identified by target, or filters the root list by target.
func (p *page) reach(target string) tea.Cmd {
	if target = strings.TrimSpace(target); target == "" {
		return nil
	}
	if strings.EqualFold(target, OrderOf) {
		p.opened = true
		return p.orderPage()
	}
	name, part, _ := strings.Cut(target, ":")
	for _, source := range p.state.GetSources() {
		if !strings.EqualFold(source.GetName(), name) && !strings.EqualFold(source.GetLabel(), name) {
			continue
		}
		p.opened = true
		open := p.storePage(source.GetName())
		switch {
		case part == strings.TrimPrefix(VariablesOf, ":"):
			return tea.Batch(open, p.variablesPage(source.GetName()))
		case part != "":
			return tea.Batch(open, p.partPage(source.GetName(), part))
		}
		return open
	}
	p.root.Filter(target)
	return nil
}

// load fetches current store states and refreshes the UI.
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	return p.read(func() (*secretsv1.SourcesResponse, error) {
		return p.service.Sources(p.kit.Env.Ctx, &secretsv1.SourcesRequest{Profile: p.profile})
	}, then)
}

// reload forces a fresh fetch across all stores with a busy indicator.
func (p *page) reload() tea.Cmd {
	p.note = p.hub.Busy("Fetching from all stores...")
	cmd := p.read(func() (*secretsv1.SourcesResponse, error) {
		return p.service.Reload(p.kit.Env.Ctx, &secretsv1.ReloadRequest{Profile: p.profile})
	}, nil)
	p.told = p.asked
	return cmd
}

// read executes a store query asynchronously, discarding out-of-order responses.
func (p *page) read(call func() (*secretsv1.SourcesResponse, error), then func() tea.Cmd) tea.Cmd {
	p.asked++
	at := p.asked
	return tui.Async(func() func() tea.Cmd {
		response, err := call()
		return func() tea.Cmd {
			// Clear the reload busy note once its response arrives, leaving newer notes intact.
			if p.told > 0 && at >= p.told {
				p.told = 0
				p.hub.Over(p.note)
			}
			if at <= p.heard {
				if then == nil || err != nil || !p.loaded || p.err != nil {
					return nil
				}
				return then()
			}
			p.heard = at
			p.loaded, p.err = true, err
			if err == nil {
				p.state = response
			}
			p.refresh()
			if err != nil {
				return p.hub.Fail(lang.Reason(err))
			}
			// Load option rows once stores are ready.
			return p.options.Load(then)
		}
	})
}

// refresh redraws all tracked lists.
func (p *page) refresh() {
	p.views.Refresh()
}

// watch registers view for redraws on store or option updates.
func (p *page) watch(view *cards.List) {
	p.views.Add(view)
	p.options.Watch(view)
}

// find returns the named store from the last loaded state, or nil.
func (p *page) find(name string) *secretsv1.Source {
	for _, source := range p.state.GetSources() {
		if source.GetName() == name {
			return source
		}
	}
	return nil
}

// own returns UI customizations for the named store.
func (p *page) own(name string) Store {
	for _, store := range p.stores {
		if store.Source == name {
			return store
		}
	}
	return Store{Source: name}
}

// change runs a store mutation with a busy indicator, displays its note, and reloads store state before running then.
func (p *page) change(call func() (*secretsv1.ChangeResponse, error), then func() tea.Cmd) tea.Cmd {
	return p.changeWith(call, then, nil)
}

// changeWith runs a store mutation with a busy indicator and invokes failed on the UI loop if the call returns an error.
func (p *page) changeWith(call func() (*secretsv1.ChangeResponse, error), then, failed func() tea.Cmd) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Async(func() func() tea.Cmd {
		response, err := call()
		return func() tea.Cmd {
			if err != nil {
				if failed != nil {
					return tea.Batch(p.hub.Fail(lang.Reason(err)), failed())
				}
				return p.hub.Fail(lang.Reason(err))
			}
			return tea.Batch(p.hub.Done(response.GetNote()), p.load(then))
		}
	})
}

// steps returns the Page context passed to store flows.
func (p *page) steps() *Page {
	return &Page{Kit: p.kit, Hub: p.hub, Profile: p.profile, page: p}
}
