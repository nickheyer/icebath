package app

import (
	"cmp"
	"slices"
	"strconv"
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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Pickers of the things the providers screen owns, which every other screen opens through the kit: a model with its provider, a provider,
// and an account of a provider. What a row of Settings shows for a value and the keys kept beside a setting are asked for every row on
// every read of the rows, so they are worked out once for each value and key and looked up after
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

// Most answers a memo keeps before it lets go of them all, so it never grows without end
const memoKept = 4096

// Answers of a function that depends on what it is asked alone, each worked out the first time it is asked and looked up after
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
	// Values held as YAML, decoded: the text a value holds, empty for one that holds no text
	decoded = &memo[string, string]{of: decode}
	// Provider a key of one provider's settings belongs to, by the key
	owners = &memo[string, string]{of: providerconfig.Owner}
	// Key of the provider kept beside a model or an account, by the key of the model or the account
	besides = &memo[string, string]{of: providerconfig.Beside}
	// Keys a picker keeps beside the setting at a key as one choice, by the key
	besideKeys = &memo[string, []string]{of: func(key string) []string {
		if other := besides.get(key); other != "" {
			return []string{other}
		}
		return nil
	}}
)

// Text a value held as YAML holds, empty for a value that holds no text
func decode(text string) string {
	var value any
	if yaml.Unmarshal([]byte(text), &value) != nil {
		return ""
	}
	held, _ := value.(string)
	return held
}

// Value as YAML the ask holds under the key, else under the key a screen asking for itself uses
func held(ask tui.Ask, key, own string) string {
	text, ok := ask.Values[key]
	if key == "" || !ok {
		text = ask.Values[own]
	}
	return text
}

// Value the ask holds under the key, else under the key a screen asking for itself uses, as text
func value(ask tui.Ask, key, own string) string {
	return decoded.get(held(ask, key, own))
}

// Provider a model or an account the ask is about goes with: the one its key belongs to, the one kept beside it, or the one a screen
// asking for itself hands
func owner(ask tui.Ask) string {
	if id := owners.get(ask.Key); id != "" {
		return id
	}
	return value(ask, besides.get(ask.Key), providerconfig.AskProvider)
}

// A model and its provider as a row shows them, model · provider; the model alone for a setting of one provider; nothing while none is
// picked, which leaves the setting's own words
func shownModel(kept *names, ask tui.Ask) string {
	// An item of a list of models names its provider itself, as provider:model, where the part before the colon is a provider of the
	// profile; a model such as qwen3:8b stays one model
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

// Whether an item of a list of models names the model of the provider, as Pair writes it, told without writing it
func paired(item, provider, model string) bool {
	if provider == "" {
		return item == model
	}
	return len(item) == len(provider)+1+len(model) && strings.HasPrefix(item, provider) && item[len(provider)] == ':' &&
		strings.HasSuffix(item, model)
}

// Values a pick hands back as YAML: the model under the setting's key and its provider beside it, or under the keys of a screen asking
// for itself, or one item of a list of models as provider:model; with the effort when one was asked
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

// One row of the list, made once and kept as rows that arrive later go before or after it
type offer struct {
	provider *providerv1.Provider
	model    string
	// What is known of the model, nil when nothing is
	detail *providerv1.Model
	// The row that asks for the name of a model of the provider, with why the provider gave no list of its own when it gave none
	typed bool
	why   string
	// fetching marks the row a new provider shows while a refresh reads its models.
	fetching bool
	// A row of the choices listed before the models, such as what is in effect when nothing is picked
	first *tui.Choice
	// The row that adds a provider of the kind the ask lists the models of, while the profile has none; its kind, nil for a name that is
	// no kind, whose row opens the providers
	adds   bool
	addsOf *providerv1.Spec
	// Lines under the list about the row as last said and the look they were said in, and the words a search reads for it, lower case
	lines  []string
	look   theme.ID
	said   bool
	words  string
	worded bool
}

// The one list of models: every model of every provider that is ready under the name of its provider, searched by typing; a ready
// provider whose models can't be read listed with why and the row that asks for a model name. A setting of one provider lists that
// provider's models alone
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
	// Providers of the profile as last read, and the name the list shows each by, by its name
	providers []*providerv1.Provider
	shown     map[string]string
	// Names of the providers whose models could not be read, in order
	failed []string
	// Readings started of the models of the providers or of the kind to add, and how many of them have not answered yet
	asked, pending int
	loaded         bool
	// kept is true while an earlier reading's rows show, which a refresh replaces one provider at a time.
	kept bool
	err  error
	// Asks how hard the picked model thinks before it hands the pick back
	efforts bool
	// Kinds of provider or names of providers whose models alone are listed, as the ask's Of names them; none for every provider
	of []string
	// Reading of the models now, the answers of an earlier one dropped
	gen int
	// Row the list last put in hand itself, so a row a person moved to since is told apart from it
	placed *offer
	// Model picked now, provider:model for an item of a list, empty for none; and the provider the ask is about, empty for none
	picked, using string
	// Row that adds a provider of the kind the ask names, nil while there is none
	adder *offer
	// Changes of the rows so far, and the cells of the rows as last made with what they were made for
	version uint64
	cells   [][]string
	made    cellsKey
	madeOK  bool
}

// What the cells of the rows were made for: the rows, the look, whether a search shows the provider of each, and whether they show yet
type cellsKey struct {
	version      uint64
	look         theme.ID
	found, shows bool
}

// Row in hand, nil for none
func (p *picker) held() *offer {
	if i := p.list.Index(); i >= 0 && i < len(p.rows) {
		return p.rows[i]
	}
	return nil
}

// Draws the rows again once they changed, with the same row in hand as before they did: the row held, which a person moved to or searched
// for, wherever the rows that arrived put it; until they move, the model picked now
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
	{ID: "providers.model.logins", Context: pickerContext, Label: "accounts", Doc: "Show your accounts at the provider of the highlighted model",
		Default: []string{"ctrl+o"}},
}

// Columns of the models: the mark of the one in use, the model and its context window, and while a search drops the headings the provider
var (
	modelColumns = []render.Column{{}, {Flex: 1}, {Right: true}}
	foundColumns = []render.Column{{}, {Flex: 1}, {Right: true}, {}}
)

// Opens the list over the hub, in a dialog of its own for none, saying it reads the models until the first of them come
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
		Bar:     true,
		Intro: func() []string {
			if lack := p.lack(); lack != "" {
				return append(slices.Clone(p.ask.Intro), lack)
			}
			return p.ask.Intro
		},
		Columns: modelColumns,
		Layout: func() []render.Column {
			if p.list.Query() != "" {
				return foundColumns
			}
			return modelColumns
		},
		// The rows are made once for each change of them, of the look and of whether a search shows the providers, and handed back as the very
		// rows while none of those changes, which the list takes as rows that did not change
		Rows: func() [][]string {
			key := cellsKey{version: p.version, look: p.kit.Env.Theme.ID(), found: p.list.Query() != "", shows: p.visible()}
			if !p.madeOK || p.made != key {
				p.cells, p.made, p.madeOK = p.makeCells(key.found, key.shows), key, true
			}
			return p.cells
		},
		Group: func(i int) string {
			if row := p.rows[i]; row.first == nil && !row.adds {
				return p.named(row.provider)
			}
			return ""
		},
		Words:  func(i int) string { return p.words(p.rows[i]) },
		Detail: func(i int) []string { return p.lines(p.rows[i]) },
		Banner: func() string {
			switch {
			case p.err != nil && len(p.rows) > 0:
				return "Your providers could not be read. " + tui.Reason(p.err) + " " + p.kit.Env.Keys.Display("hub.refresh") + " tries again."
			case p.visible() && p.pending > 0 && !p.kept:
				return render.Dim("Reading the models of "+strs.Count(p.pending, "more provider")+"...", p.kit.Env.Theme)
			case len(p.failed) == 0:
				return ""
			}
			return "The models of " + strs.And(p.failed) + " could not be read. You can still type a model name. " +
				p.kit.Env.Keys.Display("hub.refresh") + " tries again."
		},
		Empty: func() string {
			switch {
			case !p.visible():
				return cards.Loading
			case p.err != nil:
				return "Your providers could not be read. " + tui.Reason(p.err) + " " + p.kit.Env.Keys.Display("hub.refresh") + " tries again."
			}
			return p.none()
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
			case row.fetching:
				return more
			case row.typed:
				verb = "type name"
			case p.efforts && row.first == nil && p.effortful(row):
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
				case row.first != nil:
					return p.done(p.cleared())
				case row.adds:
					return p.addKind(row)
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
		shown = p.kit.WM.ShowOverlay(p.hub)
	} else {
		shown = p.hub.Push(p.list)
	}
	p.kit.Emptying(p.hub, p.list, p.ask, p.picked)
	return tea.Batch(shown, p.read(false))
}

// Whether the rows show: once the providers were read and the models of one of them came, or nothing more is read; until then the list
// says it reads them beside a spinner
func (p *picker) visible() bool {
	return p.loaded && (p.kept || p.err != nil || p.pending == 0 || p.pending < p.asked)
}

// Cells of every row, the provider of each after it while a search drops the headings; none while the rows do not show yet
func (p *picker) makeCells(found, shows bool) [][]string {
	if !shows {
		return nil
	}
	t := p.kit.Env.Theme
	on, off, forward := p.kit.Mark(true, true), p.kit.Mark(true, false), render.Dim(t.Glyphs.Forward, t)
	typed := render.Dim("Other model", t)
	// The provider of each row dimmed for a search, made once for each provider
	providers := map[string]string{}
	cells := make([][]string, len(p.rows))
	for i, row := range p.rows {
		cell := make([]string, 3, 4)
		switch {
		case row.first != nil:
			cell[0], cell[1] = off, row.first.Title
			if p.picked == "" {
				cell[0] = on
			}
		case row.adds:
			cell[1] = p.addWords(row) + "  " + forward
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
		}
		if found && row.provider != nil {
			name, ok := providers[row.provider.GetName()]
			if !ok {
				name = render.Dim(p.named(row.provider), t)
				providers[row.provider.GetName()] = name
			}
			cell = append(cell, name)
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

// Words a search reads for the row besides its cells, lower case as the search reads them, made once
func (p *picker) words(row *offer) string {
	if row.worded {
		return row.words
	}
	var words string
	switch {
	case row.first != nil:
		words = row.first.Title
	case row.adds:
		words = p.addWords(row)
	default:
		said := []string{row.provider.GetDisplayName(), row.provider.GetName(), row.detail.GetAbilities(), row.detail.GetNote()}
		if row.typed {
			said = append(said, "type model name")
		}
		words = strings.Join(said, " ")
	}
	row.words, row.worded = strings.ToLower(words), true
	return row.words
}

// Hands the values back and closes the list: the dialog of its own, else the list over the hub
func (p *picker) done(values map[string]string) tea.Cmd {
	if p.own {
		return tea.Batch(p.hub.Leave(), p.ask.Done(values))
	}
	return tea.Batch(p.hub.Close(p.list), p.ask.Done(values))
}

// Values that put the default back: null under every key the pick keeps
func (p *picker) cleared() map[string]string {
	out := map[string]string{}
	if p.ask.Key == "" {
		out[providerconfig.AskProvider], out[providerconfig.AskModel] = "null", "null"
		return out
	}
	out[p.ask.Key] = "null"
	if beside := providerconfig.Beside(p.ask.Key); beside != "" {
		out[beside] = "null"
	}
	return out
}

// Whether the row is the model picked now
func (p *picker) current(row *offer) bool {
	if row.typed || row.first != nil || row.adds || row.fetching {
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
	p.asked, p.pending = 0, 0
	p.gen++
	p.version++
	gen := p.gen
	p.list.Refresh()
	only := owners.get(p.ask.Key)
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.List(p.kit.Env.Ctx, &providerv1.ListRequest{Profile: p.ask.Profile})
		return func() tea.Cmd {
			if gen != p.gen {
				return nil
			}
			if again && err != nil {
				// The shown rows stay, and the banner says why the providers could not be read.
				p.err = err
				p.version++
				p.list.Refresh()
				return nil
			}
			p.err, p.loaded, p.providers = err, true, response.GetProviders()
			p.shown = shownNames(p.providers)
			if err == nil {
				p.names.keep(p.ask.Profile, p.providers)
			}
			held := p.held()
			if !again {
				for i := range p.ask.First {
					p.rows = append(p.rows, &offer{first: &p.ask.First[i]})
				}
			}
			var reading []*providerv1.Provider
			for _, entry := range p.providers {
				switch {
				case only != "" && entry.GetName() != only:
				case len(p.of) > 0 && !p.lists(entry):
				case only != "" || len(p.of) > 0 || Ready(entry) && !entry.GetHidden():
					reading = append(reading, entry)
				}
			}
			if again {
				p.keepOnly(reading)
			}
			p.version++
			var cmds []tea.Cmd
			for _, entry := range reading {
				p.asked++
				p.pending++
				// A new provider shows one row while its models are read.
				if again && !slices.ContainsFunc(p.rows, func(row *offer) bool { return row.provider.GetName() == entry.GetName() }) {
					p.insert(entry, []*offer{{provider: entry, fetching: true}})
				}
				cmds = append(cmds, p.load(entry, gen, fresh))
			}
			// None of the providers the ask names is in the profile: one row adds one of that kind
			if err == nil && len(p.of) > 0 && p.pending == 0 {
				p.asked++
				p.pending++
				cmds = append(cmds, p.offerAdding(gen))
			}
			p.place(held)
			return tea.Batch(cmds...)
		}
	})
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

// Name each provider is shown by in the list, by its name: its display name, with its name in the profile after it when another provider
// listed has the same display name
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

// Why the list has no model to offer, by the test the providers page uses: no provider at all, none ready and why the first is not, or
// every ready one left out of the model list
func (p *picker) none() string {
	add := p.kit.Env.Keys.Reach("hub.add")
	var waiting *providerv1.Provider
	for _, entry := range p.providers {
		if Ready(entry) {
			return "Every provider that is ready is left out of the model list. " + add + " opens your providers."
		}
		if waiting == nil && entry.GetUsable() {
			waiting = entry
		}
	}
	switch {
	case len(p.providers) == 0:
		return "No provider is connected yet. " + add + " connects one."
	case waiting != nil:
		return "No provider is ready to use. " + waiting.GetWhy() + " " + add + " opens your providers."
	}
	return "No provider is ready to use, because icebath can't send requests to any of them yet. " + add + " opens your providers."
}

// Asks for the name of a model of the row's provider, then hands it back
func (p *picker) typing(row *offer) tea.Cmd {
	name := p.named(row.provider)
	field := cards.Field{Label: "Model", Help: "The name of a model that " + name + " serves, as it names it.",
		Check: func(value string) string {
			if strings.ContainsFunc(strings.TrimSpace(value), unicode.IsSpace) {
				return "Type the name without spaces."
			}
			return ""
		}}
	return p.kit.Ask(p.hub, "Model of "+name, field, "Choose", func(model string) tea.Cmd {
		typed := &offer{provider: row.provider, model: model}
		if p.efforts {
			return p.hub.Push(p.effortList(typed))
		}
		return p.guard(typed, p.values(typed, ""), p.done)
	})
}

// Name of a provider as the list shows it: its display name, with its name in the profile after it when another provider listed has the
// same display name
func (p *picker) named(entry *providerv1.Provider) string {
	if shown, ok := p.shown[entry.GetName()]; ok {
		return shown
	}
	return entry.GetDisplayName()
}

// Whether the model is asked how hard to think: every model but one known to take no effort
func (p *picker) effortful(row *offer) bool {
	return row.detail == nil || row.detail.Reasoning == nil || row.detail.GetReasoning()
}

// Lines under the list about the highlighted model: whether it is the one picked, then its limits, prices, abilities and efforts as far
// as they are known, and the account it runs on; nothing the row says already
func (p *picker) detail(row *offer) []string {
	t := p.kit.Env.Theme
	switch {
	case row.first != nil, row.fetching:
		return nil
	case row.adds && row.addsOf != nil:
		return []string{"Enter adds " + row.addsOf.GetDisplayName() + " in Providers. Its models are listed here once it is connected."}
	case row.adds:
		return []string{"Enter opens your providers."}
	case row.typed:
		var lines []string
		if row.why != "" {
			lines = append(lines, render.Warm(row.why, t))
		}
		return append(lines, "Enter asks for the name of a model that "+p.named(row.provider)+" serves.")
	}
	d := row.detail
	var lines []string
	if p.current(row) {
		lines = append(lines, "The one picked now.")
	}
	var facts []string
	if n := d.GetMaxOutput(); n > 0 {
		facts = append(facts, "Longest reply: "+tokensSaid(n))
	}
	var costs []string
	for _, price := range [][2]string{{d.GetInputPrice(), " to read"}, {d.GetOutputPrice(), " to write"}, {d.GetCacheReadPrice(), " read again from cache"}} {
		if said := models.PerMillion(price[0]); said != "" {
			costs = append(costs, said+price[1])
		}
	}
	if len(costs) > 0 {
		facts = append(facts, "Per million tokens: "+strings.Join(costs, ", "))
	}
	if len(facts) > 0 {
		lines = append(lines, render.Dim(strings.Join(facts, " · "), t))
	}
	var more []string
	if abilities := strings.TrimSpace(d.GetAbilities()); abilities != "" {
		more = append(more, "Can do: "+abilities)
	}
	switch {
	case d != nil && d.Reasoning != nil && !d.GetReasoning():
		more = append(more, "Takes no reasoning effort")
	case len(d.GetEfforts()) > 0:
		var efforts []string
		for _, effort := range d.GetEfforts() {
			efforts = append(efforts, provider.EffortTitle(effort))
		}
		more = append(more, "Reasoning efforts: "+strings.Join(efforts, ", "))
	}
	if d.GetMandatoryReasoning() {
		more = append(more, "Its reasoning can't be turned off")
	}
	if using := row.provider.GetUsing(); using != "" {
		more = append(more, "Account: "+provider.AccountTitle(row.provider, using))
	}
	if len(more) > 0 {
		lines = append(lines, render.Dim(strings.Join(more, " · "), t))
	}
	return lines
}

// Count of tokens with its digits grouped in thousands
func tokensSaid(n int64) string {
	digits := []byte(strconv.FormatInt(n, 10))
	var out []byte
	for i, d := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, d)
	}
	return string(out) + " tokens"
}

// Second step of a pick: how hard the model thinks, the one in use marked, reasoning off where the model allows it, or the effort left as
// it is; going back returns to the models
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
	keep := "The model's default"
	if now != "" {
		keep = provider.EffortTitle(now)
	}
	levels = append(levels, level{"Keep the effort as it is", "", keep})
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
		Intro:   func() []string { return []string{"How hard " + row.model + " thinks before it answers."} },
		Columns: []render.Column{{}, {}, {Flex: 1, Whole: true}},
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

// Adds the models of the provider: those picked for it, else every one it lists, its default model first and the rest by name, then the
// row that asks for a model name for a provider with no list of its own or a server of your own, saying why its list is missing. The rows
// are made and ordered off the UI thread and go in among those of the other providers at their place
func (p *picker) load(entry *providerv1.Provider, gen int, fresh bool) tea.Cmd {
	only := owners.get(p.ask.Key) != ""
	return tui.Async(func() func() tea.Cmd {
		offered := chosen(entry)
		response, err := p.service.Models(p.kit.Env.Ctx, &providerv1.ModelsRequest{Provider: entry.GetName(), Profile: p.ask.Profile,
			Refresh: fresh})
		details := map[string]*providerv1.Model{}
		for _, detail := range response.GetDetails() {
			details[detail.GetId()] = detail
		}
		why := ""
		switch {
		case len(offered) > 0 && !only:
		case err != nil:
			why = tui.Reason(err)
		default:
			offered, why = response.GetModels(), response.GetUnlisted()
		}
		failed := why != "" && len(offered) == 0
		standard := entry.GetDefaultModel()
		if standard != "" && !slices.Contains(offered, standard) && err == nil {
			offered = append(slices.Clip(offered), standard)
		}
		block := make([]*offer, 0, len(offered)+1)
		for _, model := range offered {
			block = append(block, &offer{provider: entry, model: model, detail: details[model]})
		}
		slices.SortStableFunc(block, func(a, b *offer) int {
			return cmp.Or(compareTrue(a.model == standard, b.model == standard), strings.Compare(a.model, b.model))
		})
		if len(offered) == 0 || why != "" || entry.GetLocal() {
			block = append(block, &offer{provider: entry, typed: true, why: why})
		}
		return func() tea.Cmd {
			if gen != p.gen {
				return nil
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
			// The list is drawn again whether it is searched or not, as it acts on the rows by their place among them
			p.place(held)
			return nil
		}
	})
}

// Puts the rows of one provider among the rest: after the choices listed before the models, the provider picked now first, the others by
// name as shown and then by name
func (p *picker) insert(entry *providerv1.Provider, block []*offer) {
	at := len(p.rows)
	for i, row := range p.rows {
		if row.first == nil && (row.provider == nil || p.order(row.provider, entry) > 0) {
			at = i
			break
		}
	}
	p.rows = slices.Insert(p.rows, at, block...)
	p.version++
}

// Order of two providers in the list: the one picked now first, then by name as shown, then by name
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

// Reads the providers of the profile of the ask, then runs then; the wait said under the hub, a failure said there, or as a toast without
// one
func providersOf(kit *tui.Kit, service providerv1connect.ProviderServiceClient, hub *cards.Hub, ask tui.Ask, then func(*providerv1.ListResponse) tea.Cmd) tea.Cmd {
	var waiting tea.Cmd
	if hub != nil {
		hub.Busy("Reading your providers...")
	} else {
		waiting = kit.WM.Toast("Reading your providers...", wm.Info, wm.DefaultToastTTL)
	}
	return tea.Batch(waiting, tui.Async(func() func() tea.Cmd {
		response, err := service.List(kit.Env.Ctx, &providerv1.ListRequest{Profile: ask.Profile})
		return func() tea.Cmd {
			switch {
			case err != nil && hub != nil:
				return hub.Fail(tui.Reason(err))
			case err != nil:
				return kit.WM.Toast(tui.Reason(err), wm.Error, wm.DefaultToastTTL)
			case hub != nil:
				hub.Quiet()
			}
			return then(response)
		}
	}))
}

// Lists the providers of the profile to pick one, the choices before them first; hands its name back
func pickProvider(kit *tui.Kit, service providerv1connect.ProviderServiceClient, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	return providersOf(kit, service, hub, ask, func(response *providerv1.ListResponse) tea.Cmd {
		choices := slices.Clone(ask.First)
		for _, entry := range response.GetProviders() {
			choices = append(choices, tui.Choice{ID: entry.GetName(), Title: entry.GetDisplayName(), Detail: entry.GetState()})
		}
		// With no provider to list, that is said rather than an empty list opened
		if len(choices) == 0 {
			return said(kit, hub, "This profile has no provider yet. Add one in Providers.")
		}
		key := cmp.Or(ask.Key, providerconfig.AskProvider)
		return kit.PickAsked(hub, ask, cmp.Or(ask.Title, "Provider"), ask.Intro, "choose", choices, value(ask, ask.Key, providerconfig.AskProvider),
			func(choice tui.Choice) tea.Cmd { return ask.Done(map[string]string{key: quoted(choice.ID)}) })
	})
}

// Lists the accounts of the provider the ask is about to pick one, the choices before them and taking turns, when an account takes turns,
// first; hands its name back
func pickAccount(kit *tui.Kit, service providerv1connect.ProviderServiceClient, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	id := owner(ask)
	return providersOf(kit, service, hub, ask, func(response *providerv1.ListResponse) tea.Cmd {
		choices := slices.Clone(ask.First)
		for _, entry := range response.GetProviders() {
			if entry.GetName() != id {
				continue
			}
			if slices.ContainsFunc(entry.GetAccounts(), (*providerv1.Account).GetRotate) {
				choices = append(choices, tui.Choice{ID: providerconfig.Rotation, Title: "Take turns", Detail: "The accounts that take turns"})
			}
			for _, account := range entry.GetAccounts() {
				choices = append(choices, tui.Choice{ID: account.GetName(), Title: account.GetTitle(), Detail: account.GetState()})
			}
		}
		// With no account to list, why is said rather than an empty list opened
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
			return entry.GetDisplayName() + " has no account to pick. Add one in Providers."
		}
	}
	return "This profile has no provider named " + id + "."
}

// Says one line under the hub, or as a toast without one
func said(kit *tui.Kit, hub *cards.Hub, text string) tea.Cmd {
	if hub != nil {
		return hub.Say(text, cards.NoteInfo)
	}
	return kit.WM.Toast(text, wm.Warn, wm.DefaultToastTTL)
}

// Text as YAML, null for none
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

// Reads the kinds of provider to find the first kind the ask names, then lists the one row that adds a provider of it, or that opens the
// providers when it names no kind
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
			return nil
		}
	})
}

// Kind of provider the add row adds, nil while there is no such row or it names no kind
func (p *picker) lacking() *providerv1.Spec {
	if p.adder == nil {
		return nil
	}
	return p.adder.addsOf
}

// Line under the intro while the profile has none of the providers the ask lists the models of
func (p *picker) lack() string {
	switch {
	case p.adder == nil:
		return ""
	case p.adder.addsOf == nil:
		return "This profile has no provider named " + p.of[0] + "."
	}
	return "This profile has no " + p.adder.addsOf.GetDisplayName() + " provider yet, so there are none of its models to list."
}

// Words of the add row: adding a provider of the kind, or opening the providers for a name that is no kind
func (p *picker) addWords(row *offer) string {
	if row.addsOf == nil {
		return "Open your providers"
	}
	return "Add " + row.addsOf.GetDisplayName()
}

// Opens the providers on adding one of the kind the row names, or on their page for none
func (p *picker) addKind(row *offer) tea.Cmd {
	if row.addsOf == nil {
		return p.kit.Open(Screen, profile.Join(p.ask.Profile, ""))
	}
	return p.kit.Open(Screen, profile.Join(p.ask.Profile, AddOf+row.addsOf.GetName()))
}
