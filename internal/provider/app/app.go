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

// Screen identifies the providers screen, the Providers area page
const Screen = "providers"

// ModelList identifies the model list screen, the Model list area page
const ModelList = "models"

// LoginsOf starts a providers screen argument that opens the page for the provider name after the prefix, such as logins:vendor-a
const LoginsOf = "logins:"

// AccountOf starts a providers screen argument that opens an account page. The provider name and the account name follow the prefix,
// such as account:vendor-a:work
const AccountOf = "account:"

// AddOf starts a providers screen argument that starts adding a provider with the kind after the prefix, such as add:vendor-a
const AddOf = "add:"

// PageOf starts a providers screen argument that opens a plugin subpage for a provider spec, such as page:vendor-a:Models
const PageOf = "page:"

// LimitOf starts a model list argument that opens the limits for one model. The provider name and the model follow the prefix, such
// as limit:vendor-a:vendor/model-b
const LimitOf = "limit:"

type screens struct {
	connectors *Connectors
	// names caches provider display names by profile and then by provider name, and every listing refreshes it
	names *names
	// getenv returns a profile environment variable on this computer, using the window profile when profile is empty. Sign-ins run by
	// the window on this computer read these variables
	getenv func(profile, name string) string
}

func Register(host *app.App, connectors *Connectors) {
	host.Register(screens{connectors: connectors, names: &names{shown: map[string]map[string]string{}}, getenv: host.Getenv})
}

// names keeps the provider display names from each listing, so a row that mentions a provider can show its display name at once
type names struct {
	mu    sync.Mutex
	shown map[string]map[string]string
	// Listings kept so far, which moves each time a name may have changed
	kept atomic.Uint64
}

// keep stores the provider display names from one profile listing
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

// seen returns the count of listings kept so far. Rows that show display names compare it to decide when to rebuild
func (n *names) seen() uint64 { return n.kept.Load() }

// has reports whether the last listing for the profile includes a provider with the id
func (n *names) has(profile, id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, ok := n.shown[profile][id]
	return ok
}

// of returns the display name for the provider id, or the id itself when no listing includes that provider, and reports whether a
// listing for the profile was kept
func (n *names) of(profile, id string) (string, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	kept, ok := n.shown[profile]
	return cmp.Or(kept[id], id), ok
}

func (s screens) Screens(conn *connect.Client) []tui.Screen {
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
			// A provider page opens straight away when the argument asks for it, for example from the question about an exhausted account.
			// An account page and the add flow for a provider kind also open straight away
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
			// The limits page for one model opens over the model list. The provider name and the model follow LimitOf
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
	// profile is the profile for these providers. Empty selects the profile in use
	profile string
	// focus is the provider with the page that opens once the providers are read, and account is the provider account with the page that
	// opens over the provider page. Both are empty when no page should open
	focus, account       string
	focusSpec, focusPage string
	// adding is the provider kind to start adding once the providers are read, or empty to add nothing
	adding         string
	returnAfterAdd bool
	// early is the provider with the page that opened before the first provider reading arrived, because a requested page opens at once
	early string
	hub   *cards.Hub
	list  *cards.List
	rows  []*providerv1.Provider
	// Providers as last read by their names
	byName map[string]*providerv1.Provider
	// gen counts the changes to the first view inputs so far: the providers, whether they were read and why a reading failed
	gen uint64
	// reads counts the provider readings started so far, and listed is the latest reading with a listed answer. An answer that arrives
	// after the answer to a later reading lists nothing
	reads, listed int
	// limits caches the per-model time limits decoded for a provider, with the source setting
	limits decodedLimits
	// options draws and changes setting rows like the Settings screen
	options *configapp.Rows
	// lent draws and changes the settings of the default profile, whose choice among its accounts a provider that borrows them takes
	lent *configapp.Rows
	// Lists over the first one, refreshed whenever the providers are read
	views  cards.Watched
	loaded bool
	err    error
	// Whether the first reading was handled, which opens the kinds to add on a profile with no provider
	settled bool
	// signed has the sign-in details for each provider with an open page, keyed by provider name
	signed map[string]*signedIn
	// getenv returns a profile environment variable on this computer, using the window profile when profile is empty. Sign-ins run by
	// the page on this computer read these variables
	getenv func(profile, name string) string
	// primary and primaryModel are the provider and model new sessions of the profile start on, as the last listing read them
	primary, primaryModel string
}

// env returns an environment variable from the page profile on this computer. Sign-ins that the page runs here read these variables,
// for example to find a proxy
func (p *providers) env(name string) string {
	return p.getenv(p.profile, name)
}

// lender returns the profile whose accounts the provider borrows, having none of its own, empty for a provider that borrows none
func lender(entry *providerv1.Provider) string {
	if accounts := entry.GetAccounts(); len(accounts) > 0 {
		return accounts[0].GetFromProfile()
	}
	return ""
}

// optionsOf returns the rows that draw and change the setting of a provider page option: the default profile's for how a provider that
// borrows that profile's accounts chooses among them, which its requests and its account verbs take, otherwise the page's own
func (p *providers) optionsOf(entry *providerv1.Provider, option string) *configapp.Rows {
	if p.lent != nil && lender(entry) != "" && (option == optionUsed || option == optionExhausted) {
		return p.lent
	}
	return p.options
}

// root is a first view row: a profile provider, or the add row when provider is nil.
type root struct {
	provider *providerv1.Provider
}

// roots returns the first view rows: the providers, then the add row. The list is empty before the first reading and after
// readings that all failed, so the page shows that it is reading or why it could not read. Rows from an earlier reading stay listed when a
// later reading fails.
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

// rootKey records the inputs that built the first view rows: the gen counter and the theme
type rootKey struct {
	gen  uint64
	look theme.ID
}

// open shows the area's page: the providers grouped by state, and the add row, always last.
func (p *providers) open(search string) tea.Cmd {
	t := p.kit.Env.Theme
	var shown []root
	// Rows returns the last built cells again while the inputs recorded in made stay the same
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
				return providerFacts(entry)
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
	// The requested provider page opens at once and shows a loading state until the providers are read
	if p.focus != "" {
		p.early = p.focus
		cmds = append(cmds, p.show(p.focus))
	}
	return tea.Batch(cmds...)
}

// remove asks before it removes a provider and the provider's accounts, then removes it and reports what was cleared.
func (p *providers) remove(l *cards.List, entry *providerv1.Provider) tea.Cmd {
	text := "Remove " + entry.GetDisplayName() + "? Settings and sessions that use it are cleared."
	if n := len(entry.GetAccounts()); n > 0 {
		text = "Remove " + entry.GetDisplayName() + " and its " + strs.Count(n, "account") + "? Settings and sessions that use it are cleared."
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

// load reads the providers again and lists them by name in three groups: ready to use, not connected, and unusable. The cursor moves
// to the provider named selected. When the first reading has no such provider, the cursor moves to the first provider. A profile without
// providers opens the kinds to add on the first reading
func (p *providers) load(selected string) tea.Cmd { return p.reload(selected, nil) }

// reload reads the providers like load, then runs then after the reading succeeds. A reading that fails shows the reason and keeps the
// earlier rows listed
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
			// An answer that arrives after the answer to a later reading lists nothing, because the later answer is newer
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
					// The page that opened at once took the name the last listing gave, which this one may show otherwise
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
				// The page opened at once for a provider the profile turned out not to have closes again
				if p.early != "" {
					opened = p.closeView("providers:" + p.early)
				}
				opened = tea.Batch(opened, p.hub.Fail("There is no provider "+p.focus+" in this profile."))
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
			// The open pages update their sign-in details from the new reading, for example after the user picks, removes or renews an account
			if err == nil {
				opened = tea.Batch(opened, p.rereadSigned())
			}
			// The settings of the default profile are read again with the providers while a provider borrows its accounts, as they hold how
			// that provider chooses among them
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

// find returns the profile provider with the name from the last reading, or nil when that provider is gone
func (p *providers) find(name string) *providerv1.Provider {
	return p.byName[name]
}

// openPluginPage opens a plugin-registered page matching spec and title over the hub (and the provider page when one exists).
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

// Whether the agent can use the provider now, by the one test the server makes for this page, the model picker and the agent alike
func Ready(entry *providerv1.Provider) bool {
	return entry.GetReady()
}

// Place of a provider in the list: ready to use, then not connected, then those that can't be used, then those turned off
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

// heading returns the group heading for providers with the given rank
func heading(rank int) string {
	switch rank {
	case 0:
		return "Ready to use"
	case 2:
		return "Can't be used yet"
	case 3:
		return "Turned off"
	}
	return "Not connected"
}

// offWord is the state of a provider turned off, which takes no requests and lists no models until it is turned on
const offWord = "Off"

// stateOf returns the provider state in words: Off for a provider turned off, otherwise the state that the server reports
func stateOf(entry *providerv1.Provider) string {
	if entry.GetDisabled() {
		return offWord
	}
	return entry.GetState()
}

// stateWords returns the provider state in words, dim for a provider turned off and in a warm color while the provider is not ready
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

// describe returns the detail lines for a provider, separated into distinct blocks.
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
		blocks = append(blocks, []string{render.Dim("Turned off. It takes no requests and lists no models until it is turned on.", p.kit.Env.Theme)})
	}
	return render.Blocks(blocks...)
}

// providerFacts returns a provider's labeled values: its default model, its own address, and its account's remaining use.
func providerFacts(entry *providerv1.Provider) []render.Fact {
	base := ""
	if entry.GetOwn() {
		base = entry.GetBaseUrl()
	}
	return []render.Fact{{Label: "Default model", Value: entry.GetDefaultModel()}, {Label: "Address", Value: base},
		{Label: "Account use", Value: glance(entry.GetAccountUsage())}}
}

// modeWords returns the Request format option title for mode, or mode with spaces for underscores when no option matches
func modeWords(mode string) string {
	for _, option := range providerconfig.Modes() {
		if option.Value == mode && option.Value != "" {
			return option.Title
		}
	}
	return strings.ReplaceAll(mode, "_", " ")
}
