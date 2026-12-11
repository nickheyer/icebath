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

// pickers constructs the model, provider, and account pickers registered for Settings and other screens.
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

// memoKept caps cached memo entries to prevent unbounded growth.
const memoKept = 4096

// memo caches pure function results by key.
type memo[K comparable, V any] struct {
	mu   sync.Mutex
	kept map[K]V
	of   func(K) V
}

// get returns the cached result for key, computing and caching it on a miss.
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
	// decoded caches parsed YAML string values.
	decoded = &memo[string, string]{of: decode}
	// owners maps single-provider setting keys to their owning provider ID.
	owners = &memo[string, string]{of: providerconfig.Owner}
	// besides maps model or account setting keys to their paired provider key.
	besides = &memo[string, string]{of: providerconfig.Beside}
	// besideKeys returns the slice of paired keys for a picker setting.
	besideKeys = &memo[string, []string]{of: func(key string) []string {
		if other := besides.get(key); other != "" {
			return []string{other}
		}
		return nil
	}}
)

// decode unmarshals a YAML scalar string, or returns empty if non-string.
func decode(text string) string {
	var value any
	if yaml.Unmarshal([]byte(text), &value) != nil {
		return ""
	}
	held, _ := value.(string)
	return held
}

// held returns the raw YAML value from ask.Values[key], falling back to ask.Values[own].
func held(ask tui.Ask, key, own string) string {
	text, ok := ask.Values[key]
	if key == "" || !ok {
		text = ask.Values[own]
	}
	return text
}

// value returns the decoded string from ask.Values[key], falling back to ask.Values[own].
func value(ask tui.Ask, key, own string) string {
	return decoded.get(held(ask, key, own))
}

// owner resolves the provider ID for ask from key ownership, adjacent provider key, or AskProvider.
func owner(ask tui.Ask) string {
	if id := owners.get(ask.Key); id != "" {
		return id
	}
	return value(ask, besides.get(ask.Key), providerconfig.AskProvider)
}

// shownModel formats the selected model and provider label for display, or empty if unset.
func shownModel(kept *names, ask tui.Ask) string {
	// List items encode provider:model while preserving colons inside model IDs (e.g. model-a:large).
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

// paired reports whether item matches provider:model (or model when provider is empty).
func paired(item, provider, model string) bool {
	if provider == "" {
		return item == model
	}
	return len(item) == len(provider)+1+len(model) && strings.HasPrefix(item, provider) && item[len(provider)] == ':' &&
		strings.HasSuffix(item, model)
}

// values encodes the selected model, provider, and optional reasoning effort as YAML strings.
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

// offer represents a single row in the model picker list.
type offer struct {
	provider *providerv1.Provider
	model    string
	// detail holds known model metadata, or nil if unknown.
	detail *providerv1.Model
	// typed marks the manual model-entry row, and why explains why the provider list was unavailable.
	typed bool
	why   string
	// fetching marks a placeholder row shown while a new provider's models load.
	fetching bool
	// off marks a disabled provider row.
	off bool
	// adds marks an add-provider row when no matching provider is configured, and addsOf is the target Spec if known.
	adds   bool
	addsOf *providerv1.Spec
	// Cached detail lines and lowercased search tokens.
	lines  []string
	look   theme.ID
	said   bool
	words  string
	worded bool
}

// picker drives the model selection list across enabled providers.
type picker struct {
	kit     *tui.Kit
	service providerv1connect.ProviderServiceClient
	ask     tui.Ask
	names   *names
	hub     *cards.Hub
	// own reports whether picker created and owns hub.
	own  bool
	list *cards.List
	// rows holds offers in display order.
	rows []*offer
	// providers lists profile providers from the last load, and shown maps provider ID to display label.
	providers []*providerv1.Provider
	shown     map[string]string
	// failed lists display names for providers that failed to load model lists.
	failed []string
	// reading and readingText track the footer busy notification for in-flight fetches.
	reading     int
	readingText string
	// asked and pending count started and in-flight model list fetches.
	asked, pending int
	// early counts providers showing cached rows while refreshing in the background.
	early  int
	loaded bool
	// kept indicates cached rows are displayed during a live refresh.
	kept bool
	err  error
	// efforts reports whether selecting a model prompts for a reasoning effort step.
	efforts bool
	// of restricts the picker to specific provider specs or IDs when non-empty.
	of []string
	// gen sequences list loads to discard stale responses.
	gen int
	// placed tracks the last auto-selected row to distinguish it from manual cursor movement.
	placed *offer
	// picked and using hold the currently selected model (or provider:model) and provider ID.
	picked, using string
	// adder points to the add-provider row when present.
	adder *offer
	// alone restricts the picker to one provider and enables manual model entry.
	alone string
	// version increments on row changes; cells, made, and madeOK cache rendered cells.
	version uint64
	cells   [][]string
	made    cellsKey
	madeOK  bool
	// priced and laid cache pricing visibility and column layout.
	priced pricedRows
	laid   laidColumns
}

// pricedRows caches whether any row has pricing or cache-read pricing for a row version.
type pricedRows struct {
	version     uint64
	ok          bool
	any, cached bool
}

// laidColumns caches computed render.Column layouts.
type laidColumns struct {
	ok                    bool
	priced, cached, found bool
	cols                  []render.Column
}

// cellsKey caches inputs for rendered cell matrices.
type cellsKey struct {
	version      uint64
	look         theme.ID
	found, shows bool
}

// held returns the currently highlighted offer, or nil.
func (p *picker) held() *offer {
	if i := p.list.Index(); i >= 0 && i < len(p.rows) {
		return p.rows[i]
	}
	return nil
}

// place refreshes the list and preserves cursor selection on the current pick or user-selected row.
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
	// Avoid ctrl+d because filter inputs bind it for deletion.
	{ID: "providers.model.logins", Context: pickerContext, Label: "accounts", Doc: "Show accounts for the selected model's provider",
		Default: []string{"ctrl+o"}},
}

// modelColumns defines base columns: selection mark, model ID, and context window.
var modelColumns = []render.Column{{}, {Flex: 1}, {Right: true}}

// priceUnit labels the per-million-token pricing column header.
const priceUnit = "$/Mtok"

// columns returns render columns including optional pricing columns and search-mode provider label.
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

// pricing scans rows once per version to determine if pricing or cache-read columns are needed.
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

// priceCells formats input, output, and cache-read prices per million tokens.
func priceCells(detail *providerv1.Model) (in, out, cache string) {
	return models.PerMillion(detail.GetInputPrice()), models.PerMillion(detail.GetOutputPrice()), models.PerMillion(detail.GetCacheReadPrice())
}

// listed reports whether o represents an actual model row.
func (o *offer) listed() bool {
	return !o.adds && !o.typed && !o.fetching && !o.off
}

// open displays the model picker dialog and starts loading providers and models.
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
		// Rebuild cells only when version, theme, search mode, or visibility changes.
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
					// Opens the provider page where Enabled can be toggled back on.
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

// visible reports whether picker rows should render instead of the loading indicator.
func (p *picker) visible() bool {
	return p.loaded && (p.kept || p.err != nil || p.pending == 0 || p.pending < p.asked || p.early > 0)
}

// makeCells formats rows into table cells, or returns nil while hidden.
func (p *picker) makeCells(found, shows bool) [][]string {
	if !shows {
		return nil
	}
	t := p.kit.Env.Theme
	on, off, forward := p.kit.Mark(true, true), p.kit.Mark(true, false), render.Dim(t.Glyphs.Forward, t)
	typed := render.Dim("Other model", t)
	width := len(p.columns(found))
	priced, cached := p.pricing()
	// Column indices for pricing and search-mode provider label (-1 when omitted).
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
	// Cache rendered provider labels per provider ID.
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
			cell[1] = render.Dim("Fetching models...", t)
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

// lines returns cached detail lines for row under the active theme.
func (p *picker) lines(row *offer) []string {
	if look := p.kit.Env.Theme.ID(); !row.said || row.look != look {
		row.lines, row.look, row.said = p.detail(row), look, true
	}
	return row.lines
}

// words returns cached lowercase search keywords for row.
func (p *picker) words(row *offer) string {
	if row.worded {
		return row.words
	}
	var words string
	switch {
	case row.adds:
		words = p.addWords(row)
	default:
		// The display name, canonical ID and description find a model by any name its provider lists, beside the ID itself.
		said := []string{row.provider.GetDisplayName(), row.provider.GetName(), row.detail.GetAbilities(), row.detail.GetNote(),
			row.detail.GetTitle(), row.detail.GetCanonical(), row.detail.GetDescription()}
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

// done closes the picker dialog or list view and invokes ask.Done with values.
func (p *picker) done(values map[string]string) tea.Cmd {
	if p.own {
		return tea.Batch(p.hub.Leave(), p.ask.Done(values))
	}
	return tea.Batch(p.hub.Close(p.list), p.ask.Done(values))
}

// current reports whether row matches the currently selected model.
func (p *picker) current(row *offer) bool {
	if !row.listed() {
		return false
	}
	if p.ask.Item {
		return paired(p.picked, row.provider.GetName(), row.model)
	}
	return p.picked == row.model && (p.using == "" || p.using == row.provider.GetName())
}

// read fetches profile providers and loads each eligible provider's models.
// When fresh is true, existing rows remain visible and update per provider as responses arrive.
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
				// Keep existing rows visible and notify via toast on refresh failure.
				p.err = err
				p.version++
				p.list.Refresh()
				return p.hub.Fail("Failed to load providers. " + lang.Reason(err))
			}
			p.err, p.loaded, p.providers = err, true, response.GetProviders()
			p.shown = shownNames(p.providers)
			if err == nil {
				p.names.keep(p.ask.Profile, p.providers)
			}
			held := p.held()
			// Omit disabled providers unless explicitly filtered by only or p.of.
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
			// Single-provider settings still allow typing a model name when the provider is disabled.
			for _, entry := range off {
				block := []*offer{{provider: entry, off: true}}
				if only != "" {
					block = append(block, &offer{provider: entry, typed: true})
				}
				held = p.replace(entry, block, held)
			}
			// Show cached listings immediately when loading multiple providers, then refresh live in the background.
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
				// Inserts a loading placeholder for newly added providers during refresh.
				if again && !slices.ContainsFunc(p.rows, func(row *offer) bool { return row.provider.GetName() == entry.GetName() }) {
					p.insert(entry, []*offer{{provider: entry, fetching: true}})
				}
				cmds = append(cmds, p.load(entry, gen, how))
			}
			// Offer to add a matching provider if none exist for the requested filter.
			if err == nil && len(p.of) > 0 && p.pending == 0 && len(off) == 0 {
				p.asked++
				p.pending++
				cmds = append(cmds, p.offerAdding(gen))
			}
			p.place(held)
			cmds = append(cmds, p.progress())
			if err != nil {
				cmds = append(cmds, p.hub.Fail("Failed to load providers. "+lang.Reason(err)))
			}
			return tea.Batch(cmds...)
		}
	})
}

// progress updates the footer busy counter while model fetches are pending and raises an error toast if any failed.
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
		return p.hub.Fail("Failed to load models from " + strs.And(p.failed) + ".")
	}
	return nil
}

// keepOnly prunes the add row and rows belonging to removed providers before a refresh.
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

// replace updates entry's row block in place and returns the updated selection offer.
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

// shownNames maps provider IDs to display labels, disambiguating duplicate display names with their provider ID.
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

// typing prompts for a manual model ID on row.provider.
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

// named returns the disambiguated display label for entry.
func (p *picker) named(entry *providerv1.Provider) string {
	if shown, ok := p.shown[entry.GetName()]; ok {
		return shown
	}
	return entry.GetDisplayName()
}

// effortful reports whether the model accepts reasoning effort configuration.
func (p *picker) effortful(row *offer) bool {
	return row.detail == nil || row.detail.Reasoning == nil || row.detail.GetReasoning()
}

// detail returns contextual detail lines for row.
func (p *picker) detail(row *offer) []string {
	switch {
	case row.adds:
		return []string{p.lack()}
	case row.off:
		return []string{p.named(row.provider) + " is turned off. Open its page to enable it and pick from its models."}
	case row.typed && row.why != "":
		return []string{render.Warm(row.why, p.kit.Env.Theme)}
	}
	return nil
}

// facts returns model metadata facts plus the active account title.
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

// effortList builds the reasoning effort selection step for row.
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
		levels = append(levels, level{provider.EffortTitle("none"), "none", "Reply without reasoning"})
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

// asking specifies the cache/refresh mode when fetching provider models.
type asking int

const (
	// askListed uses cached models when available, fetching if empty.
	askListed asking = iota
	// askFresh forces a live model list refresh.
	askFresh
	// askKept returns cached models immediately for background refresh.
	askKept
	// askAfter fetches live models after an initial cached placeholder.
	askAfter
)

// load fetches models for entry off the UI thread and inserts or replaces its rows in sorted order.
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
			// Show cached/placeholder rows while fetching the live model list.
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
			// Preserve cursor selection across refreshes.
			held := p.replace(entry, block, p.held())
			// Always re-sync list indices even when filtered.
			p.place(held)
			return p.progress()
		}
	})
}

// insert places block in provider display order (active provider first, then display name, then ID).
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

// order compares two providers for picker grouping.
func (p *picker) order(a, b *providerv1.Provider) int {
	return cmp.Or(compareTrue(a.GetName() == p.using, b.GetName() == p.using), strings.Compare(a.GetDisplayName(), b.GetDisplayName()),
		strings.Compare(a.GetName(), b.GetName()))
}

// compareTrue orders true before false.
func compareTrue(x, y bool) int {
	switch {
	case x == y:
		return 0
	case x:
		return -1
	}
	return 1
}

// providersOf fetches providers for ask.Profile and invokes then on success.
func providersOf(kit *tui.Kit, service providerv1connect.ProviderServiceClient, hub *cards.Hub, ask tui.Ask, then func(*providerv1.ListResponse) tea.Cmd) tea.Cmd {
	note := 0
	if hub != nil {
		note = hub.Busy("Loading providers...")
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

// pickProvider prompts to select a provider from the profile.
func pickProvider(kit *tui.Kit, service providerv1connect.ProviderServiceClient, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	return providersOf(kit, service, hub, ask, func(response *providerv1.ListResponse) tea.Cmd {
		var choices []tui.Choice
		for _, entry := range response.GetProviders() {
			choices = append(choices, tui.Choice{ID: entry.GetName(), Title: entry.GetDisplayName(), Detail: stateOf(entry)})
		}
		if len(choices) == 0 {
			return said(kit, hub, "No providers configured yet. Add a provider in Providers.")
		}
		key := cmp.Or(ask.Key, providerconfig.AskProvider)
		return kit.PickAsked(hub, ask, cmp.Or(ask.Title, "Provider"), ask.Intro, "choose", choices, value(ask, ask.Key, providerconfig.AskProvider),
			func(choice tui.Choice) tea.Cmd { return ask.Done(map[string]string{key: quoted(choice.ID)}) })
	})
}

// pickAccount prompts to select an account (or Sequential/Rotation mode) for the target provider.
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
				choices = append(choices, tui.Choice{ID: providerconfig.Rotation, Title: "Rotation", Detail: "Spread sessions across accounts enabled for rotation"})
			}
			for _, account := range entry.GetAccounts() {
				choices = append(choices, tui.Choice{ID: account.GetName(), Title: account.GetTitle(), Detail: account.GetState()})
			}
		}
		if len(choices) == 0 {
			return said(kit, hub, noAccounts(response.GetProviders(), id))
		}
		key := cmp.Or(ask.Key, providerconfig.AskAccount)
		return kit.PickAsked(hub, ask, cmp.Or(ask.Title, "Account"), ask.Intro, "choose", choices, value(ask, ask.Key, providerconfig.AskAccount),
			func(choice tui.Choice) tea.Cmd { return ask.Done(map[string]string{key: quoted(choice.ID)}) })
	})
}

// noAccounts explains why no account options are available for id.
func noAccounts(providers []*providerv1.Provider, id string) string {
	if id == "" {
		return "Select a provider first, then choose an account."
	}
	for _, entry := range providers {
		if entry.GetName() == id {
			return "No accounts for " + entry.GetDisplayName() + " yet. Add an account in Providers."
		}
	}
	return "Provider " + id + " not found in this profile."
}

// said shows an informational message in hub or via a warning toast.
func said(kit *tui.Kit, hub *cards.Hub, text string) tea.Cmd {
	if hub != nil {
		return hub.Say(text, cards.NoteInfo)
	}
	return kit.WM.Toast(text, wm.Warn, wm.DefaultToastTTL)
}

// quoted marshals text as a YAML string, or returns "null" if empty.
func quoted(text string) string {
	if text == "" {
		return "null"
	}
	encoded, _ := yaml.Marshal(text)
	return strings.TrimSpace(string(encoded))
}

// lists reports whether entry matches p.of by spec or provider ID.
func (p *picker) lists(entry *providerv1.Provider) bool {
	return slices.Contains(p.of, entry.GetSpec()) || slices.Contains(p.of, entry.GetName())
}

// offerAdding looks up p.of[0] in provider specs and appends an add-provider row.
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

// lacking returns the Spec for the add-provider row, or nil if absent.
func (p *picker) lacking() *providerv1.Spec {
	if p.adder == nil {
		return nil
	}
	return p.adder.addsOf
}

// lack returns the detail message for the add-provider row.
func (p *picker) lack() string {
	switch {
	case p.adder == nil:
		return ""
	case p.adder.addsOf == nil:
		return "Provider " + p.of[0] + " not found in this profile."
	}
	return "No " + p.adder.addsOf.GetDisplayName() + " provider configured yet."
}

// addWords returns the label for the add-provider row.
func (p *picker) addWords(row *offer) string {
	if row.addsOf == nil {
		return "Open providers"
	}
	return "Add " + row.addsOf.GetDisplayName()
}

// addKind opens the Providers screen to add row.addsOf, or opens the root Providers screen.
func (p *picker) addKind(row *offer) tea.Cmd {
	if row.addsOf == nil {
		return p.kit.Open(Screen, profile.Join(p.ask.Profile, ""))
	}
	return p.kit.Open(Screen, profile.Join(p.ask.Profile, AddOf+row.addsOf.GetName()))
}
