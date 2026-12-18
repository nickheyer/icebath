// Package app implements the Autofill vault settings screen, item/key/manager subpages, and add-item flow.
package app

import (
	"cmp"
	"slices"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/vault"
	vaultconfig "github.com/nickheyer/icebath/v2/internal/vault/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	vaultv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/vault/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/vault/v1/vaultv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the vault screen and settings area identifier.
const Screen = "vault"

// Screen sub-route arguments for opening the vault key page or a specific item.
const (
	KeyOf  = "key"
	ItemOf = "item:"
)

// Display labels, headings, and descriptions keyed by item kind.
var (
	kinds = sync.OnceValue(func() map[string]string {
		return map[string]string{"login": "account", "payment": "card", "address": "address"}
	})
	titles = sync.OnceValue(func() map[string]string {
		return map[string]string{"login": "Account", "payment": "Card", "address": "Address"}
	})
	headings = sync.OnceValue(func() map[string]string {
		return map[string]string{"login": "Accounts", "payment": "Cards", "address": "Addresses"}
	})
	purposes = sync.OnceValue(func() map[string]string {
		return map[string]string{"login": "Sign in to a site with a saved username and password", "payment": "Fill in card details at checkout",
			"address": "Fill in an address on a web form"}
	})
)

const managersHeading = "Password managers"

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := vaultv1connect.NewVaultServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	return []tui.Screen{{
		ID:    Screen,
		Group: tui.GroupSecrets,
		Order: 20,
		Title: "Autofill vault",
		Short: "Manage accounts, cards and addresses for autofill",
		Slash: []string{"vault"},
		Usage: "[@profile] [password manager, key or words to search]",
		Area:  vaultconfig.Key,
		Pages: func(kit *tui.Kit, name string) []tui.Page { return vaultPages(kit, service, name) },
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, target := profile.Split(argument)
			return (&page{kit: kit, service: service, settings: settings, profile: name}).open(target)
		},
	}}
}

// page stores shared state for the vault screen and its subpages.
type page struct {
	kit      *tui.Kit
	service  vaultv1connect.VaultServiceClient
	settings configv1connect.ConfigServiceClient
	// Target profile name (empty uses the active profile).
	profile string
	hub     *cards.Hub
	root    *cards.List
	options *configapp.Rows
	views   cards.Watched
	state   *vaultv1.ListResponse
	// Cached root view rows from the last read (nil before first load or on error).
	listed []row
	loaded bool
	err    error
	opened bool
	// Monotonic request IDs for list refreshes, where told tracks the active busy-spinner refresh.
	asked, heard, told uint64
	// Busy notification handle for an active refresh.
	note int
}

// row represents an entry in the root vault list.
type row struct {
	item   *vaultv1.Item
	add    bool
	source *vaultv1.Source
	lock   bool
	key    bool
}

func (p *page) open(target string) tea.Cmd {
	t := p.kit.Env.Theme
	var shown []row
	// Cache rendered cell slices per read generation and theme.
	var cells [][]string
	var made uint64
	var look theme.ID
	p.root = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Autofill vault",
		Glyph:   t.Glyphs.Keys,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			return []string{"Autofill forms without exposing passwords or card numbers."}
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			if cells != nil && made == p.heard && look == p.kit.Env.Theme.ID() {
				return cells
			}
			made, look, shown = p.heard, p.kit.Env.Theme.ID(), p.listed
			cells = make([][]string, len(shown))
			for i, r := range shown {
				cells[i] = p.cells(r)
			}
			return cells
		},
		Group: func(i int) string {
			switch r := shown[i]; {
			case r.item != nil:
				return headings()[r.item.GetKind()]
			case r.add && i > 0 && shown[i-1].item != nil:
				return headings()[shown[i-1].item.GetKind()]
			case r.add:
				return ""
			case r.source != nil, r.lock:
				return managersHeading
			}
			return "This vault"
		},
		Words: func(i int) string {
			if item := shown[i].item; item != nil {
				return kinds()[item.GetKind()] + " " + item.GetSource() + " " + item.GetOrigin() + " " + item.GetIdentifier()
			}
			return ""
		},
		Detail: func(i int) []string { return p.detail(shown[i]) },
		Empty:  func() string { return tui.Waiting(p.loaded, p.err, "") },
		Free:   map[string]bool{"hub.add": true, "hub.refresh": true},
		OnFocus: func(*cards.List) tea.Cmd {
			if !p.opened || p.hub.Depth() > 0 {
				return nil
			}
			p.opened = false
			return p.load(nil)
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return []wm.Hint{{Action: "hub.add", Label: "add"}}
			}
			return p.hints(shown[i])
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				switch r := shown[i]; {
				case r.item != nil && r.item.GetLocal():
					p.opened = true
					return p.itemPage(r.item)
				case r.item != nil:
					return nil
				case r.add:
					return p.add()
				case r.source != nil:
					p.opened = true
					return p.managerPage(r.source.GetName())
				case r.lock:
					return p.change("Locking every password manager...", func() (string, error) {
						_, err := p.service.Lock(p.kit.Env.Ctx, &vaultv1.LockRequest{Profile: p.profile})
						return "All password managers locked. Unlock a manager when needed for sign-in.", err
					})
				}
				p.opened = true
				return p.keyPage()
			},
			"hub.add":     func(*cards.List, int) tea.Cmd { return p.add() },
			"hub.remove":  func(l *cards.List, i int) tea.Cmd { return p.remove(l, shown[i].item) },
			"hub.refresh": func(*cards.List, int) tea.Cmd { return p.again() },
		},
	})
	p.root.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.root)
	p.hub = hub
	p.options = configapp.NewRows(p.kit, hub, p.settings, p.profile)
	p.watch(p.root)
	// Option rows belong to password manager subpages and refresh independently.
	return tea.Batch(cmd, p.options.Load(nil), p.load(func() tea.Cmd { return p.reach(target) }))
}

// take stores the latest vault response and rebuilds the root list rows.
func (p *page) take(state *vaultv1.ListResponse) {
	p.state = state
	items := slices.Clone(state.GetItems())
	slices.SortStableFunc(items, func(a, b *vaultv1.Item) int {
		return cmp.Compare(place(a.GetKind()), place(b.GetKind()))
	})
	rows := make([]row, 0, len(items)+len(state.GetSources())+3)
	for _, item := range items {
		rows = append(rows, row{item: item})
	}
	rows = append(rows, row{add: true})
	unlocked := false
	for _, source := range state.GetSources() {
		rows = append(rows, row{source: source})
		unlocked = unlocked || source.GetState() == "on" && !source.GetLocked() && !source.GetReady()
	}
	if unlocked {
		rows = append(rows, row{lock: true})
	}
	p.listed = append(rows, row{key: true})
}

// place returns the sort index of kind in vault.Kinds (unknown kinds sort last).
func place(kind string) int {
	if at := slices.Index(vault.Kinds, kind); at >= 0 {
		return at
	}
	return len(vault.Kinds)
}

func (p *page) cells(r row) []string {
	t := p.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch {
	case r.item != nil:
		parts := []string{r.item.GetIdentifier(), r.item.GetOrigin()}
		if !r.item.GetLocal() {
			parts = append(parts, "from "+r.item.GetSource())
		}
		return []string{r.item.GetLabel(), "", render.Dim(strings.Join(filled(parts), " · "), t)}
	case r.add:
		return []string{"Add an item", opens, ""}
	case r.source != nil:
		return []string{r.source.GetDisplayName(), "", managerWords(r.source, t)}
	case r.lock:
		return []string{"Lock", "", ""}
	}
	return []string{"Key", opens, keyWords(p.state.GetKey())}
}

// withArticle prepends "A " or "An " to word.
func withArticle(word string) string {
	if word != "" && strings.ContainsRune("aeiou", rune(word[0])) {
		return "An " + word
	}
	return "A " + word
}

// filled filters out empty strings.
func filled(texts []string) []string {
	var out []string
	for _, text := range texts {
		if text != "" {
			out = append(out, text)
		}
	}
	return out
}

// keyWords formats a short summary of the vault key location.
func keyWords(key *vaultv1.Key) string {
	switch key.GetStorage() {
	case "file":
		return "In a file"
	case "keychain":
		return "In the keychain"
	}
	return "Not created yet"
}

// detail returns the detail pane lines for row r.
func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.item != nil:
		item := r.item
		var blocks [][]string
		blocks = append(blocks, []string{withArticle(kinds()[item.GetKind()]) + " for " + item.GetOrigin() + "."})
		if item.GetOtp() {
			blocks = append(blocks, []string{"Includes authenticator code autofill."})
		}
		if !item.GetLocal() {
			blocks = append(blocks, []string{render.Dim("Edit in "+item.GetSource()+".", t)})
		}
		return render.Blocks(blocks...)
	case r.add:
		return []string{"Save an account, card or address for autofill."}
	case r.source != nil:
		return []string{"Manage autofill for " + r.source.GetDisplayName() + "."}
	case r.lock:
		return []string{"Lock all password managers until unlocked again."}
	}
	return []string{"Choose where to store the vault encryption key."}
}

func (p *page) hints(r row) []wm.Hint {
	switch {
	case r.item != nil && r.item.GetLocal():
		return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "hub.add", Label: "add"}, {Action: "hub.remove"}}
	case r.item != nil:
		return []wm.Hint{{Action: "hub.add", Label: "add"}}
	case r.add:
		return []wm.Hint{{Action: "hub.use", Label: "add"}}
	case r.lock:
		return []wm.Hint{{Action: "hub.use", Label: "lock all"}, {Action: "hub.add", Label: "add"}}
	}
	return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "hub.add", Label: "add"}}
}

// reach navigates to target (key page, local item, manager page, or search filter).
func (p *page) reach(target string) tea.Cmd {
	if target = strings.TrimSpace(target); target == "" {
		return nil
	}
	if strings.EqualFold(target, KeyOf) {
		p.opened = true
		return p.keyPage()
	}
	if handle, ok := strings.CutPrefix(target, ItemOf); ok {
		for _, item := range p.state.GetItems() {
			if item.GetHandle() == handle && item.GetLocal() {
				p.opened = true
				return p.itemPage(item)
			}
		}
		return p.hub.Fail("That item is no longer in this vault.")
	}
	for _, source := range p.state.GetSources() {
		if strings.EqualFold(source.GetName(), target) || strings.EqualFold(source.GetDisplayName(), target) {
			p.opened = true
			return p.managerPage(source.GetName())
		}
	}
	p.root.Filter(target)
	return nil
}

// load fetches the vault listing, discards stale responses, refreshes views, and runs then.
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	p.asked++
	at := p.asked
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.List(p.kit.Env.Ctx, &vaultv1.ListRequest{Profile: p.profile})
		return func() tea.Cmd {
			// Clear the refresh spinner once its request (or a newer one) completes.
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
			p.loaded, p.err, p.listed = true, err, nil
			if err == nil {
				p.take(response)
			}
			p.refresh()
			switch {
			case err != nil:
				return p.hub.Fail(lang.Reason(err))
			case then == nil:
				return nil
			}
			return then()
		}
	})
}

// again triggers a user-initiated refresh with a busy indicator.
func (p *page) again() tea.Cmd {
	p.note = p.hub.Busy("Refreshing the vault...")
	cmd := p.load(nil)
	p.told = p.asked
	return tea.Batch(cmd, p.options.Load(nil))
}

// refresh redraws all tracked list views.
func (p *page) refresh() {
	p.views.Refresh()
}

// watch registers a list view for automatic refreshes.
func (p *page) watch(view *cards.List) {
	p.views.Add(view)
	p.options.Watch(view)
}

// change executes a mutation with a busy indicator, then displays the result and reloads.
func (p *page) change(busy string, work func() (string, error)) tea.Cmd {
	p.hub.Busy(busy)
	return tui.Call(p.hub, work, func(note string) tea.Cmd {
		return tea.Batch(p.hub.Done(note), p.load(nil))
	})
}

// source looks up a password manager by name in the cached listing.
func (p *page) source(name string) *vaultv1.Source {
	for _, source := range p.state.GetSources() {
		if source.GetName() == name {
			return source
		}
	}
	return nil
}

// remove prompts for confirmation and deletes a local vault item.
func (p *page) remove(l *cards.List, item *vaultv1.Item) tea.Cmd {
	if item == nil || !item.GetLocal() {
		return nil
	}
	question := cards.Question{Text: "Remove " + item.GetLabel() + "? The agent can no longer fill it in, and its contents are permanently deleted.",
		Verb: "Remove", Deletes: true}
	l.Confirm(question, func() tea.Cmd {
		return p.change("Removing "+item.GetLabel()+"...", func() (string, error) {
			_, err := p.service.Remove(p.kit.Env.Ctx, &vaultv1.RemoveRequest{Profile: p.profile, Handle: item.GetHandle()})
			return "Removed " + item.GetLabel() + ".", err
		})
	})
	return nil
}

// sectionOptions returns visible settings and an optional advanced-settings row for section.
func (p *page) sectionOptions(section string, leave ...string) (shown []*configv1.Setting, advanced []string, open func() tea.Cmd) {
	everyday, rare := p.options.Own(section, leave...)
	if cells, open, ok := p.options.OwnAdvanced(section, leave...); ok {
		return everyday, cells, open
	}
	return append(everyday, rare...), nil, nil
}
