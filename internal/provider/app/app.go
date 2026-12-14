package app

import (
	"cmp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen identifies the Providers screen.
const Screen = "providers"

// ModelList identifies the Model list screen.
const ModelList = "models"

// LoginsOf opens a specific provider page (e.g. logins:vendor-a).
const LoginsOf = "logins:"

// AccountOf opens a specific account page (e.g. account:vendor-a:work).
const AccountOf = "account:"

// AddOf starts adding a provider for the given kind (e.g. add:vendor-a).
const AddOf = "add:"

// PageOf opens a plugin subpage for a provider spec (e.g. page:vendor-a:Models).
const PageOf = "page:"

// LimitOf opens the limits page for a provider model (e.g. limit:vendor-a:vendor/model-b).
const LimitOf = "limit:"

type screens struct {
	connectors *Connectors
	// names caches provider display names by profile and provider ID.
	names *names
	// getenv reads a profile environment variable on the local machine (defaulting to the active profile).
	getenv func(profile, name string) string
}

func Register(host *app.App, connectors *Connectors) {
	host.Register(screens{connectors: connectors, names: &names{shown: map[string]map[string]string{}}, getenv: host.Getenv})
}

// names caches provider display names per profile so dependent rows can resolve them immediately.
type names struct {
	mu    sync.Mutex
	shown map[string]map[string]string
	// kept increments whenever cached display names update.
	kept atomic.Uint64
}

// keep stores provider display names from a profile listing.
func (n *names) keep(profile string, providers []*providerv1.Provider) {
	kept := make(map[string]string, len(providers))
	for _, entry := range providers {
		kept[entry.GetName()] = entry.GetDisplayName()
	}
	n.mu.Lock()
	n.shown[profile] = kept
	n.mu.Unlock()
	n.kept.Add(1)
}

// seen returns the current cache version counter.
func (n *names) seen() uint64 { return n.kept.Load() }

// has reports whether id is present in the latest cached listing for profile.
func (n *names) has(profile, id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, ok := n.shown[profile][id]
	return ok
}

// of returns the cached display name for id (falling back to id) and whether profile has been cached.
func (n *names) of(profile, id string) (string, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	kept, ok := n.shown[profile]
	return cmp.Or(kept[id], id), ok
}

// reset clears all cached provider display names across profiles.
func (n *names) reset() {
	n.mu.Lock()
	n.shown = map[string]map[string]string{}
	n.mu.Unlock()
	n.kept.Store(0)
}

func (s screens) Screens(conn *connect.Client) []tui.Screen {
	s.names.reset()
	service := providerv1connect.NewProviderServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	connectors := s.connectors.Connectors(conn)
	read := func(kit *tui.Kit, profile string) tea.Cmd {
		return tui.Async(func() func() tea.Cmd {
			response, err := service.List(kit.Env.Ctx, &providerv1.ListRequest{Profile: profile})
			if err == nil {
				s.names.keep(profile, response.GetProviders())
			}
			return func() tea.Cmd { return nil }
		})
	}
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupModels,
		Order:   20,
		Title:   "Providers",
		Short:   "Add providers and connect your accounts",
		Slash:   []string{"providers"},
		Aliases: []string{"connect", "logins"},
		Usage:   "[@profile] [words to search]",
		Actions: slices.Concat(signinKeys, pickerKeys, loginKeys),
		Where:   map[string]string{signinContext: "provider sign-in", pickerContext: "model list", loginsContext: "provider accounts"},
		Area:    providerconfig.Key,
		Pickers: pickers(service, s.names, read),
		Pages: func(kit *tui.Kit, name string) []tui.Page {
			return providerPages(kit, service, s.names, connectors, name)
		},
		Start: func(kit *tui.Kit) tea.Cmd { return read(kit, "") },
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, search := profile.Split(argument)
			p := &providers{kit: kit, service: service, settings: settings, connectors: connectors, profile: name, names: s.names,
				getenv: s.getenv}
			// Open deep-linked provider, account, add-provider, or plugin pages directly.
			search = strings.TrimSpace(search)
			if id, ok := strings.CutPrefix(search, LoginsOf); ok {
				p.focus, search = strings.TrimSpace(id), ""
			}
			if names, ok := strings.CutPrefix(search, AccountOf); ok {
				id, account, _ := strings.Cut(names, ":")
				p.focus, p.account, search = strings.TrimSpace(id), strings.TrimSpace(account), ""
			}
			if kind, ok := strings.CutPrefix(search, AddOf); ok {
				p.adding, p.returnAfterAdd, search = strings.TrimSpace(kind), true, ""
			}
			if specPage, ok := strings.CutPrefix(search, PageOf); ok {
				p.focusSpec, p.focusPage, _ = strings.Cut(strings.TrimSpace(specPage), ":")
				search = ""
			}
			return p.open(search)
		},
	}, {
		ID:    ModelList,
		Group: tui.GroupModels,
		Order: 40,
		Title: "Model list",
		Short: "Configure model limits and sources",
		Area:  modelsconfig.Key,
		Pages: func(kit *tui.Kit, name string) []tui.Page { return limitPages(kit, service, name) },
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			m := &modelList{kit: kit, service: service, settings: settings, profile: name, names: s.names}
			// Deep-link to a specific model's limits page when LimitOf is specified.
			if names, ok := strings.CutPrefix(strings.TrimSpace(rest), LimitOf); ok {
				m.focus, m.model, _ = strings.Cut(names, ":")
			}
			return m.open()
		},
	}}
}

type providers struct {
	kit        *tui.Kit
	service    providerv1connect.ProviderServiceClient
	settings   configv1connect.ConfigServiceClient
	connectors []Connector
	names      *names
	// profile selects the target profile (empty uses the active profile).
	profile string
	// focus and account select a provider/account page to open after loading.
	focus, account       string
	focusSpec, focusPage string
	// adding is the provider kind to add immediately after loading.
	adding         string
	returnAfterAdd bool
	// early tracks a provider page opened optimistically before the initial list load completed.
	early string
	hub   *cards.Hub
	list  *cards.List
	rows  []*providerv1.Provider
	// byName indexes loaded providers by ID.
	byName map[string]*providerv1.Provider
	// gen tracks root list state changes.
	gen uint64
	// reads and listed sequence async provider list loads to discard stale responses.
	reads, listed int
	// limits caches decoded per-model timeouts for a provider.
	limits decodedLimits
	// options manages setting rows for the active profile.
	options *configapp.Rows
	// lent manages default profile setting rows for providers borrowing default-profile accounts.
	lent *configapp.Rows
	// views tracks pushed subviews refreshed alongside the root list.
	views  cards.Watched
	loaded bool
	err    error
	// settled tracks whether the initial load has completed.
	settled bool
	// signed caches sign-in status details per provider ID.
	signed map[string]*signedIn
	// getenv reads local environment variables for sign-in flows.
	getenv func(profile, name string) string
	// primary and primaryModel cache the default session provider and model from the last listing.
	primary, primaryModel string
}

// env returns a local environment variable for the page's profile.
func (p *providers) env(name string) string {
	return p.getenv(p.profile, name)
}

// lender returns the source profile for borrowed accounts, or empty if none.
func lender(entry *providerv1.Provider) string {
	if accounts := entry.GetAccounts(); len(accounts) > 0 {
		return accounts[0].GetFromProfile()
	}
	return ""
}

// optionsOf returns the config row helper owning option (the default profile for borrowed account selection options).
func (p *providers) optionsOf(entry *providerv1.Provider, option string) *configapp.Rows {
	if p.lent != nil && lender(entry) != "" && (option == optionUsed || option == optionExhausted) {
		return p.lent
	}
	return p.options
}

// root represents a row in the root providers list (nil provider is the "Add a provider" row).
type root struct {
	provider *providerv1.Provider
}

// roots returns root list rows, or nil before the first load or when all loads failed.
func (p *providers) roots() []root {
	if !p.loaded || p.err != nil && len(p.rows) == 0 {
		return nil
	}
	rows := make([]root, 0, len(p.rows)+1)
	for _, entry := range p.rows {
		rows = append(rows, root{provider: entry})
	}
	return append(rows, root{})
}

// rootKey caches root list inputs.
type rootKey struct {
	gen  uint64
	look theme.ID
}

// open displays the Providers screen.
func (p *providers) open(search string) tea.Cmd {
	t := p.kit.Env.Theme
	var shown []root
	// Cached cells and inputs to avoid redundant rebuilds while unchanged.
	var cells [][]string
	var made rootKey
	madeOK := false
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Providers",
		Glyph:   t.Glyphs.Models,
		Key:     "providers",
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Columns: configapp.Columns,
		Rows: func() [][]string {
			look := p.kit.Env.Theme
			if key := (rootKey{gen: p.gen, look: look.ID()}); !madeOK || made != key {
				shown = p.roots()
				cells = make([][]string, len(shown))
				for i, row := range shown {
					switch {
					case row.provider == nil:
						cells[i] = []string{"Add a provider", render.Dim(look.Glyphs.Forward, look), ""}
					case row.provider.GetDisabled():
						cells[i] = []string{render.Dim(row.provider.GetDisplayName(), look), "", p.stateWords(row.provider)}
					default:
						cells[i] = []string{row.provider.GetDisplayName(), "", p.stateWords(row.provider)}
					}
				}
				made, madeOK = key, true
			}
			return cells
		},
		Group: func(i int) string {
			if shown[i].provider == nil {
				return ""
			}
			return heading(rank(shown[i].provider))
		},
		Words: func(i int) string {
			if entry := shown[i].provider; entry != nil {
				return entry.GetDescription() + " " + entry.GetName() + " " + strings.Join(entry.GetAliases(), " ")
			}
			return "add new connect"
		},
		Detail: func(i int) []string {
			if shown[i].provider == nil {
				return nil
			}
			return p.describe(shown[i].provider)
		},
		Facts: func(i int) []render.Fact {
			if entry := shown[i].provider; entry != nil {
				return providerFacts(entry, p.kit.Env.Theme)
			}
			return nil
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "") },
		Free:  map[string]bool{"hub.refresh": true, "hub.add": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case i < 0 || i >= len(shown):
				return []wm.Hint{{Action: "hub.add", Label: "add"}}
			case shown[i].provider == nil:
				return []wm.Hint{{Action: "hub.use", Label: "add"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "hub.remove", Label: "remove"}, {Action: "hub.add", Label: "add"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if shown[i].provider == nil {
					return p.add()
				}
				return p.show(shown[i].provider.GetName())
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if entry := shown[i].provider; entry != nil {
					return p.remove(l, entry)
				}
				return nil
			},
			"hub.add":     func(*cards.List, int) tea.Cmd { return p.add() },
			"hub.refresh": func(*cards.List, int) tea.Cmd { return p.load("") },
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.options = configapp.NewRows(p.kit, hub, p.settings, p.profile)
	p.lent = configapp.NewRows(p.kit, hub, p.settings, profile.Default)
	if search != "" {
		p.list.Filter(search)
	}
	cmds := []tea.Cmd{cmd, p.load(""), p.options.Load(nil)}
	// Opens the focused provider page immediately with a loading state until providers load.
	if p.focus != "" {
		p.early = p.focus
		cmds = append(cmds, p.show(p.focus))
	}
	return tea.Batch(cmds...)
}

// remove confirms and deletes a provider along with its accounts.
func (p *providers) remove(l *cards.List, entry *providerv1.Provider) tea.Cmd {
	text := "Remove " + entry.GetDisplayName() + "? Referencing settings and sessions will be cleared."
	if n := len(entry.GetAccounts()); n > 0 {
		text = "Remove " + entry.GetDisplayName() + " and its " + strs.Count(n, "account") + "? Referencing settings and sessions will be cleared."
	}
	l.Confirm(cards.Question{Text: text, Verb: "Remove", Deletes: true}, func() tea.Cmd {
		p.hub.Busy("Removing " + entry.GetDisplayName() + "...")
		return tui.Call(p.hub, func() (*providerv1.RemoveResponse, error) {
			return p.service.Remove(p.kit.Env.Ctx, &providerv1.RemoveRequest{Profile: p.profile, Provider: entry.GetName()})
		}, func(removed *providerv1.RemoveResponse) tea.Cmd {
			return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(removed.GetSaid()), p.kit.Set(providerconfig.Key, "removed:"+entry.GetName()), p.load(""), p.options.Load(nil))
		})
	})
	return nil
}

// load reloads the providers list and selects selected.
func (p *providers) load(selected string) tea.Cmd { return p.reload(selected, nil) }

// reload reloads providers, runs then on success, and keeps prior rows if a refresh fails.
func (p *providers) reload(selected string, then func() tea.Cmd) tea.Cmd {
	p.reads++
	read := p.reads
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.List(p.kit.Env.Ctx, &providerv1.ListRequest{Profile: p.profile})
		rows := response.GetProviders()
		if err == nil {
			p.names.keep(p.profile, rows)
		}
		slices.SortStableFunc(rows, func(a, b *providerv1.Provider) int {
			return cmp.Or(cmp.Compare(rank(a), rank(b)), strings.Compare(strings.ToLower(a.GetDisplayName()), strings.ToLower(b.GetDisplayName())))
		})
		byName := make(map[string]*providerv1.Provider, len(rows))
		for _, entry := range rows {
			byName[entry.GetName()] = entry
		}
		return func() tea.Cmd {
			first := !p.settled
			p.settled = true
			// Discard stale responses from superseded list requests.
			if read > p.listed {
				p.err, p.loaded = err, true
				if err == nil {
					p.rows, p.byName, p.listed = rows, byName, read
					p.primary, p.primaryModel = response.GetPrimaryProvider(), response.GetPrimaryModel()
				}
				p.gen++
			}
			p.list.Refresh()
			var opened tea.Cmd
			placed, found := false, false
			for i, entry := range p.rows {
				if entry.GetName() == selected && !p.list.Filtered() {
					placed = p.list.Select(i)
				}
				if p.focus != "" && entry.GetName() == p.focus {
					placed, found = p.list.Select(i), true
					if p.early != entry.GetName() {
						opened = p.show(entry.GetName())
					}
					// Syncs the page title in case the cached display name changed.
					for _, view := range p.views.Lists() {
						if view.Key() == "providers:"+entry.GetName() {
							view.Retitle(entry.GetDisplayName())
						}
					}
					if p.account != "" {
						opened = tea.Batch(opened, p.accountPage(entry.GetName(), p.account))
					}
				}
			}
			p.views.Refresh()
			switch {
			case err != nil:
				opened = p.hub.Fail(lang.Reason(err))
			case p.focus != "" && !found:
				// Close any optimistically opened page if the provider does not exist.
				if p.early != "" {
					opened = p.closeView("providers:" + p.early)
				}
				opened = tea.Batch(opened, p.hub.Fail("Provider "+p.focus+" not found in this profile."))
			case p.focusPage != "":
				opened = p.openPluginPage(p.focusSpec, p.focusPage)
			case p.adding != "":
				opened = p.addOf(p.adding)
			case first && len(p.rows) == 0 && !p.list.Filtered():
				opened = p.add()
			case first && !placed && len(p.rows) > 0 && !p.list.Filtered():
				p.list.Select(0)
			}
			p.focus, p.account, p.focusSpec, p.focusPage, p.adding, p.early = "", "", "", "", "", ""
			// Refresh sign-in status for any open provider pages.
			if err == nil {
				opened = tea.Batch(opened, p.rereadSigned())
			}
			// Reload default profile settings when providers borrow its accounts.
			if err == nil && p.lent != nil && slices.ContainsFunc(p.rows, func(entry *providerv1.Provider) bool { return lender(entry) != "" }) {
				opened = tea.Batch(opened, p.lent.Load(nil))
			}
			if then != nil && err == nil {
				return tea.Batch(opened, then())
			}
			return opened
		}
	})
}

// find returns the cached provider entry by name, or nil if absent.
func (p *providers) find(name string) *providerv1.Provider {
	return p.byName[name]
}

// openPluginPage opens a plugin-registered page matching spec and title over the hub.
func (p *providers) openPluginPage(spec, title string) tea.Cmd {
	for _, c := range p.connectors {
		if c.Spec != spec {
			continue
		}
		for _, pg := range c.Pages {
			if pg.Title != title {
				continue
			}
			var entry *providerv1.Provider
			for _, candidate := range p.rows {
				if candidate.GetSpec() == spec {
					entry = candidate
					break
				}
			}
			if entry != nil {
				return tea.Batch(p.show(entry.GetName()), pg.Open(p.kit, p.hub, p.profile, entry))
			}
			return pg.Open(p.kit, p.hub, p.profile, nil)
		}
	}
	return nil
}

// Ready reports whether the server marks entry as ready for requests.
func Ready(entry *providerv1.Provider) bool {
	return entry.GetReady()
}

// rank returns the sort group index for entry: 0 ready, 1 not connected, 2 unusable, 3 disabled.
func rank(entry *providerv1.Provider) int {
	switch {
	case entry.GetDisabled():
		return 3
	case Ready(entry):
		return 0
	case !entry.GetUsable():
		return 2
	}
	return 1
}

// heading returns the section title for a provider group rank.
func heading(rank int) string {
	switch rank {
	case 0:
		return "Ready to use"
	case 2:
		return "Unavailable"
	case 3:
		return "Turned off"
	}
	return "Not connected"
}

// offWord is the status label for a disabled provider.
const offWord = "Off"

// stateOf returns "Off" for disabled providers, or entry.GetState() otherwise.
func stateOf(entry *providerv1.Provider) string {
	if entry.GetDisabled() {
		return offWord
	}
	return entry.GetState()
}

// stateWords returns the styled provider status label.
func (p *providers) stateWords(entry *providerv1.Provider) string {
	switch t := p.kit.Env.Theme; {
	case entry.GetDisabled():
		return render.Dim(offWord, t)
	case Ready(entry):
		return render.Good(entry.GetState(), t)
	default:
		return render.Warm(entry.GetState(), t)
	}
}

// describe formats detail blocks for entry.
func (p *providers) describe(entry *providerv1.Provider) []string {
	var blocks [][]string
	if about := entry.GetDescription(); about != "" {
		blocks = append(blocks, []string{about})
	}
	if standing := entry.GetStanding(); standing != "" && standing != entry.GetDescription() && strings.TrimSuffix(standing, ".") != entry.GetState() {
		blocks = append(blocks, []string{standing})
	}
	if entry.GetHidden() {
		blocks = append(blocks, []string{render.Dim("Hidden from model list.", p.kit.Env.Theme)})
	}
	if entry.GetDisabled() {
		blocks = append(blocks, []string{render.Dim("Provider is turned off and will not accept requests or list models until enabled.", p.kit.Env.Theme)})
	}
	return render.Blocks(blocks...)
}

// providerFacts returns labeled summary facts for entry.
func providerFacts(entry *providerv1.Provider, t theme.Theme) []render.Fact {
	base := ""
	if entry.GetOwn() {
		base = entry.GetBaseUrl()
	}
	return []render.Fact{{Label: "Default model", Value: entry.GetDefaultModel()}, {Label: "Address", Value: base},
		{Label: "Account use", Value: glance(entry.GetAccountUsage(), t)}}
}

// modeWords returns the display label for an API mode value.
func modeWords(mode string) string {
	for _, option := range providerconfig.Modes() {
		if option.Value == mode && option.Value != "" {
			return option.Title
		}
	}
	return strings.ReplaceAll(mode, "_", " ")
}
