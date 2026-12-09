// Package app draws the Secret stores page in the settings menu. The page lists each store and its state and opens a page per store to turn
// the store on or off, set it up, and see the variables it fills and its options. It also sets the order for checking the stores and the
// options that every store shares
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

// Screen identifies the secret stores screen, which is also the page for the secrets settings area
const Screen = "secrets"

// OrderOf and VariablesOf are screen arguments that open a page inside the screen. OrderOf opens the store order, and a store name followed
// by VariablesOf opens the store variables
const (
	OrderOf     = "order"
	VariablesOf = ":variables"
)

// Store lists the extras that a store adds to its page beyond the parts that every store has
type Store struct {
	// Source is the secret store name
	Source string
	// Setup runs the steps that set the store up as a flow on its page. It is nil when the store has nothing to set up
	Setup func(p *Page, source *secretsv1.Source) tea.Cmd
	// Token replaces the sign-in token for the store and checks the new token before saving it. It is nil when the store has no token
	Token func(p *Page, source *secretsv1.Source) tea.Cmd
	// Parts lists the sections that the store adds under its own section. Each part is a row on the store page that opens the part options
	Parts []Part
	// Pickers maps a kind to the picker for store items that settings identify, such as the store accounts
	Pickers map[string]tui.Picker
}

// Part is a section that a store adds under its own section, and Title is the text that a search matches to find the part page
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

// Stores collects the stores that registrants add to the page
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

// Page is the page where a store runs its own steps: the kit, the hub and the profile. Done shows a note and reads the stores again after a
// step changed a store
type Page struct {
	Kit     *tui.Kit
	Hub     *cards.Hub
	Profile string
	page    *page
}

// Says what was done and reads the stores again
func (p *Page) Done(note string) tea.Cmd {
	return tea.Batch(p.Hub.Done(note), p.page.load(nil))
}

// page is the Secret stores page for one profile and the state that every page inside it reads
type page struct {
	kit      *tui.Kit
	service  secretsv1connect.SecretServiceClient
	settings configv1connect.ConfigServiceClient
	stores   []Store
	// profile selects the profile for the shown stores. Empty selects the profile in use
	profile string
	hub     *cards.Hub
	root    *cards.List
	options *configapp.Rows
	views   cards.Watched
	state   *secretsv1.SourcesResponse
	loaded  bool
	err     error
	// A view was opened over the first view, which reads again once it is back on top
	opened bool
	// asked counts the store reads requested so far. heard is the read number for the last answer taken, and told is the read number for
	// the refetch that the hub marks with a busy note. told is zero when no refetch is waiting
	asked, heard, told uint64
	// note is the number of the busy note that a refetch shows until told answers
	note int
}

// row is a row in the first view: a store, the store order, an option, or the advanced options row with its cells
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

// rows lists the rows in the first view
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

// areaOptions returns the options that every store shares, the cells for the advanced options row and the function that opens that row.
// When there are only a few advanced options, it lists them with the others and returns nil cells and a nil open function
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

// standing returns the store state in a few words, colored by that state: On with the number of variables that the store fills, Off, or the
// requirement that the store needs
func standing(source *secretsv1.Source, t theme.Theme) string {
	switch {
	case !source.GetEnabled():
		return "Off"
	case source.GetNeeds() != "":
		return render.Warm(source.GetNeeds(), t)
	}
	return render.Good("On", t) + " · " + strs.Count(int(source.GetFills()), "variable")
}

// The stores in the order they are asked, by name
func (p *page) orderWords() string {
	var labels []string
	for _, source := range p.state.GetSources() {
		labels = append(labels, source.GetLabel())
	}
	return strings.Join(labels, ", ")
}

// detail returns the lines under the rows that describe the current row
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

// storeAbout returns the store description for the lines under its row, then the requirements that the store lacks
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

// reach opens the page that the target identifies: the store order, the variables for a store, a store page or a store part page. Any other
// target filters the stores by its words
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

// Reads the stores, then the option rows, then draws every list again and runs then
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	return p.read(func() (*secretsv1.SourcesResponse, error) {
		return p.service.Sources(p.kit.Env.Ctx, &secretsv1.SourcesRequest{Profile: p.profile})
	}, then)
}

// reload fetches from every store again with a busy note on the hub until the stores answer, then reads them
func (p *page) reload() tea.Cmd {
	p.note = p.hub.Busy("Fetching from every store again...")
	cmd := p.read(func() (*secretsv1.SourcesResponse, error) {
		return p.service.Reload(p.kit.Env.Ctx, &secretsv1.ReloadRequest{Profile: p.profile})
	}, nil)
	p.told = p.asked
	return cmd
}

// read reads the stores with call and shows each answer when it arrives, then reads the option rows, draws every list again and runs then.
// An answer that arrives after the answer to a later read is dropped, but then still runs once the stores are loaded
func (p *page) read(call func() (*secretsv1.SourcesResponse, error), then func() tea.Cmd) tea.Cmd {
	p.asked++
	at := p.asked
	return tui.Async(func() func() tea.Cmd {
		response, err := call()
		return func() tea.Cmd {
			// A refetch's busy note ends when it answers, and a note for other work started in the meantime stays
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
			// The option rows join the stores once they are read. The rows themselves show a failure to read them under the view
			return p.options.Load(then)
		}
	})
}

// Draws every list of the page again
func (p *page) refresh() {
	p.views.Refresh()
}

// Keeps a list among those drawn again on every read
func (p *page) watch(view *cards.List) {
	p.views.Add(view)
	p.options.Watch(view)
}

// find returns the store with the name from the last read, or nil when that store is gone
func (p *page) find(name string) *secretsv1.Source {
	for _, source := range p.state.GetSources() {
		if source.GetName() == name {
			return source
		}
	}
	return nil
}

// own returns the extras that the named store adds, or a Store with only the name when the store adds nothing
func (p *page) own(name string) Store {
	for _, store := range p.stores {
		if store.Source == name {
			return store
		}
	}
	return Store{Source: name}
}

// change runs a store change with a busy note on the hub, then shows the result note and reads the stores again
func (p *page) change(call func() (*secretsv1.ChangeResponse, error), then func() tea.Cmd) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, call, func(response *secretsv1.ChangeResponse) tea.Cmd {
		cmds := []tea.Cmd{p.hub.Done(response.GetNote()), p.load(nil)}
		if then != nil {
			cmds = append(cmds, then())
		}
		return tea.Batch(cmds...)
	})
}

// steps returns the Page that runs the store steps
func (p *page) steps() *Page {
	return &Page{Kit: p.kit, Hub: p.hub, Profile: p.profile, page: p}
}
