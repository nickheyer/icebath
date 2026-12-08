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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the providers of the profile, the page of the Providers area
const Screen = "providers"

// Screen of the model list, the page of the Model list area
const ModelList = "models"

// Start of the argument of the providers screen that opens the page of the provider named after it, such as logins:anthropic
const LoginsOf = "logins:"

// Start of the argument of the providers screen that opens the page of an account, the provider then the account after it, such as
// account:anthropic:work
const AccountOf = "account:"

// Start of the argument of the providers screen that starts adding a provider of the kind named after it, such as add:openrouter
const AddOf = "add:"

// Start of the argument of the providers screen that opens a plugin subpage for a provider spec, such as page:llamacpp:Models & engine
const PageOf = "page:"

// Start of the argument of the model list that opens the limits of one model, the provider then the model after it, such as
// limit:openrouter:vendor/model-b
const LimitOf = "limit:"

type screens struct {
	connectors *Connectors
	// Names providers are shown by, by profile and then by their names there, read with every listing
	names *names
	// Variable a profile has on this computer, the window's profile for an empty name, which the sign-ins the window runs here read
	getenv func(profile, name string) string
}

func Register(host *app.App, connectors *Connectors) {
	host.Register(screens{connectors: connectors, names: &names{shown: map[string]map[string]string{}}, getenv: host.Getenv})
}

// Names providers are shown by, kept from the listings so a row that names one can say it at once
type names struct {
	mu    sync.Mutex
	shown map[string]map[string]string
	// Listings kept so far, which moves each time a name may have changed
	kept atomic.Uint64
}

// Keeps the names of the providers of a listing of the profile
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

// Count of the listings kept so far, which rows that show names keep what they made by
func (n *names) seen() uint64 { return n.kept.Load() }

// Whether the last listing of the profile names a provider of the id
func (n *names) has(profile, id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, ok := n.shown[profile][id]
	return ok
}

// Name the provider is shown by, its own name while no listing named it, and whether a listing of the profile was kept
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
			// The page of one provider opens straight away, as the question of an account that ran out asks. So does the page of one of its
			// accounts, or adding a provider of one kind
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
			// The limits of one model open over the page, the provider then the model after LimitOf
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
	// Profile the providers are of, the one in use when empty
	profile string
	// Provider whose page opens once the providers are read, empty for none, and the account of it whose page opens over it
	focus, account       string
	focusSpec, focusPage string
	// Kind of provider whose adding starts once the providers are read, empty for none
	adding         string
	returnAfterAdd bool
	// Provider whose page opened before the providers were first read, as the page asked for opens at once
	early string
	hub   *cards.Hub
	list  *cards.List
	rows  []*providerv1.Provider
	// Providers as last read by their names
	byName map[string]*providerv1.Provider
	// Changes of what the first view lists so far: the providers, whether they were read and why not
	gen uint64
	// Readings of the providers started so far, and the latest of them whose answer is listed, so an answer that comes after a later one
	// lists nothing
	reads, listed int
	// Time limits by model of a provider as last decoded, and the setting they were decoded from
	limits decodedLimits
	// Option rows of the settings, as Settings draws and changes them
	options *configapp.Rows
	// Lists over the first one, refreshed whenever the providers are read
	views  cards.Watched
	loaded bool
	err    error
	// Whether the first reading was handled, which opens the kinds to add on a profile with no provider
	settled bool
	// What each provider whose page opened signs in with, by its name
	signed map[string]*signedIn
	// Variable a profile has on this computer, the window's profile for an empty name, which the sign-ins the page runs here read
	getenv func(profile, name string) string
}

// Variable the profile of the page has on this computer, which a sign-in the page runs here reads, such as for its proxy
func (p *providers) env(name string) string {
	return p.getenv(p.profile, name)
}

// root is a row of the first view: a profile provider, or the add row when provider is nil.
type root struct {
	provider *providerv1.Provider
}

// roots returns the rows of the first view: the providers, then the add row. The list is empty before the first reading and after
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

// What the rows of the first view were made of: the providers as read and the look
type rootKey struct {
	gen  uint64
	look theme.ID
}

// open shows the area's page: the providers grouped by state, and the add row, always last.
func (p *providers) open(search string) tea.Cmd {
	t := p.kit.Env.Theme
	var shown []root
	// Rows as last made and what they were made of, handed back as the very rows while neither changed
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
					if row.provider == nil {
						cells[i] = []string{"Add a provider", render.Dim(look.Glyphs.Forward, look), ""}
						continue
					}
					cells[i] = []string{row.provider.GetDisplayName(), "", p.stateWords(row.provider)}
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
	if search != "" {
		p.list.Filter(search)
	}
	cmds := []tea.Cmd{cmd, p.load(""), p.options.Load(nil)}
	// The page of the provider asked for opens at once, saying it is loading until the providers are read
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

// Reads the providers again, those ready to use first, then those not connected, then those that can't be used, each by name. The one
// named selected is in hand, the first provider when none is. A profile with no provider opens the kinds to add on the first reading
func (p *providers) load(selected string) tea.Cmd { return p.reload(selected, nil) }

// Reads the providers as load does, then runs then once they were read. A reading that fails says why and leaves what was read before
// listed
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
			// An answer that comes after the answer of a later reading lists nothing, the later one being newer
			if read > p.listed {
				p.err, p.loaded = err, true
				if err == nil {
					p.rows, p.byName, p.listed = rows, byName, read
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
				opened = p.hub.Fail(tui.Reason(err))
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
			// What the pages that are open say of the sign-in follows what was just read, such as an account picked, removed or renewed
			if err == nil {
				opened = tea.Batch(opened, p.rereadSigned())
			}
			if then != nil && err == nil {
				return tea.Batch(opened, then())
			}
			return opened
		}
	})
}

// Provider of the profile with the name as last read, nil when it is gone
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

// Place of a provider in the list: ready to use, then not connected, then those that can't be used
func rank(entry *providerv1.Provider) int {
	switch {
	case Ready(entry):
		return 0
	case !entry.GetUsable():
		return 2
	}
	return 1
}

// Heading of the providers of a rank
func heading(rank int) string {
	switch rank {
	case 0:
		return "Ready to use"
	case 2:
		return "Can't be used yet"
	}
	return "Not connected"
}

// State of a provider as its row says it, by the one function of the server, warm while it is not ready
func (p *providers) stateWords(entry *providerv1.Provider) string {
	if Ready(entry) {
		return render.Good(entry.GetState(), p.kit.Env.Theme)
	}
	return render.Warm(entry.GetState(), p.kit.Env.Theme)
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

// Format of requests of a provider in words, as the Request format setting names it
func modeWords(mode string) string {
	for _, option := range providerconfig.Modes() {
		if option.Value == mode && option.Value != "" {
			return option.Title
		}
	}
	return strings.ReplaceAll(mode, "_", " ")
}
