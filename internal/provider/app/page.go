package app

import (
	"cmp"
	"slices"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// pageRow represents a row on a provider page: account, external credential, add-account row, built-in option, setting, or plugin page.
type pageRow struct {
	account *providerv1.Account
	// outside is the env var or external program name for a non-account credential, and off indicates it is ignored.
	outside    string
	off        bool
	adds       bool
	option     string
	setting    *configv1.Setting
	pluginPage *Page
}

// Provider page row option identifiers.
const (
	optionName      = "name"
	optionDefault   = "default"
	optionModels    = "models"
	optionEnabled   = "enabled"
	optionOffered   = "offered"
	optionAddress   = "address"
	optionUsed      = "used"
	optionExhausted = "exhausted"
	optionUsage     = "usage"
	optionAdvanced  = "advanced"
	optionRemove    = "remove"
)

// optionKeys maps built-in page options to their provider setting keys.
var optionKeys = sync.OnceValue(func() map[string]string {
	return map[string]string{optionName: providerconfig.Title, optionDefault: providerconfig.DefaultModel, optionModels: providerconfig.Models,
		optionEnabled: providerconfig.Enabled, optionAddress: providerconfig.BaseURL, optionUsed: providerconfig.Account,
		optionExhausted: providerconfig.OnExhausted}
})

// optionTitles provides fallback row titles while settings are loading.
var optionTitles = sync.OnceValue(func() map[string]string {
	return map[string]string{
		optionName:      "Name",
		optionDefault:   "Default model",
		optionAddress:   "Address",
		optionUsed:      "Account",
		optionExhausted: "Account limit",
	}
})

// keyedOptions defines the fixed order of setting-backed options for row cache comparison.
var keyedOptions = [...]string{optionName, optionDefault, optionModels, optionEnabled, optionAddress, optionUsed, optionExhausted}

// pageKey caches inputs for rendered provider page rows.
type pageKey struct {
	entry   *providerv1.Provider
	look    theme.ID
	names   uint64
	day     int
	rare    int
	options [len(keyedOptions)]*configv1.Setting
}

// thing reports whether the row belongs to the Accounts section.
func (e pageRow) thing() bool { return e.account != nil || e.outside != "" || e.adds }

// opens reports whether the row opens a child page.
func (e pageRow) opens() bool {
	return e.option == optionUsage || e.option == optionAdvanced || e.pluginPage != nil
}

// pages returns plugin-registered subpages for spec.
func (p *providers) pages(spec string) []Page {
	var out []Page
	for _, connector := range p.connectors {
		if connector.Spec == spec {
			out = append(out, connector.Pages...)
		}
	}
	return out
}

// settingOf returns the config setting backing option for entry, or nil if none.
func (p *providers) settingOf(entry *providerv1.Provider, option string) *configv1.Setting {
	if name := optionKeys()[option]; name != "" {
		return p.optionsOf(entry, option).Setting(entry.GetSection() + "." + name)
	}
	return nil
}

// entries builds the ordered rows for entry's provider page.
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
	options := []string{optionName, optionDefault, optionModels, optionEnabled, optionOffered}
	if entry.GetOwn() {
		options = append(options, optionAddress)
	}
	// Account selection options apply when multiple accounts exist or an account coexists with an outside credential.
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

// isVariable reports whether source is an environment variable rather than an external CLI program.
func isVariable(source string) bool {
	return config.EnvName(credentials.SourceName(source))
}

// outsideName formats the row title for an external credential source.
func outsideName(source string) string {
	if isVariable(source) {
		return "Key in " + credentials.SourceName(source)
	}
	return source + " on this machine"
}

// show opens the provider detail page, showing a loading state if providers have not finished loading.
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
	// Cached cells and inputs to avoid redundant rebuilds while unchanged.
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
		// Keep intro single-line across states, rendering sign-in details as facts under credential rows to avoid shifting layout.
		Intro: func() []string {
			switch entry := current(); {
			case entry == nil:
				return nil
			case entry.GetDisabled():
				return []string{render.Dim(entry.GetDisplayName()+" is turned off and will not accept requests until enabled.", p.kit.Env.Theme)}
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
			}
			setting := p.rowSetting(entry, rows[i])
			facts := p.optionsOf(entry, rows[i].option).Facts(setting)
			if rows[i].option == optionDefault && entry.GetDefaultModel() != "" &&
				(setting == nil || setting.GetSource() == configv1.Source_SOURCE_DEFAULT && setting.GetVariable() == "") {
				facts = append(facts, render.Fact{Label: "Default", Value: entry.GetDefaultModel()})
			}
			if rows[i].outside != "" || i == 0 && !slices.ContainsFunc(rows, func(row pageRow) bool {
				return row.account != nil || row.outside != ""
			}) {
				// Show sign-in facts on the first row when no credential row exists.
				return append(p.signedFacts(name), facts...)
			}
			return facts
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "Provider "+name+" not found in this profile.") },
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
				case row.option == optionDefault:
					return p.undefault(l, entry)
				case row.option == optionModels:
					return p.unmodels(l, entry)
				case row.option == optionEnabled:
					// Resetting Enabled re-enables a disabled provider.
					if entry.GetDisabled() {
						return p.turn(entry, true)
					}
					return nil
				case row.option == optionAddress:
					return p.unaddress(l, entry)
				case row.option == optionUsed:
					return p.unused(l, entry)
				case row.option == optionExhausted:
					return p.unexhausted(l, entry)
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

// signedIn caches sign-in status and verification details for an open provider page.
type signedIn struct {
	details []*providerv1.Detail
	checked []*providerv1.Detail
	err     error
	// reading indicates an active status fetch, and again queues a follow-up fetch on completion.
	reading, again bool
	// checking indicates an active live verification check.
	checking bool
	// reads sequences status fetches so verification findings clear if the credential updates.
	reads int
	// note is the busy indicator ID shown on initial sign-in status load.
	note int
}

// signedFacts merges cached status and check details into display facts, or returns nil if loading failed.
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

// checkSigned verifies the provider sign-in live against the provider backend.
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
	p.hub.Busy("Checking sign-in...")
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.Status(p.kit.Env.Ctx, &providerv1.StatusRequest{Provider: name, Profile: p.profile, Check: true})
		return func() tea.Cmd {
			signed.checking = false
			defer p.views.Refresh()
			if err != nil {
				return p.hub.Fail("Sign-in check failed. " + strs.Sentence(lang.Reason(err)))
			}
			if signed.reads == reads {
				signed.checked = response.GetDetails()
			}
			if failed := response.GetError(); failed != "" {
				return p.hub.Fail(strs.Sentence(failed))
			}
			return p.hub.Done("Sign-in verified.")
		}
	})
}

// readSigned fetches stored sign-in metadata without refreshing credentials, queueing a retry if requested mid-flight.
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
		signed.note = p.hub.Busy("Reading sign-in...")
	}
	p.views.Refresh()
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.Status(p.kit.Env.Ctx, &providerv1.StatusRequest{Provider: name, Profile: p.profile})
		return func() tea.Cmd {
			// Toast only on new or changed errors, suppressing repeated identical errors.
			fresh := err != nil && (signed.err == nil || lang.Reason(err) != lang.Reason(signed.err))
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
				cmds = append(cmds, p.hub.Fail("Failed to read sign-in. "+strs.Sentence(lang.Reason(err))))
			}
			if signed.again {
				signed.again = false
				cmds = append(cmds, p.readSigned(name))
			}
			return tea.Batch(cmds...)
		}
	})
}

// rereadSigned refreshes sign-in metadata for all open provider pages in the hub.
func (p *providers) rereadSigned() tea.Cmd {
	var cmds []tea.Cmd
	for _, view := range p.views.Lists() {
		if name, ok := strings.CutPrefix(view.Key(), "providers:"); ok && p.signed[name] != nil && p.hub.Holds(view) && p.find(name) != nil {
			cmds = append(cmds, p.readSigned(name))
		}
	}
	return tea.Batch(cmds...)
}

// loginsContext is the keymap context for account rows on a provider page.
const loginsContext = "providers.logins"

// loginKeys defines keybindings for account rows on a provider page.
var loginKeys = []keys.Action{
	{ID: "providers.logins.rotate", Context: loginsContext, Label: "rotate", Doc: "Toggle rotation for the selected account", Default: []string{"t"}},
	{ID: "providers.logins.reset", Context: loginsContext, Label: "clear limit", Doc: "Clear the selected account's active limit",
		Default: []string{"R"}},
	{ID: "providers.check", Context: loginsContext, Label: "check", Doc: "Verify the sign-in with the provider", Default: []string{"c"}},
}

// pageColumns matches the standard three-column Settings layout.
var pageColumns = []render.Column{{}, {}, {Flex: 1}}

// cells formats the columns for a provider page row.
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
	case optionEnabled:
		title := cmp.Or(p.settingOf(entry, optionEnabled).GetTitle(), "Enabled")
		if entry.GetDisabled() {
			return []string{title, "", render.Dim(offWord, t)}
		}
		return []string{title, "", "On"}
	case optionOffered:
		if entry.GetHidden() {
			return []string{"Listed", "", "Off"}
		}
		return []string{"Listed", "", "On"}
	case optionDefault:
		if setting := p.settingOf(entry, optionDefault); setting != nil {
			cells := p.optionsOf(entry, optionDefault).Cells(setting)
			if cells[2] == "" && setting.GetVariable() == "" && entry.GetDefaultModel() != "" {
				cells[2] = render.Dim(entry.GetDefaultModel(), t)
			}
			return cells
		}
		shown := ""
		if entry.GetDefaultModel() != "" {
			shown = render.Dim(entry.GetDefaultModel(), t)
		}
		return []string{optionTitles()[optionDefault], "", shown}
	case optionModels:
		return []string{"Models", opens, render.Dim(offeredWords(entry), t)}
	case optionUsage:
		return []string{"Usage", opens, render.Dim(glance(entry.GetAccountUsage(), t), t)}
	case optionAdvanced:
		return []string{"Advanced", opens, render.Dim(strs.Count(p.rare(entry), "setting"), t)}
	case optionRemove:
		return []string{"Remove", "", ""}
	}
	if setting := p.settingOf(entry, row.option); setting != nil {
		return p.optionsOf(entry, row.option).Cells(setting)
	}
	return []string{cmp.Or(optionTitles()[row.option], row.option), "", ""}
}

// offeredWords formats the selected model or model count for display, or empty if unset.
func offeredWords(entry *providerv1.Provider) string {
	// Hidden providers show their state on the Listed row.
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

// accountWords formats an account's status and optional lender profile label.
func (p *providers) accountWords(account *providerv1.Account) string {
	t := p.kit.Env.Theme
	words := render.Warm(account.GetState(), t)
	if account.GetStatus() == "ready" {
		words = render.Good(account.GetState(), t)
	}
	if from := account.GetFromProfile(); from != "" {
		words += " " + render.Dim("· from profile "+from, t)
	}
	return words
}

// entryDetail returns detail lines for row without duplicating the row label or intro.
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
	case row.option == optionEnabled && p.settingOf(entry, optionEnabled) == nil:
		return []string{"Use " + entry.GetDisplayName() + " for requests and model lists."}
	}
	setting := p.settingOf(entry, row.option)
	if setting == nil {
		return nil
	}
	lines := p.optionsOf(entry, row.option).Detail(setting)
	if from := lender(entry); from != "" && p.optionsOf(entry, row.option) == p.lent {
		lines = append(lines, "Shared setting from profile "+from+". "+entry.GetDisplayName()+" uses accounts from that profile.")
	}
	// Insert any provider-specific alternative fix below the option description.
	if instead := entry.GetInstead(); instead != "" && optionKeys()[row.option] == entry.GetInsteadOf() && len(lines) > 0 {
		lines = slices.Insert(lines, 1, render.Warm(instead, p.kit.Env.Theme))
	}
	return lines
}

// rowSetting returns the config setting modified by row, or nil if none.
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

// unusedOutside explains why an available outside credential is not currently active.
func unusedOutside(entry *providerv1.Provider) string {
	name := entry.GetDisplayName()
	switch from := lender(entry); {
	case from != "":
		// Providers borrowing accounts prefer their own credential first, so an unused one is currently unavailable.
		return "Checked before profile " + from + " accounts, and currently unavailable."
	case entry.GetPinned():
		return "Unused because " + name + " is pinned to account " + accountTitle(entry, entry.GetAccount()) + "."
	case entry.GetRotate():
		return "Unused because " + name + " uses account rotation."
	case !Ready(entry):
		return "Unused because " + name + " is not ready to send requests."
	}
	return "Used only when all configured accounts fail to authenticate."
}

// entryHints returns action hints for row.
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
	case row.option == optionEnabled && entry.GetDisabled():
		return []wm.Hint{{Action: "hub.use", Label: "turn on"}}
	case row.option == optionEnabled:
		return []wm.Hint{{Action: "hub.use", Label: "turn off"}}
	}
	hints := []wm.Hint{{Action: "hub.use", Label: "change"}}
	if setting := p.settingOf(entry, row.option); setting != nil && setting.GetSource() == configv1.Source_SOURCE_FILE {
		hints = append(hints, wm.Hint{Action: "hub.remove", Label: "reset"})
	}
	return hints
}

// use runs the enter action for a provider page row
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
	case optionEnabled:
		return p.turn(entry, entry.GetDisabled())
	case optionOffered:
		p.hub.Busy("Saving...")
		return tui.Call(p.hub, func() (*providerv1.SetOfferedResponse, error) {
			return p.service.SetOffered(p.kit.Env.Ctx, &providerv1.SetOfferedRequest{Profile: p.profile, Provider: entry.GetName(), On: entry.GetHidden()})
		}, func(offered *providerv1.SetOfferedResponse) tea.Cmd {
			return tea.Batch(p.hub.Done(offered.GetSaid()), p.load(entry.GetName()))
		})
	case optionAddress:
		return p.address(l, entry)
	case optionUsed:
		return p.pickUsed(entry)
	case optionExhausted:
		return p.pickExhausted(entry)
	case optionUsage:
		return p.usage(entry.GetName())
	case optionAdvanced:
		return p.advanced(entry.GetName())
	case optionRemove:
		return p.remove(l, entry)
	}
	return nil
}

// turnOutside enables or disables an external credential source on entry.
func (p *providers) turnOutside(entry *providerv1.Provider, source string, on bool) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*providerv1.SetOutsideResponse, error) {
		return p.service.SetOutside(p.kit.Env.Ctx, &providerv1.SetOutsideRequest{Profile: p.profile, Provider: entry.GetName(), Source: credentials.SourceName(source), On: on})
	}, func(turned *providerv1.SetOutsideResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(turned.GetSaid()), p.load(entry.GetName()))
	})
}

// renameProvider prompts for a new provider display title and reopens under the new key.
func (p *providers) renameProvider(entry *providerv1.Provider) tea.Cmd {
	field := cards.Field{Label: "Name", Value: entry.GetDisplayName(), Select: true}
	return p.kit.Ask(p.hub, "Rename", field, "Rename", func(title string) tea.Cmd { return p.rename(entry, title) })
}

// rename updates the provider title (or resets to the spec name if empty) and reopens its page.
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

// unname confirms and resets a custom provider title back to its spec default.
func (p *providers) unname(l *cards.List, entry *providerv1.Provider) tea.Cmd {
	setting := p.settingOf(entry, optionName)
	if setting == nil || setting.GetSource() != configv1.Source_SOURCE_FILE {
		return nil
	}
	l.Confirm(cards.Question{Text: "Reset " + setting.GetTitle() + "?", Verb: "Reset"},
		func() tea.Cmd { return p.rename(entry, "") })
	return nil
}

// pickDefault opens the model picker for the provider's default model.
func (p *providers) pickDefault(entry *providerv1.Provider) tea.Cmd {
	key := entry.GetSection() + "." + providerconfig.DefaultModel
	current := p.options.Setting(key).GetValue()
	if decode(current) == "" && entry.GetDefaultModel() != "" {
		current = quoted(entry.GetDefaultModel())
	}
	ask := tui.Ask{Title: "Default model", Key: key, Values: map[string]string{key: current}, Profile: p.profile}
	ask.Done = func(values map[string]string) tea.Cmd { return p.setDefaultModel(entry, decode(values[key])) }
	cmd, _ := p.kit.Choose(p.hub, providerconfig.PickModel, ask)
	return cmd
}

// setDefaultModel saves or clears a provider's default model through ProviderService.
func (p *providers) setDefaultModel(entry *providerv1.Provider, model string) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*providerv1.SetDefaultModelResponse, error) {
		return p.service.SetDefaultModel(p.kit.Env.Ctx, &providerv1.SetDefaultModelRequest{
			Profile:  p.profile,
			Provider: entry.GetName(),
			Model:    model,
		})
	}, func(*providerv1.SetDefaultModelResponse) tea.Cmd {
		title := cmp.Or(p.settingOf(entry, optionDefault).GetTitle(), optionTitles()[optionDefault])
		said := title + " is now " + model + "."
		if model == "" {
			said = "Reset " + title + "."
		}
		return tea.Batch(p.hub.Done(said), p.load(entry.GetName()), p.options.Load(nil))
	})
}

// undefault confirms and resets a custom default model back to the provider default.
func (p *providers) undefault(l *cards.List, entry *providerv1.Provider) tea.Cmd {
	setting := p.settingOf(entry, optionDefault)
	if setting == nil || setting.GetSource() != configv1.Source_SOURCE_FILE {
		return nil
	}
	l.Confirm(cards.Question{Text: "Reset " + setting.GetTitle() + "?", Verb: "Reset"},
		func() tea.Cmd { return p.setDefaultModel(entry, "") })
	return nil
}

// unmodels confirms and resets a provider's selected models list so all listed models appear.
func (p *providers) unmodels(l *cards.List, entry *providerv1.Provider) tea.Cmd {
	setting := p.settingOf(entry, optionModels)
	if setting == nil || setting.GetSource() != configv1.Source_SOURCE_FILE {
		return nil
	}
	l.Confirm(cards.Question{Text: "Reset " + setting.GetTitle() + "?", Verb: "Reset"}, func() tea.Cmd {
		p.hub.Busy("Saving...")
		return tui.Call(p.hub, func() (*providerv1.SetModelsResponse, error) {
			return p.service.SetModels(p.kit.Env.Ctx, &providerv1.SetModelsRequest{
				Profile:  p.profile,
				Provider: entry.GetName(),
			})
		}, func(*providerv1.SetModelsResponse) tea.Cmd {
			return tea.Batch(p.hub.Done("Model list now shows all "+entry.GetDisplayName()+" models."), p.load(entry.GetName()), p.options.Load(nil))
		})
	})
	return nil
}

// turn enables or disables entry.
func (p *providers) turn(entry *providerv1.Provider, on bool) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*providerv1.SetEnabledResponse, error) {
		return p.service.SetEnabled(p.kit.Env.Ctx, &providerv1.SetEnabledRequest{Profile: p.profile, Provider: entry.GetName(), On: on})
	}, func(turned *providerv1.SetEnabledResponse) tea.Cmd {
		change, said := "enabled:", "Turned on "+entry.GetDisplayName()+"."
		if !on {
			change, said = "disabled:", "Turned off "+entry.GetDisplayName()+"."
		}
		return tea.Batch(p.hub.Done(cmp.Or(turned.GetSaid(), said)), p.kit.Set(providerconfig.Key, change+entry.GetName()), p.load(entry.GetName()),
			p.options.Load(nil))
	})
}

// address prompts for a custom base URL and saves it.
func (p *providers) address(l *cards.List, entry *providerv1.Provider) tea.Cmd {
	field := cards.Field{Label: "Address", Value: entry.GetBaseUrl(), Select: true, Check: checkAddress}
	return p.kit.Ask(p.hub, "Address", field, "Save", func(address string) tea.Cmd {
		return p.readdress(l, entry, strings.TrimRight(strings.TrimSpace(address), "/"), nil)
	})
}

// unaddress confirms and resets a custom base URL back to the spec default.
func (p *providers) unaddress(l *cards.List, entry *providerv1.Provider) tea.Cmd {
	setting := p.settingOf(entry, optionAddress)
	if setting == nil || setting.GetSource() != configv1.Source_SOURCE_FILE {
		return nil
	}
	l.Confirm(cards.Question{Text: "Reset " + setting.GetTitle() + "?", Verb: "Reset"}, func() tea.Cmd { return p.readdress(l, entry, "", nil) })
	return nil
}

// readdress updates the provider address, prompting for a new API key if moving origins with bound credentials.
func (p *providers) readdress(l *cards.List, entry *providerv1.Provider, address string, key *string) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*providerv1.SetAddressResponse, error) {
		return p.service.SetAddress(p.kit.Env.Ctx, &providerv1.SetAddressRequest{Profile: p.profile, Provider: entry.GetName(), Address: address,
			Key: key})
	}, func(set *providerv1.SetAddressResponse) tea.Cmd {
		if set.GetNeedsKey() {
			p.hub.Quiet()
			return p.addressKey(l, entry, address, set.GetFrom(), set.GetTo())
		}
		said := cmp.Or(set.GetSaid(), "Saved address for "+entry.GetDisplayName()+".")
		return tea.Batch(p.hub.Done(said), p.options.Load(nil), p.load(entry.GetName()))
	})
}

// addressKey prompts for a new API key after an origin change, allowing saving without a key after confirmation.
func (p *providers) addressKey(l *cards.List, entry *providerv1.Provider, address, from, to string) tea.Cmd {
	from, to = term.SanitizeDisplay(from), term.SanitizeDisplay(to)
	var form *cards.Form
	form = cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  "Address",
		Intro:  []string{"The saved key is for " + from + "."},
		Fields: []cards.Field{{ID: "key", Label: "API key for " + to, Kind: cards.FieldSecret, Help: "Leave empty to save the address without a key."}},
		Submit: "Save",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			key := strings.TrimSpace(values["key"])
			if key != "" {
				return tea.Batch(p.hub.Close(form), p.readdress(l, entry, address, &key))
			}
			l.Confirm(cards.Question{Text: "Save without a key? The saved key for " + from + " will be removed.", Verb: "Save", Deletes: true},
				func() tea.Cmd {
					blank := ""
					return p.readdress(l, entry, address, &blank)
				})
			return p.hub.Close(form)
		},
	})
	return p.hub.Push(form)
}

// pickUsed prompts to choose sequential, rotation, or a pinned account for entry.
func (p *providers) pickUsed(entry *providerv1.Provider) tea.Cmd {
	current := providerconfig.Sequential
	switch {
	case entry.GetRotate():
		current = providerconfig.Rotation
	case entry.GetPinned():
		current = entry.GetAccount()
	}
	choices := []tui.Choice{{ID: providerconfig.Sequential, Title: "Sequential", Detail: "Use each account in order until it reaches its limit"},
		{ID: providerconfig.Rotation, Title: "Rotation", Detail: "Spread sessions across accounts enabled for rotation"}}
	for _, account := range entry.GetAccounts() {
		choices = append(choices, tui.Choice{ID: account.GetName(), Title: account.GetTitle(), Detail: account.GetState()})
	}
	title := cmp.Or(p.settingOf(entry, optionUsed).GetTitle(), "Account")
	// Borrowed accounts use the default profile's Account selection.
	said := title
	if from := lender(entry); from != "" {
		said += " in profile " + from
	}
	return p.kit.PickFrom(p.hub, title, nil, "choose", choices, current, func(choice tui.Choice) tea.Cmd {
		return p.useAccount(entry, choice.ID, choice.Title, said)
	})
}

// useAccount updates the selected account or strategy through ProviderService.
func (p *providers) useAccount(entry *providerv1.Provider, account, label, said string) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*providerv1.UseAccountResponse, error) {
		return p.service.UseAccount(p.kit.Env.Ctx, &providerv1.UseAccountRequest{Profile: p.profile, Provider: entry.GetName(), Account: account})
	}, func(*providerv1.UseAccountResponse) tea.Cmd {
		done := said + " is now " + label + "."
		if label == "" {
			done = "Reset " + said + "."
		}
		return tea.Batch(p.hub.Done(done), p.load(entry.GetName()), p.optionsOf(entry, optionUsed).Load(nil))
	})
}

// unused confirms and resets the account selection back to sequential order.
func (p *providers) unused(l *cards.List, entry *providerv1.Provider) tea.Cmd {
	setting := p.settingOf(entry, optionUsed)
	if setting == nil || setting.GetSource() != configv1.Source_SOURCE_FILE {
		return nil
	}
	said := setting.GetTitle()
	if from := lender(entry); from != "" {
		said += " in profile " + from
	}
	l.Confirm(cards.Question{Text: "Reset " + setting.GetTitle() + "?", Verb: "Reset"},
		func() tea.Cmd { return p.useAccount(entry, providerconfig.Sequential, "", said) })
	return nil
}

// pickExhausted prompts for the account-limit policy and saves it through ProviderService.
func (p *providers) pickExhausted(entry *providerv1.Provider) tea.Cmd {
	setting := p.settingOf(entry, optionExhausted)
	title := cmp.Or(setting.GetTitle(), optionTitles()[optionExhausted])
	var intro []string
	if about := setting.GetDescription(); about != "" {
		intro = []string{about}
	}
	var choices []tui.Choice
	for _, option := range setting.GetOptions() {
		choices = append(choices, tui.Choice{ID: option.GetValue(), Title: option.GetTitle(), Detail: option.GetDescription()})
	}
	if len(choices) == 0 {
		choices = []tui.Choice{
			{ID: providerconfig.Fail, Title: "Stop"},
			{ID: providerconfig.Rotate, Title: "Switch", Detail: "Switch accounts"},
		}
	}
	current := cmp.Or(strings.Trim(setting.GetValue(), `"'`), entry.GetOnExhausted(), providerconfig.Fail)
	return p.kit.PickFrom(p.hub, title, intro, "choose", choices, current, func(choice tui.Choice) tea.Cmd {
		return p.setOnExhausted(entry, choice.ID, choice.Title)
	})
}

// setOnExhausted updates or resets a provider's account-exhaustion policy through ProviderService.
func (p *providers) setOnExhausted(entry *providerv1.Provider, policy, label string) tea.Cmd {
	title := cmp.Or(p.settingOf(entry, optionExhausted).GetTitle(), optionTitles()[optionExhausted])
	said := title
	if from := lender(entry); from != "" {
		said += " in profile " + from
	}
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*providerv1.SetOnExhaustedResponse, error) {
		return p.service.SetOnExhausted(p.kit.Env.Ctx, &providerv1.SetOnExhaustedRequest{
			Profile:  p.profile,
			Provider: entry.GetName(),
			Policy:   policy,
		})
	}, func(*providerv1.SetOnExhaustedResponse) tea.Cmd {
		done := said + " is now " + cmp.Or(label, policy) + "."
		if policy == "" {
			done = "Reset " + said + "."
		}
		return tea.Batch(p.hub.Done(done), p.load(entry.GetName()), p.optionsOf(entry, optionExhausted).Load(nil))
	})
}

// unexhausted confirms and resets the account-limit policy back to its default.
func (p *providers) unexhausted(l *cards.List, entry *providerv1.Provider) tea.Cmd {
	setting := p.settingOf(entry, optionExhausted)
	if setting == nil || setting.GetSource() != configv1.Source_SOURCE_FILE {
		return nil
	}
	l.Confirm(cards.Question{Text: "Reset " + setting.GetTitle() + "?", Verb: "Reset"},
		func() tea.Cmd { return p.setOnExhausted(entry, "", "") })
	return nil
}

// removeAccount confirms and removes account from entry.
func (p *providers) removeAccount(l *cards.List, entry *providerv1.Provider, account *providerv1.Account) tea.Cmd {
	text := "Remove account " + account.GetTitle() + "? It will be cleared from all referencing settings and sessions."
	if len(entry.GetAccounts()) == 1 {
		text = "Remove account " + account.GetTitle() + "? No accounts will remain for " + entry.GetDisplayName() + "."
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

// closeView closes the matching hub view if currently open.
func (p *providers) closeView(key string) tea.Cmd {
	for _, view := range slices.Backward(p.views.Lists()) {
		if view.Key() == key && p.hub.Holds(view) {
			return p.hub.Close(view)
		}
	}
	return nil
}

// accountTitle returns the display title for an account on a listed provider, or name when no account matches
func accountTitle(entry *providerv1.Provider, name string) string {
	for _, account := range entry.GetAccounts() {
		if account.GetName() == name {
			return account.GetTitle()
		}
	}
	return name
}
