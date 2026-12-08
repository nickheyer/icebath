package app

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Row of a provider's page: an account, a credential found outside the accounts, the row that adds an account, an option of the provider
// by name, or a setting of its kind as Settings draws it
type pageRow struct {
	account *providerv1.Account
	// Variable or program of a credential found outside the accounts, and whether the provider leaves it out
	outside    string
	off        bool
	adds       bool
	option     string
	setting    *configv1.Setting
	pluginPage *Page
}

// Options of a provider's page, and the rows after them that open a page or act
const (
	optionName      = "name"
	optionDefault   = "default"
	optionModels    = "models"
	optionOffered   = "offered"
	optionAddress   = "address"
	optionUsed      = "used"
	optionExhausted = "exhausted"
	optionUsage     = "usage"
	optionAdvanced  = "advanced"
	optionRemove    = "remove"
)

// Settings of a provider the options stand for, by option
var optionKeys = map[string]string{optionName: providerconfig.Title, optionDefault: providerconfig.DefaultModel, optionModels: providerconfig.Models,
	optionAddress: providerconfig.BaseURL, optionUsed: providerconfig.Account, optionExhausted: providerconfig.OnExhausted}

// Options that stand for a setting, in one order, so the settings a page was drawn with are told from those of a later read
var keyedOptions = [...]string{optionName, optionDefault, optionModels, optionAddress, optionUsed, optionExhausted}

// What the rows of a provider's page were made of: the provider as read, the look, the names of providers kept, the day that words of the
// clock follow, how many settings its Advanced row counts and the setting each option stands for. The everyday settings of its kind are
// kept beside it
type pageKey struct {
	entry   *providerv1.Provider
	look    theme.ID
	names   uint64
	day     int
	rare    int
	options [len(keyedOptions)]*configv1.Setting
}

// Whether the row is one of the things the page manages
func (e pageRow) thing() bool { return e.account != nil || e.outside != "" || e.adds }

// Whether the row opens a page inside this one
func (e pageRow) opens() bool {
	return e.option == optionUsage || e.option == optionAdvanced || e.pluginPage != nil
}

// pages returns any extra pages registered for the provider's spec.
func (p *providers) pages(spec string) []Page {
	var out []Page
	for _, connector := range p.connectors {
		if connector.Spec == spec {
			out = append(out, connector.Pages...)
		}
	}
	return out
}

// Setting of the provider the option stands for, nil for an option that stands for none
func (p *providers) settingOf(entry *providerv1.Provider, option string) *configv1.Setting {
	if name := optionKeys[option]; name != "" {
		return p.options.Setting(entry.GetSection() + "." + name)
	}
	return nil
}

// Rows of the page: the accounts, the credentials found outside them, the row that adds an account. Then the options, those of two
// accounts or more only with two, the kind's own everyday settings. Then usage, advanced and remove
func (p *providers) entries(entry *providerv1.Provider, everyday []*configv1.Setting) []pageRow {
	var rows []pageRow
	for _, account := range entry.GetAccounts() {
		rows = append(rows, pageRow{account: account})
	}
	if source := entry.GetOutsideSource(); source != "" {
		rows = append(rows, pageRow{outside: source})
	}
	for _, source := range entry.GetIgnored() {
		rows = append(rows, pageRow{outside: source, off: true})
	}
	if len(p.ways(entry)) > 0 {
		rows = append(rows, pageRow{adds: true})
	}
	options := []string{optionName, optionDefault, optionModels, optionOffered}
	if entry.GetOwn() {
		options = append(options, optionAddress)
	}
	// How the accounts are chosen matters with two or more, or one and a credential found outside it
	if n := len(entry.GetAccounts()); n > 1 || n == 1 && entry.GetOutsideSource() != "" {
		options = append(options, optionUsed, optionExhausted)
	}
	for _, option := range options {
		rows = append(rows, pageRow{option: option})
	}
	for _, setting := range everyday {
		rows = append(rows, pageRow{setting: setting})
	}
	for _, pg := range p.pages(entry.GetSpec()) {
		pg := pg
		rows = append(rows, pageRow{pluginPage: &pg})
	}
	if entry.GetUsage() {
		rows = append(rows, pageRow{option: optionUsage})
	}
	return append(rows, pageRow{option: optionAdvanced}, pageRow{option: optionRemove})
}

// Whether a credential from outside the accounts is a variable rather than another program
func isVariable(source string) bool {
	return config.EnvName(credentials.SourceName(source))
}

// Name of a row of a credential from outside the accounts
func outsideName(source string) string {
	if isVariable(source) {
		return "Key in " + credentials.SourceName(source)
	}
	return source + " on this computer"
}

// Opens the page of the provider over the list: who it is connected as or what it needs, its accounts, its options, then what opens and
// removing it. Before the providers are first read it opens at once under the name the last listing gave, saying it is loading
func (p *providers) show(name string) tea.Cmd {
	t := p.kit.Env.Theme
	current := func() *providerv1.Provider { return p.find(name) }
	title, _ := p.names.of(p.profile, name)
	if entry := current(); entry != nil {
		title = entry.GetDisplayName()
	} else if p.loaded {
		return nil
	}
	var rows []pageRow
	// Rows as last made and what they were made of, handed back as the very rows while none of it changed, so the list neither compares
	// nor measures them nor asks what each says under it again
	var cells [][]string
	var made pageKey
	var madeOf []*configv1.Setting
	madeOK := false
	var list *cards.List
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.Models,
		Key:     "providers:" + name,
		Context: loginsContext,
		Shared:  []string{cards.HubContext},
		Primary: "hub.use",
		// The intro is the provider's standing, one line in every state, and what it signs in with shows under its credential rows, so no
		// row moves when the sign-in is read or checked
		Intro: func() []string {
			switch entry := current(); {
			case entry == nil:
				return nil
			case Ready(entry):
				return []string{entry.GetStanding()}
			default:
				return []string{render.Warm(entry.GetStanding(), p.kit.Env.Theme)}
			}
		},
		Columns: pageColumns,
		Rows: func() [][]string {
			entry := current()
			if entry == nil {
				rows, cells, madeOK = nil, nil, false
				return nil
			}
			everyday, rare := p.options.Section(entry.GetSection())
			key := pageKey{entry: entry, look: p.kit.Env.Theme.ID(), names: p.names.seen(), day: today(), rare: len(rare)}
			for i, option := range keyedOptions {
				key.options[i] = p.settingOf(entry, option)
			}
			if madeOK && made == key && slices.Equal(madeOf, everyday) {
				return cells
			}
			rows = p.entries(entry, everyday)
			cells = make([][]string, len(rows))
			for i, row := range rows {
				cells[i] = p.cells(entry, row)
			}
			made, madeOf, madeOK = key, everyday, true
			return cells
		},
		Group: func(i int) string {
			switch row := rows[i]; {
			case row.thing():
				return "Accounts"
			case row.setting != nil, row.option != "" && !row.opens() && row.option != optionRemove:
				return "Options"
			}
			return ""
		},
		Detail: func(i int) []string {
			if entry := current(); entry != nil && i >= 0 && i < len(rows) {
				return p.entryDetail(entry, rows[i])
			}
			return nil
		},
		Facts: func(i int) []render.Fact {
			entry := current()
			switch {
			case entry == nil || i < 0 || i >= len(rows):
				return nil
			case rows[i].account != nil:
				return append(accountFacts(entry, rows[i].account), p.accountSignedFacts(name, rows[i].account)...)
			case rows[i].outside != "", i == 0 && !slices.ContainsFunc(rows, func(row pageRow) bool {
				return row.account != nil || row.outside != ""
			}):
				// A provider without a credential row shows its sign-in under its first row
				return append(p.signedFacts(name), p.options.Facts(p.rowSetting(entry, rows[i]))...)
			}
			return p.options.Facts(p.rowSetting(entry, rows[i]))
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "There is no provider "+name+" in this profile.") },
		Free:  map[string]bool{"hub.add": true, "hub.refresh": true, "providers.check": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			entry := current()
			if entry == nil || i < 0 || i >= len(rows) {
				return nil
			}
			hints := p.entryHints(entry, rows[i])
			if Ready(entry) {
				hints = append(hints, wm.Hint{Action: "providers.check"})
			}
			return hints
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if entry := current(); entry != nil {
					return p.use(l, entry, rows[i])
				}
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				entry := current()
				if entry == nil {
					return nil
				}
				switch row := rows[i]; {
				case row.account != nil:
					return p.removeAccount(l, entry, row.account)
				case row.outside != "" && !row.off:
					return p.turnOutside(entry, row.outside, false)
				case row.setting != nil:
					return p.options.Reset(l, row.setting)
				case row.option == optionName:
					return p.unname(l, entry)
				default:
					if setting := p.settingOf(entry, row.option); setting != nil {
						return p.options.Reset(l, setting)
					}
				}
				return nil
			},
			"hub.add": func(*cards.List, int) tea.Cmd {
				if entry := current(); entry != nil {
					return p.addAccount(entry)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return tea.Batch(p.load(name), p.options.Load(nil)) },
			"providers.check": func(*cards.List, int) tea.Cmd {
				if entry := current(); entry != nil && Ready(entry) {
					return p.checkSigned(name)
				}
				return nil
			},
			"providers.logins.rotate": func(l *cards.List, i int) tea.Cmd {
				if entry := current(); entry != nil && rows[i].account != nil && len(entry.GetAccounts()) > 1 {
					return p.doAct(l, entry, rows[i].account, act{name: actTurns})
				}
				return nil
			},
			"providers.logins.reset": func(l *cards.List, i int) tea.Cmd {
				if entry := current(); entry != nil && rows[i].account != nil && limited(rows[i].account) {
					return p.doAct(l, entry, rows[i].account, act{name: actForget})
				}
				return nil
			},
		},
	})
	list.ToggleDetail()
	list.Refresh()
	p.views.Add(list)
	p.options.Watch(list)
	return tea.Batch(p.hub.Push(list), p.readSigned(name))
}

// signedIn is a provider's sign-in and identity, which its page shows under its credential rows. It is read when the page opens and again
// each time the providers are read while the page is open, such as after an account is picked, removed or renewed. A requested check's
// extra findings, such as the signed-in identity, stay until the sign-in is read again, because they describe the checked sign-in.
type signedIn struct {
	details []*providerv1.Detail
	checked []*providerv1.Detail
	err     error
	// A reading is under way, and another was asked for while it was, which starts once it ends
	reading, again bool
	// A check is under way
	checking bool
	// Readings asked for so far, so a check that one started after keeps nothing of a sign-in that may have changed since
	reads int
	// note is the number of the busy note that shows while the sign-in is read the first time
	note int
}

// signedFacts returns the provider's sign-in as labeled values: its credential and identity, and the last check's findings that a look
// doesn't report. A sign-in that could not be read has no facts, because its toast said why.
func (p *providers) signedFacts(name string) []render.Fact {
	signed := p.signed[name]
	if signed == nil || signed.err != nil {
		return nil
	}
	shown := map[string]string{}
	var order []string
	for _, detail := range slices.Concat(signed.details, signed.checked) {
		if _, ok := shown[detail.GetName()]; !ok {
			order = append(order, detail.GetName())
		}
		shown[detail.GetName()] = detail.GetValue()
	}
	facts := make([]render.Fact, 0, len(order))
	for _, label := range order {
		facts = append(facts, render.Fact{Label: label, Value: shown[label]})
	}
	return facts
}

// accountSignedFacts returns active sign-in facts for an in-use account without duplicating fields shown in the row or accountFacts.
func (p *providers) accountSignedFacts(name string, account *providerv1.Account) []render.Fact {
	if !account.GetActive() {
		return nil
	}
	var facts []render.Fact
	for _, fact := range p.signedFacts(name) {
		switch {
		case fact.Label == "Account":
		case fact.Label == "Expires" && account.GetExpires() != nil:
		case fact.Label == "Identity" && strings.EqualFold(fact.Value, account.GetTitle()):
		default:
			facts = append(facts, fact)
		}
	}
	return facts
}

// checkSigned checks the provider's sign-in on the user's request, off the UI thread: its identity and whether it gives a token now,
// which a look never asks the provider. The findings show under the credential rows until the sign-in is read again.
func (p *providers) checkSigned(name string) tea.Cmd {
	if p.signed == nil {
		p.signed = map[string]*signedIn{}
	}
	signed := p.signed[name]
	if signed == nil {
		signed = &signedIn{}
		p.signed[name] = signed
	}
	if signed.checking {
		return nil
	}
	signed.checking = true
	reads := signed.reads
	p.hub.Busy("Checking the sign-in...")
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.Status(p.kit.Env.Ctx, &providerv1.StatusRequest{Provider: name, Profile: p.profile, Check: true})
		return func() tea.Cmd {
			signed.checking = false
			defer p.views.Refresh()
			if err != nil {
				return p.hub.Fail("The sign-in could not be checked. " + strs.Sentence(tui.Reason(err)))
			}
			if signed.reads == reads {
				signed.checked = response.GetDetails()
			}
			if failed := response.GetError(); failed != "" {
				return p.hub.Fail(strs.Sentence(failed))
			}
			return p.hub.Done("Checked the sign-in.")
		}
	})
}

// Reads what the provider signs in with and as whom off the UI thread, as the server keeps it, renewing nothing. A reading asked for while
// one is under way starts once it ends. What the last check found goes, as the sign-in it was of may have changed
func (p *providers) readSigned(name string) tea.Cmd {
	if p.signed == nil {
		p.signed = map[string]*signedIn{}
	}
	signed := p.signed[name]
	if signed == nil {
		signed = &signedIn{}
		p.signed[name] = signed
	}
	signed.checked = nil
	signed.reads++
	if signed.reading {
		signed.again = true
		return nil
	}
	signed.reading = true
	if len(signed.details) == 0 && p.hub != nil {
		signed.note = p.hub.Busy("Reading the sign-in...")
	}
	p.views.Refresh()
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.Status(p.kit.Env.Ctx, &providerv1.StatusRequest{Provider: name, Profile: p.profile})
		return func() tea.Cmd {
			// A failure raises a toast when it is new, and a reading again that fails the same way stays quiet
			fresh := err != nil && (signed.err == nil || tui.Reason(err) != tui.Reason(signed.err))
			signed.reading, signed.err = false, err
			if p.hub != nil {
				p.hub.Over(signed.note)
			}
			if err == nil {
				signed.details = response.GetDetails()
			}
			p.views.Refresh()
			var cmds []tea.Cmd
			if fresh && p.hub != nil {
				cmds = append(cmds, p.hub.Fail("The sign-in could not be read. "+strs.Sentence(tui.Reason(err))))
			}
			if signed.again {
				signed.again = false
				cmds = append(cmds, p.readSigned(name))
			}
			return tea.Batch(cmds...)
		}
	})
}

// Reads the sign-in of every provider whose page the hub holds again, the providers having been read again
func (p *providers) rereadSigned() tea.Cmd {
	var cmds []tea.Cmd
	for _, view := range p.views.Lists() {
		if name, ok := strings.CutPrefix(view.Key(), "providers:"); ok && p.signed[name] != nil && p.hub.Holds(view) && p.find(name) != nil {
			cmds = append(cmds, p.readSigned(name))
		}
	}
	return tea.Batch(cmds...)
}

// Keymap context of the accounts on a provider's page
const loginsContext = "providers.logins"

// loginKeys are the keys for an account row on a provider's page, besides enter, which opens the account's page.
var loginKeys = []keys.Action{
	{ID: "providers.logins.rotate", Context: loginsContext, Label: "rotate", Doc: "Turn the highlighted account's rotation on or off", Default: []string{"t"}},
	{ID: "providers.logins.reset", Context: loginsContext, Label: "clear limit", Doc: "Clear the highlighted account's reached limit",
		Default: []string{"R"}},
	{ID: "providers.check", Context: loginsContext, Label: "check", Doc: "Verify the sign-in with the provider", Default: []string{"c"}},
}

// Columns of a page's rows, those Settings draws its options in: the name, the mark, the value or state
var pageColumns = []render.Column{{}, {}, {Flex: 1}}

// Cells of a row of a provider's page: its name, the mark of a changed value or of a row that opens, and its state or value
func (p *providers) cells(entry *providerv1.Provider, row pageRow) []string {
	t := p.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch {
	case row.account != nil:
		return []string{row.account.GetTitle(), "", p.accountWords(row.account)}
	case row.outside != "" && row.off:
		return []string{outsideName(row.outside), "", render.Dim("Off", t)}
	case row.outside != "" && entry.GetOutsideUsed():
		return []string{outsideName(row.outside), "", render.Good("In use", t)}
	case row.outside != "":
		return []string{outsideName(row.outside), "", "On"}
	case row.adds:
		return []string{"Add an account", opens, ""}
	case row.setting != nil:
		return p.options.Cells(row.setting)
	case row.pluginPage != nil:
		return []string{row.pluginPage.Title, opens, ""}
	}
	switch row.option {
	case optionOffered:
		if entry.GetHidden() {
			return []string{"Listed", "", "Off"}
		}
		return []string{"Listed", "", "On"}
	case optionModels:
		return []string{"Models", opens, render.Dim(offeredWords(entry), t)}
	case optionUsage:
		return []string{"Usage", opens, render.Dim(glance(entry.GetAccountUsage()), t)}
	case optionAdvanced:
		return []string{"Advanced", opens, render.Dim(strs.Count(p.rare(entry), "setting"), t)}
	case optionRemove:
		return []string{"Remove", "", ""}
	}
	if setting := p.settingOf(entry, row.option); setting != nil {
		return p.options.Cells(setting)
	}
	return []string{row.option, "", ""}
}

// offeredWords names the models picked, and says nothing while none are picked.
func offeredWords(entry *providerv1.Provider) string {
	// A hidden provider offers none, which its Listed row says
	if slices.Contains(entry.GetModels(), providerconfig.NoModels) {
		return ""
	}
	switch models := chosen(entry); len(models) {
	case 0:
		return ""
	case 1:
		return models[0]
	default:
		return strs.Count(len(models), "model")
	}
}

// State of an account as its row says it, by the one function of the server, warm while it can't be used
func (p *providers) accountWords(account *providerv1.Account) string {
	t := p.kit.Env.Theme
	if account.GetStatus() == "ready" {
		return render.Good(account.GetState(), t)
	}
	return render.Warm(account.GetState(), t)
}

// entryDetail returns the lines under a provider page row. They never repeat the row or the page's first line, so the detail is empty for
// most rows.
func (p *providers) entryDetail(entry *providerv1.Provider, row pageRow) []string {
	switch {
	case row.account != nil:
		return p.accountDetail(entry, row.account)
	case row.outside != "" && !row.off && !entry.GetOutsideUsed():
		return []string{unusedOutside(entry)}
	case row.outside != "", row.adds:
		return nil
	case row.setting != nil:
		return p.options.Detail(row.setting)
	case row.pluginPage != nil:
		if row.pluginPage.About != "" {
			return []string{row.pluginPage.About}
		}
		return nil
	case row.option == optionOffered:
		return []string{"Show " + entry.GetDisplayName() + " models in the model list."}
	}
	setting := p.settingOf(entry, row.option)
	if setting == nil {
		return nil
	}
	lines := p.options.Detail(setting)
	// The other way out than the one the first line of the page names, under what the option is
	if instead := entry.GetInstead(); instead != "" && optionKeys[row.option] == entry.GetInsteadOf() && len(lines) > 0 {
		lines = slices.Insert(lines, 1, render.Warm(instead, p.kit.Env.Theme))
	}
	return lines
}

// rowSetting returns the setting that a provider page row changes. It is nil when the row does not change a setting.
func (p *providers) rowSetting(entry *providerv1.Provider, row pageRow) *configv1.Setting {
	switch {
	case row.setting != nil:
		return row.setting
	case row.pluginPage != nil, row.account != nil, row.outside != "", row.adds:
		return nil
	}
	switch row.option {
	case optionOffered, optionUsage, optionAdvanced, optionRemove:
		return nil
	}
	return p.settingOf(entry, row.option)
}

// unusedOutside returns the reason the provider does not use the credential found outside its accounts.
func unusedOutside(entry *providerv1.Provider) string {
	name := entry.GetDisplayName()
	switch {
	case entry.GetPinned():
		return "Not used because " + name + " uses only the account " + accountTitle(entry, entry.GetAccount()) + "."
	case entry.GetRotate():
		return "Not used because " + name + " uses account rotation."
	case !Ready(entry):
		return "Not used because " + name + " can't send requests yet."
	}
	return "Used only when every account fails to sign in."
}

// entryHints returns a provider page row's buttons: the enter action first, then the row's other keys.
func (p *providers) entryHints(entry *providerv1.Provider, row pageRow) []wm.Hint {
	switch {
	case row.account != nil:
		hints := []wm.Hint{{Action: "hub.use", Label: "open"}}
		if len(entry.GetAccounts()) > 1 {
			hints = append(hints, wm.Hint{Action: "providers.logins.rotate", Label: map[bool]string{true: "stop rotating", false: "rotate"}[row.account.GetRotate()]})
		}
		if limited(row.account) {
			hints = append(hints, wm.Hint{Action: "providers.logins.reset"})
		}
		return append(hints, wm.Hint{Action: "hub.remove", Label: "remove"}, wm.Hint{Action: "hub.add", Label: "add"})
	case row.outside != "" && row.off:
		return []wm.Hint{{Action: "hub.use", Label: "enable"}}
	case row.outside != "":
		return []wm.Hint{{Action: "hub.use", Label: "disable"}}
	case row.adds:
		return []wm.Hint{{Action: "hub.use", Label: "add"}}
	case row.setting != nil:
		return p.options.Hints(row.setting)
	case row.opens():
		return []wm.Hint{{Action: "hub.use", Label: "open"}}
	case row.option == optionRemove:
		return []wm.Hint{{Action: "hub.use", Label: "remove"}}
	case row.option == optionOffered && entry.GetHidden():
		return []wm.Hint{{Action: "hub.use", Label: "enable"}}
	case row.option == optionOffered:
		return []wm.Hint{{Action: "hub.use", Label: "disable"}}
	}
	hints := []wm.Hint{{Action: "hub.use", Label: "change"}}
	if setting := p.settingOf(entry, row.option); setting != nil && setting.GetSource() == configv1.Source_SOURCE_FILE {
		hints = append(hints, wm.Hint{Action: "hub.remove", Label: "reset"})
	}
	return hints
}

// Does what enter does on a row of a provider's page
func (p *providers) use(l *cards.List, entry *providerv1.Provider, row pageRow) tea.Cmd {
	switch {
	case row.account != nil:
		return p.accountPage(entry.GetName(), row.account.GetName())
	case row.outside != "":
		return p.turnOutside(entry, row.outside, row.off)
	case row.adds:
		return p.addAccount(entry)
	case row.setting != nil:
		return p.options.Change(row.setting)
	case row.pluginPage != nil:
		return row.pluginPage.Open(p.kit, p.hub, p.profile, entry)
	}
	switch row.option {
	case optionName:
		return p.renameProvider(entry)
	case optionDefault:
		return p.pickDefault(entry)
	case optionModels:
		return p.models(entry.GetName())
	case optionOffered:
		p.hub.Busy("Saving...")
		return tui.Call(p.hub, func() (*providerv1.SetOfferedResponse, error) {
			return p.service.SetOffered(p.kit.Env.Ctx, &providerv1.SetOfferedRequest{Profile: p.profile, Provider: entry.GetName(), On: entry.GetHidden()})
		}, func(offered *providerv1.SetOfferedResponse) tea.Cmd {
			return tea.Batch(p.hub.Done(offered.GetSaid()), p.load(entry.GetName()))
		})
	case optionAddress:
		return p.address(entry)
	case optionUsed:
		return p.pickUsed(entry)
	case optionExhausted:
		return p.pickChoice(entry, p.settingOf(entry, row.option))
	case optionUsage:
		return p.usage(entry.GetName())
	case optionAdvanced:
		return p.advanced(entry.GetName())
	case optionRemove:
		return p.remove(l, entry)
	}
	return nil
}

// Turns the use of a credential found outside the accounts on or off, the one control of that choice
func (p *providers) turnOutside(entry *providerv1.Provider, source string, on bool) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*providerv1.SetOutsideResponse, error) {
		return p.service.SetOutside(p.kit.Env.Ctx, &providerv1.SetOutsideRequest{Profile: p.profile, Provider: entry.GetName(), Source: credentials.SourceName(source), On: on})
	}, func(turned *providerv1.SetOutsideResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(turned.GetSaid()), p.load(entry.GetName()))
	})
}

// Asks the name the provider is shown by, which the key it is kept under follows. The page opens again under its new key
func (p *providers) renameProvider(entry *providerv1.Provider) tea.Cmd {
	field := cards.Field{Label: "Name", Value: entry.GetDisplayName(), Select: true}
	return p.kit.Ask(p.hub, "Rename", field, "Rename", func(title string) tea.Cmd { return p.rename(entry, title) })
}

// Gives the provider the name it is shown by, the name of its kind for none, and opens its page again under the key that followed it
func (p *providers) rename(entry *providerv1.Provider, title string) tea.Cmd {
	p.hub.Busy("Renaming...")
	return tui.Call(p.hub, func() (*providerv1.RenameResponse, error) {
		return p.service.Rename(p.kit.Env.Ctx, &providerv1.RenameRequest{Profile: p.profile, Provider: entry.GetName(), Title: title})
	}, func(renamed *providerv1.RenameResponse) tea.Cmd {
		moved := renamed.GetProvider()
		p.focus = moved.GetName()
		return tea.Batch(p.hub.PopTo(p.list), p.hub.Done("Renamed "+entry.GetDisplayName()+" to "+moved.GetDisplayName()+"."), p.options.Load(nil),
			p.load(moved.GetName()))
	})
}

// Asks before a provider that was given a name takes the name of its kind again, as resetting any other option puts its default back
func (p *providers) unname(l *cards.List, entry *providerv1.Provider) tea.Cmd {
	setting := p.settingOf(entry, optionName)
	if setting == nil || setting.GetSource() != configv1.Source_SOURCE_FILE {
		return nil
	}
	l.Confirm(cards.Question{Text: "Reset " + setting.GetTitle() + "?", Verb: "Reset"},
		func() tea.Cmd { return p.rename(entry, "") })
	return nil
}

// pickDefault picks the provider's default model from its own models.
func (p *providers) pickDefault(entry *providerv1.Provider) tea.Cmd {
	key := entry.GetSection() + "." + providerconfig.DefaultModel
	ask := tui.Ask{Title: "Default model", Key: key, Values: map[string]string{key: p.options.Setting(key).GetValue()}, Profile: p.profile}
	ask.Done = func(values map[string]string) tea.Cmd { return p.save(entry, key, values[key]) }
	cmd, _ := p.kit.Choose(p.hub, providerconfig.PickModel, ask)
	return cmd
}

// Saves one setting of the provider, as YAML, through the one function the server has for it, and says what it is now
func (p *providers) save(entry *providerv1.Provider, key, value string) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*configv1.SetResponse, error) {
		return p.settings.Set(p.kit.Env.Ctx, &configv1.SetRequest{Profile: p.profile, Key: key, Value: value})
	}, func(*configv1.SetResponse) tea.Cmd {
		return p.options.Load(func() tea.Cmd {
			said := ""
			if setting := p.options.Setting(key); setting != nil {
				said = setting.GetTitle() + " is now " + ansi.Strip(p.options.Cells(setting)[2]) + "."
			}
			return tea.Batch(p.hub.Done(said), p.load(entry.GetName()))
		})
	})
}

// Saves one value under a key of the provider, as YAML, through the server, and says what came of it in the words given
func (p *providers) store(entry *providerv1.Provider, key, value, said string) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*configv1.SetResponse, error) {
		return p.settings.Set(p.kit.Env.Ctx, &configv1.SetRequest{Profile: p.profile, Key: key, Value: value})
	}, func(*configv1.SetResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(said), p.options.Load(nil), p.load(entry.GetName()))
	})
}

// Asks the address of the provider's server
func (p *providers) address(entry *providerv1.Provider) tea.Cmd {
	field := cards.Field{Label: "Address", Value: entry.GetBaseUrl(), Select: true, Check: checkAddress}
	return p.kit.Ask(p.hub, "Address", field, "Save", func(address string) tea.Cmd {
		return p.save(entry, entry.GetSection()+"."+providerconfig.BaseURL, strconv.Quote(strings.TrimRight(address, "/")))
	})
}

// pickUsed picks how the provider chooses among its accounts: each account in order, rotation, or one account. The picker and the page's
// row both show the Account setting's title.
func (p *providers) pickUsed(entry *providerv1.Provider) tea.Cmd {
	current := providerconfig.Sequential
	switch {
	case entry.GetRotate():
		current = providerconfig.Rotation
	case entry.GetPinned():
		current = entry.GetAccount()
	}
	choices := []tui.Choice{{ID: providerconfig.Sequential, Title: "Sequential", Detail: "Use each account in order until it reaches its limit"},
		{ID: providerconfig.Rotation, Title: "Rotation", Detail: "Spread sessions across the accounts in rotation"}}
	for _, account := range entry.GetAccounts() {
		choices = append(choices, tui.Choice{ID: account.GetName(), Title: account.GetTitle(), Detail: account.GetState()})
	}
	title := cmp.Or(p.settingOf(entry, optionUsed).GetTitle(), "Account")
	return p.kit.PickFrom(p.hub, title, nil, "choose", choices, current, func(choice tui.Choice) tea.Cmd {
		p.hub.Busy("Saving...")
		return tui.Call(p.hub, func() (*providerv1.UseAccountResponse, error) {
			return p.service.UseAccount(p.kit.Env.Ctx, &providerv1.UseAccountRequest{Profile: p.profile, Provider: entry.GetName(), Account: choice.ID})
		}, func(*providerv1.UseAccountResponse) tea.Cmd {
			return tea.Batch(p.hub.Done(title+" is now "+choice.Title+"."), p.load(entry.GetName()), p.options.Load(nil))
		})
	})
}

// Picks one of the values of a choice of the provider, saved through the server
func (p *providers) pickChoice(entry *providerv1.Provider, setting *configv1.Setting) tea.Cmd {
	if setting == nil {
		return nil
	}
	var choices []tui.Choice
	for _, option := range setting.GetOptions() {
		choices = append(choices, tui.Choice{ID: option.GetValue(), Title: option.GetTitle(), Detail: option.GetDescription()})
	}
	current := strings.Trim(setting.GetValue(), `"'`)
	return p.kit.PickFrom(p.hub, setting.GetTitle(), []string{setting.GetDescription()}, "choose", choices, current, func(choice tui.Choice) tea.Cmd {
		return p.save(entry, setting.GetKey(), strconv.Quote(choice.ID))
	})
}

// Asks before an account is removed, then removes it and says what was cleared with it
func (p *providers) removeAccount(l *cards.List, entry *providerv1.Provider, account *providerv1.Account) tea.Cmd {
	text := "Remove the account " + account.GetTitle() + "? It is cleared from every setting and session that uses it."
	if len(entry.GetAccounts()) == 1 {
		text = "Remove the account " + account.GetTitle() + "? " + entry.GetDisplayName() + " then has no accounts."
	}
	l.Confirm(cards.Question{Text: text, Verb: "Remove", Deletes: true}, func() tea.Cmd {
		p.hub.Busy("Removing " + account.GetTitle() + "...")
		return tui.Call(p.hub, func() (*providerv1.RemoveAccountResponse, error) {
			return p.service.RemoveAccount(p.kit.Env.Ctx, &providerv1.RemoveAccountRequest{Profile: p.profile, Provider: entry.GetName(), Account: account.GetName()})
		}, func(removed *providerv1.RemoveAccountResponse) tea.Cmd {
			return tea.Batch(p.closeView("providers:account:"+account.GetName()), p.hub.Done(removed.GetSaid()), p.load(entry.GetName()),
				p.options.Load(nil))
		})
	})
	return nil
}

// Closes the view with the key when the hub holds it
func (p *providers) closeView(key string) tea.Cmd {
	for _, view := range slices.Backward(p.views.Lists()) {
		if view.Key() == key && p.hub.Holds(view) {
			return p.hub.Close(view)
		}
	}
	return nil
}

// Name an account of a listed provider is shown by
func accountTitle(entry *providerv1.Provider, name string) string {
	for _, account := range entry.GetAccounts() {
		if account.GetName() == name {
			return account.GetTitle()
		}
	}
	return name
}
