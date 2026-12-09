package app

import (
	"cmp"
	"slices"
	"strings"
	"sync"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// pickers returns the pickers that the providers screen owns and every other screen opens through the kit: a model with its provider,
// a provider, and a provider account. Settings asks for the shown value and the beside keys on every row read, so the pickers compute
// them once per value and key and look them up afterwards
func pickers(service providerv1connect.ProviderServiceClient, kept *names, read func(kit *tui.Kit, profile string) tea.Cmd) map[string]tui.Picker {
	beside := func(key string) []string { return besideKeys.get(key) }
	return map[string]tui.Picker{
		providerconfig.PickModel: {
			Open: func(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
				return (&picker{kit: kit, service: service, ask: ask, hub: hub, names: kept}).open()
			},
			Beside: beside,
			Shown:  func(ask tui.Ask) string { return shownModel(kept, ask) },
		},
		providerconfig.PickProvider: {
			Open: func(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd { return pickProvider(kit, service, hub, ask) },
			Shown: func(ask tui.Ask) string {
				id := value(ask, ask.Key, providerconfig.AskProvider)
				if id == "" {
					return ""
				}
				shown, _ := kept.of(ask.Profile, id)
				return shown
			},
		},
		providerconfig.PickAccount: {
			Open:   func(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd { return pickAccount(kit, service, hub, ask) },
			Beside: beside,
		},
	}
}

// memoKept is the maximum number of answers in a memo. A full memo drops every answer, so it never grows without limit
const memoKept = 4096

// memo caches the answers from a function that depends only on its key. It computes each answer on the first request and looks it up
// after that
type memo[K comparable, V any] struct {
	mu   sync.Mutex
	kept map[K]V
	of   func(K) V
}

// Answer for the key, worked out the first time and kept
func (m *memo[K, V]) get(key K) V {
	m.mu.Lock()
	known, ok := m.kept[key]
	m.mu.Unlock()
	if ok {
		return known
	}
	made := m.of(key)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.kept == nil || len(m.kept) >= memoKept {
		m.kept = map[K]V{}
	}
	m.kept[key] = made
	return made
}

var (
	// decoded caches decoded YAML values: the string in each value, or an empty string when the value has no string
	decoded = &memo[string, string]{of: decode}
	// owners maps each single-provider setting key to the provider that owns it
	owners = &memo[string, string]{of: providerconfig.Owner}
	// besides maps each model or account key to the provider key kept beside it
	besides = &memo[string, string]{of: providerconfig.Beside}
	// besideKeys maps each setting key to the keys that a picker keeps beside it, which form one choice with the setting
	besideKeys = &memo[string, []string]{of: func(key string) []string {
		if other := besides.get(key); other != "" {
			return []string{other}
		}
		return nil
	}}
)

// decode returns the string in a YAML value, or an empty string when the value has no string
func decode(text string) string {
	var value any
	if yaml.Unmarshal([]byte(text), &value) != nil {
		return ""
	}
	held, _ := value.(string)
	return held
}

// held returns the YAML value in the ask under key, otherwise under own, the key that a screen asking for itself uses
func held(ask tui.Ask, key, own string) string {
	text, ok := ask.Values[key]
	if key == "" || !ok {
		text = ask.Values[own]
	}
	return text
}

// value returns the decoded text in the ask under key, otherwise under own, the key that a screen asking for itself uses
func value(ask tui.Ask, key, own string) string {
	return decoded.get(held(ask, key, own))
}

// owner returns the provider for the model or account in the ask: the provider that owns the setting key, then the provider kept beside
// the key, then the provider that a screen asking for itself passes
func owner(ask tui.Ask) string {
	if id := owners.get(ask.Key); id != "" {
		return id
	}
	return value(ask, besides.get(ask.Key), providerconfig.AskProvider)
}

// shownModel returns the picked model and its provider in row form, model · provider, or only the model for a single-provider setting.
// It returns an empty string while no model is picked, so the setting keeps its own text
func shownModel(kept *names, ask tui.Ask) string {
	// Each model list item includes its provider, written as provider:model, where the part before the colon is a profile provider. A
	// model with a colon in its ID, such as model-a:large, stays one model
	if ask.Item {
		id, model := providerconfig.Split(decoded.get(held(ask, ask.Key, "")), func(id string) bool { return kept.has(ask.Profile, id) })
		if id == "" {
			return model
		}
		shown, _ := kept.of(ask.Profile, id)
		return model + " · " + cmp.Or(shown, id)
	}
	model := value(ask, ask.Key, providerconfig.AskModel)
	if model == "" || owners.get(ask.Key) != "" {
		return model
	}
	id := owner(ask)
	if id == "" {
		return model
	}
	shown, _ := kept.of(ask.Profile, id)
	return model + " · " + shown
}

// paired reports whether a model list item refers to the provider model in the Pair format, without building the item text
func paired(item, provider, model string) bool {
	if provider == "" {
		return item == model
	}
	return len(item) == len(provider)+1+len(model) && strings.HasPrefix(item, provider) && item[len(provider)] == ':' &&
		strings.HasSuffix(item, model)
}

// values returns the YAML values that a pick passes back: the model under the setting key and its provider beside it, or both under the
// keys for a screen asking for itself, or one model list item as provider:model. The effort is included when the ask requests an effort
func (p *picker) values(row *offer, effort string) map[string]string {
	quote := func(text string) string {
		encoded, _ := yaml.Marshal(text)
		return strings.TrimSpace(string(encoded))
	}
	out := map[string]string{}
	switch {
	case p.ask.Key == "":
		out[providerconfig.AskProvider], out[providerconfig.AskModel] = quote(row.provider.GetName()), quote(row.model)
	case p.ask.Item:
		out[p.ask.Key] = quote(providerconfig.Pair(row.provider.GetName(), row.model))
	case providerconfig.Owner(p.ask.Key) != "":
		out[p.ask.Key] = quote(row.model)
	default:
		out[p.ask.Key] = quote(row.model)
		if beside := providerconfig.Beside(p.ask.Key); beside != "" {
			out[beside] = quote(row.provider.GetName())
		}
	}
	if p.efforts {
		out[providerconfig.AskEffort] = quote(effort)
	}
	return out
}

// offer is one list row. The picker makes it once and keeps it while later rows go before or after it
type offer struct {
	provider *providerv1.Provider
	model    string
	// detail has the known model details, or nil when nothing is known
	detail *providerv1.Model
	// typed marks the row that asks for a provider model name, and why has the reason when the provider has no model list
	typed bool
	why   string
	// fetching marks the row a new provider shows while a refresh reads its models.
	fetching bool
	// off marks the row of a provider turned off, which the ask names and which lists no models until it is turned on
	off bool
	// adds marks the row that adds a provider for a kind in the ask list, while the profile has no such provider. addsOf is that kind, or
	// nil when the ask lists something other than a kind, and then the row opens the providers screen
	adds   bool
	addsOf *providerv1.Spec
	// lines and look cache the detail lines under the list for this row and their theme, and words caches the lowercase search words for
	// the row. said and worded report whether each cache is filled
	lines  []string
	look   theme.ID
	said   bool
	words  string
	worded bool
}

// picker is the single model list: every model from every ready provider, grouped under the provider display name and searched by
// typing. A ready provider with unreadable models shows the reason and the row that asks for a model name. A single-provider setting
// lists only the models from that provider
type picker struct {
	kit     *tui.Kit
	service providerv1connect.ProviderServiceClient
	ask     tui.Ask
	names   *names
	hub     *cards.Hub
	// The hub is the picker's own dialog
	own  bool
	list *cards.List
	// Rows in the order the list shows them
	rows []*offer
	// providers has the profile providers from the last reading, and shown maps each provider name to its display name in the list
	providers []*providerv1.Provider
	shown     map[string]string
	// failed lists, in order, the provider names with models that could not be read
	failed []string
	// reading is the number of the busy note that counts the providers with models still being read, and readingText is its text
	reading     int
	readingText string
	// asked counts the started model readings for the providers or for the kind to add, and pending counts the readings without an answer
	asked, pending int
	// early counts the providers whose rows stand in, from what was kept for them, while their own lists are read
	early  int
	loaded bool
	// kept is true while an earlier reading's rows show, which a refresh replaces one provider at a time.
	kept bool
	err  error
	// efforts reports whether the picker asks for a reasoning effort before it passes the pick back
	efforts bool
	// of has the provider kinds or provider names from the ask Of field, and the list shows only models from those providers. When the
	// field is empty, the list shows every provider
	of []string
	// gen counts the model readings, so the picker drops answers from an earlier reading
	gen int
	// placed is the row that the list last selected on its own, so the picker can distinguish it from a row that the user selects
	// afterwards
	placed *offer
	// picked is the current model pick, written as provider:model for a list item, and using is the provider for the ask. Each is empty
	// when unset
	picked, using string
	// adder is the row that adds a provider for the kind in the ask, or nil while the list has no such row
	adder *offer
	// alone is the one provider whose every model the picker lists with the row that asks for a model name, empty for every other ask
	alone string
	// version counts the row changes so far. cells, made and madeOK cache the last built cells and the inputs that built them
	version uint64
	cells   [][]string
	made    cellsKey
	madeOK  bool
	// priced and laid cache which prices the rows have and the columns laid out for them
	priced pricedRows
	laid   laidColumns
}

// pricedRows records, for one row version, whether any model row has a price for a million tokens and whether any has a cache read price
type pricedRows struct {
	version     uint64
	ok          bool
	any, cached bool
}

// laidColumns records the columns built for the prices the rows have and for a search
type laidColumns struct {
	ok                    bool
	priced, cached, found bool
	cols                  []render.Column
}

// cellsKey records the inputs that built the row cells: the row version, the theme, whether a search shows the provider for each row,
// and whether the rows are visible
type cellsKey struct {
	version      uint64
	look         theme.ID
	found, shows bool
}

// held returns the selected row, or nil when no row is selected
func (p *picker) held() *offer {
	if i := p.list.Index(); i >= 0 && i < len(p.rows) {
		return p.rows[i]
	}
	return nil
}

// place draws the changed rows again and keeps the same row selected: the held row that the user selected or searched, wherever the new
// rows put it. Until the user moves the selection, the current pick stays selected
func (p *picker) place(held *offer) {
	p.list.Refresh()
	at := -1
	if !p.list.Filtered() && (held == nil || held == p.placed) {
		at = slices.IndexFunc(p.rows, p.current)
	}
	if at < 0 && held != nil {
		at = slices.Index(p.rows, held)
	}
	if at >= 0 {
		p.list.Select(at)
	}
	p.placed = p.held()
}

const pickerContext = "providers.model"

var pickerKeys = []keys.Action{
	// A list to pick from types into its filter, which uses ctrl+d
	{ID: "providers.model.logins", Context: pickerContext, Label: "accounts", Doc: "Show your accounts for the highlighted model's provider",
		Default: []string{"ctrl+o"}},
}

// modelColumns lay out the model rows before any row is read: the mark for the model in use, the model and its context window
var modelColumns = []render.Column{{}, {Flex: 1}, {Right: true}}

// priceUnit titles the column after the prices, which says what the prices count
const priceUnit = "$/Mtok"

// columns returns the model row columns: the price columns under titles while any row has a price, and the provider last during a search
func (p *picker) columns(found bool) []render.Column {
	priced, cached := p.pricing()
	if p.laid.ok && p.laid.priced == priced && p.laid.cached == cached && p.laid.found == found {
		return p.laid.cols
	}
	cols := slices.Clone(modelColumns)
	if priced {
		cols = append(cols, render.Column{Title: "In", Right: true}, render.Column{Title: "Out", Right: true})
		if cached {
			cols = append(cols, render.Column{Title: "Cache", Right: true})
		}
		if !found {
			cols = append(cols, render.Column{Title: priceUnit, Rank: -1})
		}
	}
	if found {
		cols = append(cols, render.Column{})
	}
	p.laid = laidColumns{ok: true, priced: priced, cached: cached, found: found, cols: cols}
	return cols
}

// pricing reports whether any model row has a price and whether any has a cache read price, once for each change of the rows
func (p *picker) pricing() (priced, cached bool) {
	if !p.priced.ok || p.priced.version != p.version {
		p.priced = pricedRows{version: p.version, ok: true}
		for _, row := range p.rows {
			if !row.listed() {
				continue
			}
			in, out, cache := priceCells(row.detail)
			p.priced.any = p.priced.any || in != "" || out != "" || cache != ""
			p.priced.cached = p.priced.cached || cache != ""
		}
	}
	return p.priced.any, p.priced.cached
}

// priceCells returns a model's input, output and cache read prices for a million tokens, each empty when it is not known
func priceCells(detail *providerv1.Model) (in, out, cache string) {
	return models.PerMillion(detail.GetInputPrice()), models.PerMillion(detail.GetOutputPrice()), models.PerMillion(detail.GetCacheReadPrice())
}

// Whether the row is a model, rather than a row that adds a provider, asks for a name, waits for a list or says it is turned off
func (o *offer) listed() bool {
	return !o.adds && !o.typed && !o.fetching && !o.off
}

// open opens the list over the hub, or in its own dialog when no hub is given, and shows a reading note until the first models arrive
func (p *picker) open() tea.Cmd {
	t := p.kit.Env.Theme
	_, p.efforts = p.ask.Values[providerconfig.AskEffort]
	p.of = providerconfig.Of(p.ask.Of)
	p.picked, p.using = value(p.ask, p.ask.Key, providerconfig.AskModel), owner(p.ask)
	if p.ask.Item {
		p.picked = value(p.ask, p.ask.Key, "")
	}
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   cmp.Or(p.ask.Title, "Model"),
		Glyph:   t.Glyphs.Models,
		Key:     "model",
		Context: cards.HubContext,
		Shared:  []string{pickerContext},
		Primary: "hub.use",
		Pick:    true,
		OnFocus: func(*cards.List) tea.Cmd { return p.read(true) },
		Intro:   func() []string { return p.ask.Intro },
		Columns: modelColumns,
		Layout:  func() []render.Column { return p.columns(p.list.Query() != "") },
		// Rows rebuilds the cells only when the rows, the theme, the search state or the row visibility changes, and returns the same cells
		// otherwise. The list treats the same cells as unchanged
		Rows: func() [][]string {
			key := cellsKey{version: p.version, look: p.kit.Env.Theme.ID(), found: p.list.Query() != "", shows: p.visible()}
			if !p.madeOK || p.made != key {
				p.cells, p.made, p.madeOK = p.makeCells(key.found, key.shows), key, true
			}
			return p.cells
		},
		Group: func(i int) string {
			if row := p.rows[i]; !row.adds {
				return p.named(row.provider)
			}
			return ""
		},
		Words:  func(i int) string { return p.words(p.rows[i]) },
		Detail: func(i int) []string { return p.lines(p.rows[i]) },
		Facts:  func(i int) []render.Fact { return p.facts(p.rows[i]) },
		Empty: func() string {
			return tui.Waiting(p.visible(), p.err, "No model providers connected yet. Press Enter to add a provider.")
		},
		Free: map[string]bool{"hub.add": true, "hub.refresh": true, "providers.model.logins": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(p.rows) {
				return []wm.Hint{{Action: "hub.add", Label: "add"}, {Action: "hub.refresh", Label: "refresh"}}
			}
			more := []wm.Hint{{Action: "hub.add", Label: "add"}, {Action: "hub.refresh", Label: "refresh"}, {Action: "providers.model.logins"}}
			verb := cmp.Or(strings.ToLower(p.ask.Verb), "choose")
			switch row := p.rows[i]; {
			case row.adds:
				return []wm.Hint{{Action: "hub.use", Label: "add"}}
			case row.off:
				return []wm.Hint{{Action: "hub.use", Label: "open"}}
			case row.fetching:
				return more
			case row.typed:
				verb = "type name"
			case p.efforts && p.effortful(row):
				verb = "next"
			}
			return append([]wm.Hint{{Action: "hub.use", Label: verb}}, more...)
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				row := p.rows[i]
				switch {
				case row.fetching:
					return nil
				case row.adds:
					return p.addKind(row)
				case row.off:
					// The provider's page has the Enabled option that turns it on
					return p.kit.Open(Screen, profile.Join(p.ask.Profile, LoginsOf+row.provider.GetName()))
				case row.typed:
					return p.typing(row)
				case p.efforts && p.effortful(row):
					return p.hub.Push(p.effortList(row))
				}
				return p.guard(row, p.values(row, ""), p.done)
			},
			"hub.add": func(*cards.List, int) tea.Cmd {
				if spec := p.lacking(); spec != nil {
					return p.addKind(&offer{adds: true, addsOf: spec})
				}
				return p.kit.Open(Screen, profile.Join(p.ask.Profile, ""))
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return p.read(true) },
			"providers.model.logins": func(_ *cards.List, i int) tea.Cmd {
				name := owner(p.ask)
				if i >= 0 && i < len(p.rows) && p.rows[i].provider != nil {
					name = p.rows[i].provider.GetName()
				}
				if name == "" {
					return p.kit.Open(Screen, profile.Join(p.ask.Profile, ""))
				}
				return p.kit.Open(Screen, profile.Join(p.ask.Profile, LoginsOf+name))
			},
		},
	})
	p.list.ToggleDetail()
	var shown tea.Cmd
	if p.hub == nil {
		p.hub, p.own = p.kit.Hub("model", p.list), true
		p.hub.Stick()
		shown = p.kit.WM.ShowOverlay(p.hub)
	} else {
		shown = p.hub.Push(p.list)
	}
	p.kit.Emptying(p.hub, p.list, p.ask, p.picked)
	return tea.Batch(shown, p.read(false))
}

// visible reports whether the rows show: after the providers are read and either the first provider models arrived, rows kept for a
// provider stand in, no reading is pending, the earlier rows are kept, or the reading failed. Until then the list shows a reading note
// beside a spinner
func (p *picker) visible() bool {
	return p.loaded && (p.kept || p.err != nil || p.pending == 0 || p.pending < p.asked || p.early > 0)
}

// makeCells returns the cells for every row in the columns the rows lay out, with the provider name last while a search drops the
// headings. It returns nil while the rows are hidden
func (p *picker) makeCells(found, shows bool) [][]string {
	if !shows {
		return nil
	}
	t := p.kit.Env.Theme
	on, off, forward := p.kit.Mark(true, true), p.kit.Mark(true, false), render.Dim(t.Glyphs.Forward, t)
	typed := render.Dim("Other model", t)
	width := len(p.columns(found))
	priced, cached := p.pricing()
	// Places of the price cells and of the provider in a row, -1 for a column the rows don't have
	in, out, cache, by := -1, -1, -1, -1
	if priced {
		in, out = 3, 4
		if cached {
			cache = 5
		}
	}
	if found {
		by = width - 1
	}
	// providers caches the dimmed provider name for search results, built once per provider
	providers := map[string]string{}
	cells := make([][]string, len(p.rows))
	for i, row := range p.rows {
		cell := make([]string, width)
		switch {
		case row.adds:
			cell[1] = p.addWords(row) + "  " + forward
		case row.off:
			cell[1] = render.Dim(offWord, t) + "  " + forward
		case row.typed:
			cell[0], cell[1] = off, typed
		case row.fetching:
			cell[1] = render.Dim("Fetching the models...", t)
		default:
			cell[0], cell[1] = off, row.model
			if p.current(row) {
				cell[0] = on
			}
			if note := row.detail.GetNote(); note != "" {
				cell[1] += " " + render.Dim(note, t)
			}
			if tokens := models.Tokens(row.detail.GetContext()); tokens != "" {
				cell[2] = render.Dim(tokens+" context", t)
			}
			if priced {
				input, output, read := priceCells(row.detail)
				cell[in], cell[out] = input, output
				if cache >= 0 {
					cell[cache] = read
				}
			}
		}
		if by >= 0 && row.provider != nil {
			name, ok := providers[row.provider.GetName()]
			if !ok {
				name = render.Dim(p.named(row.provider), t)
				providers[row.provider.GetName()] = name
			}
			cell[by] = name
		}
		cells[i] = cell
	}
	return cells
}

// Lines under the list about the row, said once for each look
func (p *picker) lines(row *offer) []string {
	if look := p.kit.Env.Theme.ID(); !row.said || row.look != look {
		row.lines, row.look, row.said = p.detail(row), look, true
	}
	return row.lines
}

// words returns the lowercase search words for the row besides its cells, built once
func (p *picker) words(row *offer) string {
	if row.worded {
		return row.words
	}
	var words string
	switch {
	case row.adds:
		words = p.addWords(row)
	default:
		said := []string{row.provider.GetDisplayName(), row.provider.GetName(), row.detail.GetAbilities(), row.detail.GetNote()}
		switch {
		case row.typed:
			said = append(said, "type model name")
		case row.off:
			said = append(said, "turned off")
		}
		words = strings.Join(said, " ")
	}
	row.words, row.worded = strings.ToLower(words), true
	return row.words
}

// done passes the values back and closes the list: the picker dialog when the picker owns it, otherwise the list over the hub
func (p *picker) done(values map[string]string) tea.Cmd {
	if p.own {
		return tea.Batch(p.hub.Leave(), p.ask.Done(values))
	}
	return tea.Batch(p.hub.Close(p.list), p.ask.Done(values))
}

// Whether the row is the model picked now
func (p *picker) current(row *offer) bool {
	if !row.listed() {
		return false
	}
	if p.ask.Item {
		return paired(p.picked, row.provider.GetName(), row.model)
	}
	return p.picked == row.model && (p.using == "" || p.using == row.provider.GetName())
}

// read reads the profile's providers and each ready provider's models.
// A setting that names one provider reads that provider alone.
// The first reading starts empty, and the list says it reads until rows come.
// Fresh asks each provider for its list now and keeps the shown rows.
// Each provider's rows are then replaced in place when its list comes.
func (p *picker) read(fresh bool) tea.Cmd {
	again := fresh && p.loaded && p.err == nil
	if !again {
		p.rows, p.providers, p.shown, p.failed, p.loaded, p.err, p.placed, p.adder = nil, nil, nil, nil, false, nil, nil, nil
	}
	p.kept = again
	p.asked, p.pending, p.early = 0, 0, 0
	p.gen++
	p.version++
	gen := p.gen
	p.list.Refresh()
	only := cmp.Or(owners.get(p.ask.Key), p.alone)
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.List(p.kit.Env.Ctx, &providerv1.ListRequest{Profile: p.ask.Profile})
		return func() tea.Cmd {
			if gen != p.gen {
				return nil
			}
			if again && err != nil {
				// The shown rows stay, and a toast says why the providers could not be read
				p.err = err
				p.version++
				p.list.Refresh()
				return p.hub.Fail("Your providers could not be read. " + lang.Reason(err))
			}
			p.err, p.loaded, p.providers = err, true, response.GetProviders()
			p.shown = shownNames(p.providers)
			if err == nil {
				p.names.keep(p.ask.Profile, p.providers)
			}
			held := p.held()
			// A list of every provider leaves out the providers turned off, and one the ask names shows it is turned off
			var reading, off []*providerv1.Provider
			for _, entry := range p.providers {
				switch {
				case only != "" && entry.GetName() != only:
				case len(p.of) > 0 && !p.lists(entry):
				case (only != "" || len(p.of) > 0) && entry.GetDisabled():
					off = append(off, entry)
				case only != "" || len(p.of) > 0 || Ready(entry) && !entry.GetHidden() && !entry.GetDisabled():
					reading = append(reading, entry)
				}
			}
			if again {
				p.keepOnly(slices.Concat(reading, off))
			}
			p.version++
			// A setting of the one provider turned off still takes a model name typed for it
			for _, entry := range off {
				block := []*offer{{provider: entry, off: true}}
				if only != "" {
					block = append(block, &offer{provider: entry, typed: true})
				}
				held = p.replace(entry, block, held)
			}
			// A list over many providers shows at once what each kept, and the providers are read behind it
			how := askListed
			switch {
			case fresh:
				how = askFresh
			case len(reading) > 1:
				how = askKept
			}
			var cmds []tea.Cmd
			for _, entry := range reading {
				p.asked++
				p.pending++
				// A new provider shows one row while its models are read.
				if again && !slices.ContainsFunc(p.rows, func(row *offer) bool { return row.provider.GetName() == entry.GetName() }) {
					p.insert(entry, []*offer{{provider: entry, fetching: true}})
				}
				cmds = append(cmds, p.load(entry, gen, how))
			}
			// The profile has no provider for the kinds or names in the ask, so a single row offers to add such a provider
			if err == nil && len(p.of) > 0 && p.pending == 0 && len(off) == 0 {
				p.asked++
				p.pending++
				cmds = append(cmds, p.offerAdding(gen))
			}
			p.place(held)
			cmds = append(cmds, p.progress())
			if err != nil {
				cmds = append(cmds, p.hub.Fail("Your providers could not be read. "+lang.Reason(err)))
			}
			return tea.Batch(cmds...)
		}
	})
}

// progress shows a busy note in the foot that counts the providers with models still being read after some rows show, and ends the note
// when every provider answered. Then one toast for the full reading lists the providers with models that could not be read.
func (p *picker) progress() tea.Cmd {
	if p.visible() && p.pending > 0 && !p.kept {
		if text := "Reading models from " + strs.Count(p.pending, "more provider") + "..."; p.reading == 0 || text != p.readingText {
			p.reading, p.readingText = p.hub.Busy(text), text
		}
		return nil
	}
	if p.reading != 0 {
		p.hub.Over(p.reading)
		p.reading, p.readingText = 0, ""
	}
	if p.pending == 0 && len(p.failed) > 0 {
		return p.hub.Fail("Models from " + strs.And(p.failed) + " could not be read.")
	}
	return nil
}

// keepOnly removes the add row and every dropped provider's rows.
// The refresh makes the add row again.
func (p *picker) keepOnly(reading []*providerv1.Provider) {
	p.rows = slices.DeleteFunc(p.rows, func(row *offer) bool {
		if row.adds {
			return true
		}
		return row.provider != nil && !slices.ContainsFunc(reading, func(entry *providerv1.Provider) bool { return entry.GetName() == row.provider.GetName() })
	})
	p.adder = nil
	p.failed = slices.DeleteFunc(p.failed, func(name string) bool {
		return !slices.ContainsFunc(reading, func(entry *providerv1.Provider) bool { return p.named(entry) == name })
	})
}

// replace puts a provider's new rows where its old rows are, or among the rest.
// That provider's selected row becomes its new row for the same model, or nil.
func (p *picker) replace(entry *providerv1.Provider, block []*offer, held *offer) *offer {
	name := entry.GetName()
	ours := func(row *offer) bool { return row.provider != nil && row.provider.GetName() == name }
	if held != nil && ours(held) {
		at := slices.IndexFunc(block, func(row *offer) bool { return row.model == held.model && row.typed == held.typed })
		held = nil
		if at >= 0 {
			held = block[at]
		}
	}
	at := slices.IndexFunc(p.rows, ours)
	if at < 0 {
		p.insert(entry, block)
		return held
	}
	end := at
	for end < len(p.rows) && ours(p.rows[end]) {
		end++
	}
	p.rows = slices.Replace(p.rows, at, end, block...)
	p.version++
	return held
}

// shownNames maps each provider name to its list label: the display name, followed by the profile provider name when another listed
// provider has the same display name
func shownNames(providers []*providerv1.Provider) map[string]string {
	same := make(map[string]int, len(providers))
	for _, entry := range providers {
		same[entry.GetDisplayName()]++
	}
	shown := make(map[string]string, len(providers))
	for _, entry := range providers {
		name := entry.GetDisplayName()
		if same[name] > 1 {
			name += " · " + entry.GetName()
		}
		shown[entry.GetName()] = name
	}
	return shown
}

// typing asks for a model name from the row provider, then passes the typed model back
func (p *picker) typing(row *offer) tea.Cmd {
	name := p.named(row.provider)
	field := cards.Field{Label: "Model", Help: "Enter the exact model ID used by " + name + ".",
		Check: func(value string) string {
			if strings.ContainsFunc(strings.TrimSpace(value), unicode.IsSpace) {
				return "Type the name without spaces."
			}
			return ""
		}}
	return p.kit.Ask(p.hub, name+" model", field, "Choose", func(model string) tea.Cmd {
		typed := &offer{provider: row.provider, model: model}
		if p.efforts {
			return p.hub.Push(p.effortList(typed))
		}
		return p.guard(typed, p.values(typed, ""), p.done)
	})
}

// named returns the list label for a provider: the display name, followed by the profile provider name when another listed provider has
// the same display name
func (p *picker) named(entry *providerv1.Provider) string {
	if shown, ok := p.shown[entry.GetName()]; ok {
		return shown
	}
	return entry.GetDisplayName()
}

// effortful reports whether the picker asks for a reasoning effort for the model: every model except a model known to lack reasoning
func (p *picker) effortful(row *offer) bool {
	return row.detail == nil || row.detail.Reasoning == nil || row.detail.GetReasoning()
}

// detail returns the detail lines for the highlighted row: why the profile lacks the provider on the add row, and why the provider has no
// model list on the row that asks for a model name. Its facts follow.
func (p *picker) detail(row *offer) []string {
	switch {
	case row.adds:
		return []string{p.lack()}
	case row.off:
		return []string{p.named(row.provider) + " is turned off. Open its page to turn it on and pick from its models."}
	case row.typed && row.why != "":
		return []string{render.Warm(row.why, p.kit.Env.Theme)}
	}
	return nil
}

// facts returns a model row's labeled values: the model's facts, the same as on its provider's models page, and the account it runs on.
func (p *picker) facts(row *offer) []render.Fact {
	if !row.listed() {
		return nil
	}
	account := ""
	if using := row.provider.GetUsing(); using != "" {
		account = provider.AccountTitle(row.provider, using)
	}
	return append(modelFacts(row.detail), render.Fact{Label: "Account", Value: account})
}

// effortList is the second pick step: the reasoning effort for the model, with the effort in use marked, reasoning off when the model
// allows that, and a Keep row that leaves the effort unchanged. Going back returns to the models
func (p *picker) effortList(row *offer) *cards.List {
	t := p.kit.Env.Theme
	type level struct{ title, value, about string }
	offered := row.detail.GetEfforts()
	if len(offered) == 0 {
		offered = provider.Efforts
	}
	var levels []level
	for _, effort := range offered {
		if effort != "none" {
			levels = append(levels, level{provider.EffortTitle(effort), effort, ""})
		}
	}
	if !row.detail.GetMandatoryReasoning() {
		levels = append(levels, level{provider.EffortTitle("none"), "none", "Answers without thinking first"})
	}
	now := value(p.ask, providerconfig.AskEffort, providerconfig.AskEffort)
	keep := ""
	if now != "" {
		keep = provider.EffortTitle(now)
	}
	levels = append(levels, level{"Keep", "", keep})
	inUse := slices.IndexFunc(levels, func(l level) bool { return l.value != "" && l.value == now })
	if inUse < 0 {
		inUse = len(levels) - 1
	}
	var efforts *cards.List
	efforts = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Reasoning effort",
		Glyph:   t.Glyphs.Models,
		Key:     "model:effort",
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Columns: []render.Column{{}, {Rank: render.Stays}, {Flex: 1}},
		Rows: func() [][]string {
			rows := make([][]string, len(levels))
			for i, l := range levels {
				rows[i] = []string{p.kit.Mark(true, i == inUse), l.title, render.Dim(l.about, t)}
			}
			return rows
		},
		Detail: func(i int) []string {
			if efforts.Shows(2) || levels[i].about == "" {
				return nil
			}
			return []string{levels[i].about}
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: "choose"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				return p.guard(row, p.values(row, levels[i].value), func(values map[string]string) tea.Cmd {
					if p.own {
						return tea.Batch(p.hub.Leave(), p.ask.Done(values))
					}
					return tea.Batch(p.hub.Close(efforts), p.hub.Close(p.list), p.ask.Done(values))
				})
			},
		},
	})
	efforts.ToggleDetail()
	efforts.Refresh()
	efforts.Select(inUse)
	return efforts
}

// asking is how the picker asks a provider for its models
type asking int

const (
	// askListed reads the listing the provider keeps, and the provider when none is kept
	askListed asking = iota
	// askFresh reads the provider's list again now
	askFresh
	// askKept reads only what is kept, at once, and the provider is read behind it
	askKept
	// askAfter reads the listing after a kept answer that stood in for it
	askAfter
)

// load adds the provider models: the models picked for the model list, or every listed model for a single-provider setting or when no
// model is picked. The model in use comes first, then the default model, and the rest follow by name. Then comes the row that asks for a
// model name when the provider has no list, runs on a local server or the picker lists it alone, and that row shows why the list is
// missing. The picker builds and sorts the rows off the UI thread and inserts them among the other provider rows in order
func (p *picker) load(entry *providerv1.Provider, gen int, how asking) tea.Cmd {
	only := owners.get(p.ask.Key) != "" || p.alone != ""
	return tui.Async(func() func() tea.Cmd {
		offered := chosen(entry)
		response, err := p.service.Models(p.kit.Env.Ctx, &providerv1.ModelsRequest{Provider: entry.GetName(), Profile: p.ask.Profile,
			Refresh: how == askFresh, Cached: how == askKept})
		early := how == askKept && err == nil && response.GetFallback()
		details := map[string]*providerv1.Model{}
		for _, detail := range response.GetDetails() {
			details[detail.GetId()] = detail
		}
		why := ""
		switch {
		case len(offered) > 0 && !only:
		case err != nil:
			why = lang.Reason(err)
		default:
			offered, why = response.GetModels(), response.GetUnlisted()
		}
		failed := !early && why != "" && len(offered) == 0
		standard := entry.GetDefaultModel()
		if standard != "" && !slices.Contains(offered, standard) && err == nil {
			offered = append(slices.Clip(offered), standard)
		}
		block := make([]*offer, 0, len(offered)+1)
		for _, model := range offered {
			block = append(block, &offer{provider: entry, model: model, detail: details[model]})
		}
		slices.SortStableFunc(block, func(a, b *offer) int {
			return cmp.Or(compareTrue(p.current(a), p.current(b)), compareTrue(a.model == standard, b.model == standard),
				strings.Compare(a.model, b.model))
		})
		switch {
		case early && len(block) == 0:
			block = append(block, &offer{provider: entry, fetching: true})
		case early:
		case len(offered) == 0 || why != "" || entry.GetLocal() || p.alone != "":
			block = append(block, &offer{provider: entry, typed: true, why: why})
		}
		return func() tea.Cmd {
			if gen != p.gen {
				return nil
			}
			// Rows that stand in for a provider with no listing kept show until its own list is read
			if early {
				p.early++
				p.place(p.replace(entry, block, p.held()))
				return tea.Batch(p.progress(), p.load(entry, gen, askAfter))
			}
			if how == askAfter {
				p.early--
			}
			p.pending--
			name := p.named(entry)
			p.failed = slices.DeleteFunc(p.failed, func(was string) bool { return was == name })
			if failed {
				at, _ := slices.BinarySearch(p.failed, name)
				p.failed = slices.Insert(p.failed, at, name)
			}
			// A refresh puts the new rows where the old ones were, and the selection stays on its model.
			held := p.replace(entry, block, p.held())
			// The list is drawn again whether or not it is searched, because it acts on the rows by their position
			p.place(held)
			return p.progress()
		}
	})
}

// insert places one provider's rows among the rest: the current pick provider first, then the others by display name and then by name
func (p *picker) insert(entry *providerv1.Provider, block []*offer) {
	at := len(p.rows)
	for i, row := range p.rows {
		if row.provider == nil || p.order(row.provider, entry) > 0 {
			at = i
			break
		}
	}
	p.rows = slices.Insert(p.rows, at, block...)
	p.version++
}

// order compares two providers for the list: the current pick provider first, then by display name, then by name
func (p *picker) order(a, b *providerv1.Provider) int {
	return cmp.Or(compareTrue(a.GetName() == p.using, b.GetName() == p.using), strings.Compare(a.GetDisplayName(), b.GetDisplayName()),
		strings.Compare(a.GetName(), b.GetName()))
}

// Order of two conditions, the true one first
func compareTrue(x, y bool) int {
	switch {
	case x == y:
		return 0
	case x:
		return -1
	}
	return 1
}

// providersOf reads the providers in the ask's profile, then runs then. A busy note shows in the hub's foot while they are read, and a
// failure raises a toast.
func providersOf(kit *tui.Kit, service providerv1connect.ProviderServiceClient, hub *cards.Hub, ask tui.Ask, then func(*providerv1.ListResponse) tea.Cmd) tea.Cmd {
	note := 0
	if hub != nil {
		note = hub.Busy("Reading your providers...")
	}
	return tui.Async(func() func() tea.Cmd {
		response, err := service.List(kit.Env.Ctx, &providerv1.ListRequest{Profile: ask.Profile})
		return func() tea.Cmd {
			switch {
			case err != nil && hub != nil:
				return hub.Fail(lang.Reason(err))
			case err != nil:
				return wm.Notify(lang.Reason(err), wm.Error)
			case hub != nil:
				hub.Over(note)
			}
			return then(response)
		}
	})
}

// pickProvider lists the profile's providers to pick a provider, and returns the picked provider's name.
func pickProvider(kit *tui.Kit, service providerv1connect.ProviderServiceClient, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	return providersOf(kit, service, hub, ask, func(response *providerv1.ListResponse) tea.Cmd {
		var choices []tui.Choice
		for _, entry := range response.GetProviders() {
			choices = append(choices, tui.Choice{ID: entry.GetName(), Title: entry.GetDisplayName(), Detail: stateOf(entry)})
		}
		// Without providers to list, the picker shows a message instead of an empty list
		if len(choices) == 0 {
			return said(kit, hub, "This profile has no providers yet. Add a provider in Providers.")
		}
		key := cmp.Or(ask.Key, providerconfig.AskProvider)
		return kit.PickAsked(hub, ask, cmp.Or(ask.Title, "Provider"), ask.Intro, "choose", choices, value(ask, ask.Key, providerconfig.AskProvider),
			func(choice tui.Choice) tea.Cmd { return ask.Done(map[string]string{key: quoted(choice.ID)}) })
	})
}

// pickAccount lists the ask provider accounts to pick an account, with Rotation first when an account is in rotation, and returns
// the picked account's name. The provider's own Account setting also offers Sequential, its default value.
func pickAccount(kit *tui.Kit, service providerv1connect.ProviderServiceClient, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	id := owner(ask)
	return providersOf(kit, service, hub, ask, func(response *providerv1.ListResponse) tea.Cmd {
		var choices []tui.Choice
		for _, entry := range response.GetProviders() {
			if entry.GetName() != id {
				continue
			}
			if len(entry.GetAccounts()) > 0 && owners.get(ask.Key) != "" {
				choices = append(choices, tui.Choice{ID: providerconfig.Sequential, Title: "Sequential",
					Detail: "Use each account in order until it reaches its limit"})
			}
			if slices.ContainsFunc(entry.GetAccounts(), (*providerv1.Account).GetRotate) {
				choices = append(choices, tui.Choice{ID: providerconfig.Rotation, Title: "Rotation", Detail: "Spread sessions across the accounts in rotation"})
			}
			for _, account := range entry.GetAccounts() {
				choices = append(choices, tui.Choice{ID: account.GetName(), Title: account.GetTitle(), Detail: account.GetState()})
			}
		}
		// Without accounts to list, the picker shows the reason instead of an empty list
		if len(choices) == 0 {
			return said(kit, hub, noAccounts(response.GetProviders(), id))
		}
		key := cmp.Or(ask.Key, providerconfig.AskAccount)
		return kit.PickAsked(hub, ask, cmp.Or(ask.Title, "Account"), ask.Intro, "choose", choices, value(ask, ask.Key, providerconfig.AskAccount),
			func(choice tui.Choice) tea.Cmd { return ask.Done(map[string]string{key: quoted(choice.ID)}) })
	})
}

// Why there is no account to pick: no provider picked beside the setting, a provider the profile no longer has, or one with no account
func noAccounts(providers []*providerv1.Provider, id string) string {
	if id == "" {
		return "Pick the provider first, then one of its accounts."
	}
	for _, entry := range providers {
		if entry.GetName() == id {
			return entry.GetDisplayName() + " has no accounts yet. Add an account in Providers."
		}
	}
	return "There is no provider " + id + " in this profile."
}

// Says one line under the hub, or as a toast without one
func said(kit *tui.Kit, hub *cards.Hub, text string) tea.Cmd {
	if hub != nil {
		return hub.Say(text, cards.NoteInfo)
	}
	return kit.WM.Toast(text, wm.Warn, wm.DefaultToastTTL)
}

// quoted returns text as a YAML string, or null when text is empty
func quoted(text string) string {
	if text == "" {
		return "null"
	}
	encoded, _ := yaml.Marshal(text)
	return strings.TrimSpace(string(encoded))
}

// Whether the provider is one the ask lists the models of: of a kind it names, or named by it
func (p *picker) lists(entry *providerv1.Provider) bool {
	return slices.Contains(p.of, entry.GetSpec()) || slices.Contains(p.of, entry.GetName())
}

// offerAdding reads the provider kinds to find the first kind in the ask, then lists one row that adds a provider with that kind, or
// that opens the providers screen when the ask lists something other than a kind
func (p *picker) offerAdding(gen int) tea.Cmd {
	kind := p.of[0]
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.Specs(p.kit.Env.Ctx, &providerv1.SpecsRequest{Profile: p.ask.Profile})
		var named *providerv1.Spec
		if err == nil {
			for _, spec := range response.GetSpecs() {
				if spec.GetName() == kind {
					named = spec
				}
			}
		}
		return func() tea.Cmd {
			if gen != p.gen {
				return nil
			}
			p.pending--
			row := &offer{adds: true, addsOf: named}
			p.rows = append(p.rows, row)
			p.adder = row
			p.version++
			p.place(row)
			return p.progress()
		}
	})
}

// lacking returns the provider kind for the add row, or nil while the list has no add row or the row has no kind
func (p *picker) lacking() *providerv1.Spec {
	if p.adder == nil {
		return nil
	}
	return p.adder.addsOf
}

// lack returns the add row's detail line: the profile does not have any provider that the ask lists.
func (p *picker) lack() string {
	switch {
	case p.adder == nil:
		return ""
	case p.adder.addsOf == nil:
		return "There is no provider " + p.of[0] + " in this profile."
	}
	return "This profile has no " + p.adder.addsOf.GetDisplayName() + " provider yet."
}

// addWords returns the add row text: adding a provider with the kind, or opening the providers screen for a name that is not a kind
func (p *picker) addWords(row *offer) string {
	if row.addsOf == nil {
		return "Open your providers"
	}
	return "Add " + row.addsOf.GetDisplayName()
}

// addKind opens the providers screen to add a provider with the row kind, or opens the providers page when the row has no kind
func (p *picker) addKind(row *offer) tea.Cmd {
	if row.addsOf == nil {
		return p.kit.Open(Screen, profile.Join(p.ask.Profile, ""))
	}
	return p.kit.Open(Screen, profile.Join(p.ask.Profile, AddOf+row.addsOf.GetName()))
}
