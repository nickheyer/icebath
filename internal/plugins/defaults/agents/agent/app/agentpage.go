package app

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the Agent area, and the jobs its argument opens over the page: the model, the reasoning effort, what enter does while the agent
// works, the speed, the mixture, the personality, and the pages of the model shortcuts, of the prompt, of your personalities and of tool
// loops; the page of one shortcut or one personality by the name after its prefix
const (
	agentScreen      = "agent"
	jobModel         = "model"
	jobReasoning     = "reasoning"
	jobBusy          = "busy"
	jobSpeed         = "speed"
	jobMixture       = "mixture"
	jobPersonality   = "personality"
	jobShortcuts     = "shortcuts"
	jobPrompt        = "prompt"
	jobPersonalities = "personalities"
	jobLoops         = "loops"
	jobShortcut      = "shortcut:"
	jobOnePersona    = "personality:"
)

// Headings of the Agent page: the settings of the session the menu was opened from, and what new sessions of the profile start with
const (
	thisChat = "This session"
	newChats = "New sessions"
)

// The Agent area's page
func (d *desk) agentArea() tui.Screen {
	return tui.Screen{
		ID:      agentScreen,
		Group:   tui.GroupModels,
		Order:   10,
		Title:   "Agent",
		Short:   "Choose the model and how the agent works",
		Area:    agentconfig.Key,
		Pickers: map[string]tui.Picker{auxiliaryconfig.PickEffort: d.effortPicker()},
		Pages:   d.agentPages,
		Open:    func(kit *tui.Kit, argument string) tea.Cmd { return d.openAgent(kit, argument) },
	}
}

type agentPage struct {
	d       *desk
	kit     *tui.Kit
	hub     *cards.Hub
	options *configapp.Rows
	// Profile the page shows, the one in use when empty
	profile string
	// Session of the window the menu was opened from, and its settings once read, nil for none, one of another profile or one this terminal
	// may not write
	chat string
	held *agentv1.ChatResponse
	// What new sessions of the profile take now, and the account the session's provider picks when the session picks none, read with it
	fresh *agentv1.ChatResponse
	used  string
	list  *cards.List
	// The settings were read, or why they could not be
	loaded bool
	err    error
	// Count that moves as what the pages show changes: the settings read or saved, what the window keeps read again, the names of the
	// providers come in
	moved uint64
	// The note under the page says the settings are being read again, until they are in
	noted bool
}

// Opens the page: what the area is, This session when the menu was opened from a window whose session this terminal may write, New
// sessions of that session's profile, then the pages inside it; the job the argument names opens over it once the page is read
func (d *desk) openAgent(kit *tui.Kit, argument string) tea.Cmd {
	name, job := pageArgument(argument)
	from, ok := kit.Focused().(*chat)
	if ok && from.readOnly() {
		ok = false
	}
	if ok && name == "" {
		name = from.menuProfile()
	}
	p := &agentPage{d: d, kit: kit, profile: name}
	if ok {
		p.chat = from.id
	}
	p.list = pageList(kit, pageSpec{
		title:   "Agent",
		key:     agentScreen,
		intro:   p.intro,
		rows:    p.rows,
		empty:   func() string { return tui.Waiting(p.loaded, p.err, "") },
		refresh: p.reread,
		made:    p.made,
	})
	hub, cmd := kit.Show(agentScreen, p.list)
	p.hub = hub
	p.options = configapp.NewRows(kit, hub, d.settings, name)
	p.options.Watch(p.list)
	return tea.Batch(cmd, p.load(job))
}

// Count that moves as what the pages of the area show changes, which their rows are made again by
func (p *agentPage) made() uint64 { return p.moved + readsOf(p.options) }

// Reads the page again at the person's asking, the note under it saying so until it is in
func (p *agentPage) reread() tea.Cmd {
	p.hub.Busy("Reading the settings again...")
	p.noted = true
	return p.load("")
}

// Clears the note that says the page is being read again
func (p *agentPage) endNote() {
	if p.noted {
		p.noted = false
		if p.hub.Waiting() {
			p.hub.Quiet()
		}
	}
}

// What the area is, and in the warm color what is wrong with the window's model
func (p *agentPage) intro() []string {
	lines := []string{"The model that answers you and how it works."}
	if p.held != nil && p.held.GetModel() == "" {
		lines = append(lines, render.Warm("This session has no model it can use. Pick one under Model.", p.kit.Env.Theme))
	}
	return lines
}

// Reads what the window keeps for itself, then the settings, then opens the job. The page is made of the settings, so why they can't be
// read is what it says in place of its rows
func (p *agentPage) load(job string) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		held, fresh := p.read(), p.readNew()
		used := p.accountUsed(held)
		_, err := p.d.settings.Get(p.kit.Env.Ctx, &configv1.GetRequest{Key: agentconfig.Model, Profile: p.profile})
		return func() tea.Cmd {
			p.held, p.fresh, p.used, p.err = held, fresh, used, err
			p.moved++
			if err != nil {
				p.endNote()
				p.loaded = false
				p.list.Refresh()
				return nil
			}
			return p.options.Load(func() tea.Cmd {
				p.endNote()
				p.loaded = true
				p.moved++
				p.list.Refresh()
				return p.job(job)
			})
		}
	})
}

// What the window the menu was opened from keeps for itself, nil for none or for a session of a profile the page does not show
func (p *agentPage) read() *agentv1.ChatResponse {
	if p.chat == "" {
		return nil
	}
	held, err := p.d.agents.Chat(p.kit.Env.Ctx, &agentv1.ChatRequest{SessionId: p.chat, Profile: p.profile})
	if err != nil {
		return nil
	}
	return held
}

// What a new session of the page's profile takes now, nil when it could not be read
func (p *agentPage) readNew() *agentv1.ChatResponse {
	fresh, err := p.d.agents.Chat(p.kit.Env.Ctx, &agentv1.ChatRequest{Profile: p.profile})
	if err != nil {
		return nil
	}
	return fresh
}

// The account the session's provider picks for a session that picks none, as its Account used setting says; empty when it can't be read
func (p *agentPage) accountUsed(held *agentv1.ChatResponse) string {
	if held.GetProvider() == "" {
		return ""
	}
	listed, err := p.d.providers.List(p.kit.Env.Ctx, &providerv1.ListRequest{Profile: p.profile})
	if err != nil {
		return ""
	}
	for _, entry := range listed.GetProviders() {
		if entry.GetName() != held.GetProvider() {
			continue
		}
		switch {
		case entry.GetPinned():
			for _, account := range entry.GetAccounts() {
				if account.GetName() == entry.GetAccount() {
					return account.GetTitle()
				}
			}
			return entry.GetAccount()
		case entry.GetRotate():
			return "Take turns"
		}
		return "In order"
	}
	return ""
}

// Levels a value comes from, said in a dim word after a value that is not the setting's own
const (
	levelSession  = "session"
	levelProfile  = "profile"
	levelProvider = "provider"
	levelModel    = "model"
)

// The value with the dim word of the level it comes from after it, the word alone for a value that is nothing
func tagged(kit *tui.Kit, value, level string) string {
	if level == "" {
		return value
	}
	tag := render.Dim(level, kit.Env.Theme)
	if value == "" {
		return tag
	}
	return value + " " + tag
}

// The model and its provider, nothing for no model
func modelWords(h *agentv1.ChatResponse) string {
	if h.GetModel() == "" {
		return ""
	}
	return h.GetModel() + " · " + h.GetProviderTitle()
}

// Title of the choice a setting of the page's profile holds, the value itself for a setting without choices
func (p *agentPage) profileValue(key string) string {
	setting := p.options.Setting(key)
	held := plain(setting.GetValue())
	for _, option := range setting.GetOptions() {
		if option.GetValue() == held {
			return option.GetTitle()
		}
	}
	return held
}

// Effort the profile's Reasoning effort gives, tagged profile, or the word model alone when it gives none and the model decides
func (p *agentPage) profileEffort() string {
	if effort := plain(p.options.Setting(agentconfig.ReasoningEffort).GetValue()); effort != "" {
		return tagged(p.kit, effortTitle(effort), levelProfile)
	}
	return tagged(p.kit, "", levelModel)
}

// Opens the job over the page, the menu closing once it is done when the person came straight to it
func (p *agentPage) job(job string) tea.Cmd {
	var open func() tea.Cmd
	// A setting this page changes with a view of its own names that view, as Settings opens the page for it
	switch job {
	case agentconfig.Model, agentconfig.Provider:
		p.hub.Direct()
		return p.change(agentconfig.Model, nil)
	case agentconfig.Aliases:
		job = jobShortcuts
	case agentconfig.Personalities:
		job = jobPersonalities
	}
	switch job {
	case jobModel:
		open = func() tea.Cmd { return p.change(agentconfig.Model, p.chooseModel) }
	case jobReasoning:
		open = func() tea.Cmd { return p.change(agentconfig.ReasoningEffort, p.chooseEffort) }
	case jobBusy:
		open = func() tea.Cmd { return p.change(agentconfig.BusyInputMode, p.chooseBusy) }
	case jobSpeed:
		open = func() tea.Cmd { return p.change(agentconfig.ServiceTier, p.chooseSpeed) }
	case jobMixture:
		open = func() tea.Cmd { return p.change(agentconfig.MixtureActive, p.chooseMixture) }
	case jobPersonality:
		open = func() tea.Cmd { return p.change(agentconfig.Personality, nil) }
	case jobShortcuts:
		return p.shortcuts("")
	case jobPrompt:
		return p.prompt()
	case jobPersonalities:
		return tea.Batch(p.prompt(), p.personalities(""))
	case jobLoops:
		return p.loops()
	default:
		if name, ok := strings.CutPrefix(job, jobShortcut); ok {
			return p.shortcuts(name)
		}
		if name, ok := strings.CutPrefix(job, jobOnePersona); ok {
			return tea.Batch(p.prompt(), p.personalities(name))
		}
		return nil
	}
	p.hub.Direct()
	return open()
}

// The control of This session when the page shows it, else the row of New sessions
func (p *agentPage) change(key string, chat func() tea.Cmd) tea.Cmd {
	if p.held != nil && chat != nil {
		return chat()
	}
	if setting := p.options.Setting(key); setting != nil {
		return p.options.Change(setting)
	}
	return nil
}

// Rows of the page once the settings were read
func (p *agentPage) rows() []pageRow {
	if !p.loaded {
		return nil
	}
	var rows []pageRow
	if p.held != nil {
		rows = append(rows, p.chatRows(p.held)...)
	}
	everyday, _ := p.options.Own(agentconfig.Key)
	if setting := p.options.Setting(agentconfig.Model); setting != nil {
		rows = append(rows, p.newRow(setting))
	}
	// How hard the session's model thinks in every session of the profile, a setting of the profile kept by model; unset, the effort the
	// profile's Reasoning effort gives
	if h := p.held; h != nil && h.GetModel() != "" {
		model := h.GetModel()
		value := effortTitle(h.GetModelEffort())
		if value == "" {
			value = p.profileEffort()
		}
		about := "How much " + model + " thinks in every session of this profile."
		rows = append(rows, pageRow{
			group:  newChats,
			cells:  []string{"Effort of " + model, changed(p.kit, h.GetModelEffort() != ""), value},
			detail: []string{about},
			hints:  []wm.Hint{{Action: "hub.use", Label: "change"}},
			words:  "reasoning effort " + model,
			use:    func(*cards.List) tea.Cmd { return p.chooseModelEffort() },
		})
	}
	for _, setting := range everyday {
		rows = append(rows, p.newRow(setting))
	}
	rows = append(rows, optionRows(p.options, newChats, p.options.Setting(agentconfig.Personality))...)
	shortcuts := openRow(p.kit, "Model shortcuts", countOf(p.options.Setting(agentconfig.Aliases), "shortcut"),
		"Short names you can use in place of a model's full name.", func() tea.Cmd { return p.shortcuts("") })
	shortcuts.group = newChats
	rows = append(rows, shortcuts)
	if info := p.options.Info(agentconfig.PromptKey); info != nil {
		everyday, advanced := p.options.Own(agentconfig.PromptKey, agentconfig.Personality)
		rows = append(rows, openRow(p.kit, info.GetTitle(), inside(append(append(everyday, advanced...), p.options.Setting(agentconfig.Personalities))),
			info.GetDescription()+".", p.prompt))
	}
	if info := p.options.Info(agentconfig.LoopKey); info != nil {
		everyday, advanced := p.options.Own(agentconfig.LoopKey)
		rows = append(rows, openRow(p.kit, info.GetTitle(), inside(append(everyday, advanced...)), info.GetDescription()+".", p.loops))
	}
	cells, open, ok := p.options.OwnAdvanced(agentconfig.Key)
	return append(rows, advancedRow(cells, open, ok, "Settings of the agent that few people change.")...)
}

// What a row that opens a page says is inside: how many settings, and how many of them were changed
func inside(settings []*configv1.Setting) string {
	said, changed := strs.Count(len(settings), "setting"), 0
	for _, setting := range settings {
		if setting.GetSource() != configv1.Source_SOURCE_DEFAULT {
			changed++
		}
	}
	if changed > 0 {
		said += ", " + strconv.Itoa(changed) + " changed"
	}
	return said
}

// countOf returns how many entries a table holds with the noun of one, nothing for an empty table.
func countOf(setting *configv1.Setting, noun string) string {
	if n := len(groupOf(setting.GetValue())); n > 0 {
		return strs.Count(n, noun)
	}
	return ""
}

// Row of a setting of New sessions. One the profile leaves unset shows the value it takes, tagged with the level that value comes from: the
// provider's default model, the effort the model has
func (p *agentPage) newRow(setting *configv1.Setting) pageRow {
	row := optionRow(p.options, setting, newChats)
	if plain(setting.GetValue()) != "" || len(row.cells) < 3 {
		return row
	}
	var value, level string
	switch setting.GetKey() {
	case agentconfig.Model:
		value, level = modelWords(p.fresh), levelProvider
	case agentconfig.ReasoningEffort:
		level = levelModel
		if p.fresh.GetEffortFrom() == "model" {
			value = effortTitle(p.fresh.GetEffort())
		}
	default:
		return row
	}
	row.cells = slices.Clone(row.cells)
	row.cells[2] = tagged(p.kit, value, level)
	return row
}

// Rows of the settings of the session: its model, its effort, what enter does while the agent works, its speed, the mixture its replies go
// through, and the account of its provider it is on. Each shows the value the session runs on, tagged session when it was chosen for it
func (p *agentPage) chatRows(h *agentv1.ChatResponse) []pageRow {
	chosen := func(own bool) string {
		if own {
			return levelSession
		}
		return ""
	}
	var modelNotes []string
	if next := h.GetModelOnce(); next != "" {
		modelNotes = append(modelNotes, "Your next reply uses "+next+".")
	}
	// The account shows only where the provider has more than one
	account, accountLevel := "", ""
	if h.GetAccounts() > 1 {
		account, accountLevel = h.GetAccountTitle(), chosen(h.GetAccount() != "")
	}
	return []pageRow{
		p.chatRow("Model", tagged(p.kit, modelWords(h), chosen(h.GetOwnModel())), "The model this session uses.", "/model", modelNotes,
			h.GetOwnModel(), p.chooseModel, func() (string, error) { return p.setModel("", "", "", "", true) }),
		p.chatRow("Reasoning effort", tagged(p.kit, effortTitle(h.GetEffort()), chosen(h.GetOwnEffort())),
			"How much the model thinks before it answers in this session.", "/reasoning", effortNotes(h), h.GetOwnEffort(), p.chooseEffort,
			func() (string, error) { return p.setEffort("", true) }),
		p.chatRow("Enter while busy", tagged(p.kit, agentconfig.BusyTitle(h.GetBusy()), chosen(h.GetOwnBusy())),
			"What happens to a message you send while the agent is working.", "/busy", nil, h.GetOwnBusy(), p.chooseBusy,
			func() (string, error) { return p.setBusy("", true) }),
		p.chatRow("Speed", tagged(p.kit, provider.SpeedTitle(h.GetSpeed()), chosen(h.GetOwnSpeed())),
			"Whether the model is asked to answer faster, at a higher price.", "/fast", speedNotes(h), h.GetOwnSpeed(), p.chooseSpeed,
			func() (string, error) { return p.setSpeed("", true) }),
		p.chatRow("Mixture", tagged(p.kit, h.GetMixture(), chosen(h.GetOwnMixture())),
			"The mixture of agents every reply of this session goes through.", "/moa use", nil, h.GetOwnMixture(), p.chooseMixture,
			func() (string, error) { return p.setMixture("", true) }),
		p.chatRow("Account", tagged(p.kit, account, accountLevel), "The account of "+h.GetProviderTitle()+" this session is on.", "", nil,
			h.GetAccount() != "", p.chooseAccount, func() (string, error) { return p.setAccount(h.GetProvider(), "") }),
	}
}

// One row of This session: its name and the value with its tag; in the pane what it is, where the value comes from, and the command that
// changes it too. Enter opens its control, and reset lets go of the session's pick so it takes what new sessions take now
func (p *agentPage) chatRow(name, value, about, slash string, notes []string, own bool, open func() tea.Cmd,
	reset func() (string, error)) pageRow {
	t := p.kit.Env.Theme
	detail := append([]string{about}, notes...)
	if slash != "" {
		detail = append(detail, render.Dim("Also "+slash, t))
	}
	hints := []wm.Hint{{Action: "hub.use", Label: "change"}}
	if own {
		detail = append(detail, render.Cool("Chosen for this session. "+p.kit.Env.Keys.Reach("hub.remove")+" gives it the profile's value.", t))
		hints = append(hints, wm.Hint{Action: "hub.remove", Label: "reset"})
	}
	return pageRow{group: thisChat, cells: []string{name, "", value}, detail: detail, hints: hints, words: about + " " + slash,
		use: func(*cards.List) tea.Cmd { return open() },
		remove: func(l *cards.List) tea.Cmd {
			if !own {
				return nil
			}
			l.Confirm(cards.Question{Text: "Use the profile's " + strings.ToLower(name) + " in this session?", Verb: "Reset"}, func() tea.Cmd {
				return p.keep(reset)
			})
			return nil
		}}
}

// Keeps a value of the window through the server's one function for it, then reads the window again and says what the control says; the job
// finishes, closing the menu when the person came straight to it
func (p *agentPage) keep(set func() (string, error)) tea.Cmd {
	if p.hub.Shown() {
		p.hub.Busy("Saving...")
	}
	return tui.Async(func() func() tea.Cmd {
		said, err := set()
		held, fresh := p.read(), p.readNew()
		used := p.accountUsed(held)
		return func() tea.Cmd {
			if err != nil {
				return p.hub.Fail(tui.Reason(err))
			}
			if held != nil {
				p.held, p.used = held, used
				p.moved++
			}
			if fresh != nil {
				p.fresh = fresh
				p.moved++
			}
			p.list.Refresh()
			return tea.Batch(p.hub.Done(said), p.hub.Finish(nil))
		}
	})
}

// Switches the session to the model of the provider as far as the reach says, this session for none, the token of the person's
// confirmation handed on where the guards warned of it; or with clear gives it the new-session model
func (p *agentPage) setModel(name, model, confirm, reach string, clear bool) (string, error) {
	response, err := p.d.agents.SetModel(p.kit.Env.Ctx, &agentv1.SetModelRequest{SessionId: p.chat, Provider: name, Model: model, Clear: clear,
		Profile: p.profile, Confirm: confirm, Reach: reach})
	return response.GetSaid(), err
}

// Reaches a pick of a model may have, as SetModelRequest names them
const (
	reachSession = "session"
	reachGlobal  = "global"
	reachOnce    = "once"
)

// How far the pick of the model reaches, asked after the model and before the pick takes effect: this session, new sessions and this one,
// or the next reply only
func (p *agentPage) chooseReach(model string, done func(reach string) tea.Cmd) tea.Cmd {
	choices := []tui.Choice{
		{ID: reachSession, Title: "This session", Detail: "This session answers with " + model + " from now on"},
		{ID: reachGlobal, Title: "Every session", Detail: "New sessions of the profile start with " + model + " too"},
		{ID: reachOnce, Title: "Next reply", Detail: "Your next message only, then the session goes back to its model"},
	}
	return pickMarked(p.kit, p.hub, "Use "+model+" for", nil, choices, reachSession, done)
}

func (p *agentPage) setEffort(effort string, clear bool) (string, error) {
	response, err := p.d.agents.SetEffort(p.kit.Env.Ctx, &agentv1.SetEffortRequest{SessionId: p.chat, Effort: effort, Clear: clear, Profile: p.profile})
	return response.GetSaid(), err
}

func (p *agentPage) setBusy(mode string, clear bool) (string, error) {
	response, err := p.d.agents.SetBusy(p.kit.Env.Ctx, &agentv1.SetBusyRequest{SessionId: p.chat, Mode: mode, Clear: clear, Profile: p.profile})
	return response.GetSaid(), err
}

func (p *agentPage) setSpeed(speed string, clear bool) (string, error) {
	response, err := p.d.agents.SetSpeed(p.kit.Env.Ctx, &agentv1.SetSpeedRequest{SessionId: p.chat, Speed: speed, Clear: clear, Profile: p.profile})
	return response.GetSaid(), err
}

// Sends the session's replies through the mixture of the name, none for no mixture, or with clear gives it the new-session mixture
func (p *agentPage) setMixture(name string, clear bool) (string, error) {
	response, err := p.d.agents.SetMixture(p.kit.Env.Ctx, &agentv1.SetMixtureRequest{SessionId: p.chat, Mixture: name, Clear: clear, Profile: p.profile})
	return response.GetSaid(), err
}

// Lines of the pane of the session's speed: that its model has no faster tier, so requests go at normal speed, or that automatic or first
// reply speed is fast now; and a run or a subagent's task that set it
func speedNotes(h *agentv1.ChatResponse) []string {
	var notes []string
	switch {
	case h.GetSpeed() != provider.SpeedNormal && h.GetTier() == "":
		notes = append(notes, "This model has no faster tier, so requests go at normal speed.")
	case h.GetFastUntil().AsTime().After(time.Now()):
		notes = append(notes, "Fast now.")
	}
	switch h.GetSpeedFrom() {
	case "run":
		notes = append(notes, "The run sets this for the reply running.")
	case "subagent":
		notes = append(notes, "The subagent's task sets this.")
	}
	return notes
}

// Puts the session on the account of the provider, or with none lets the provider choose again; the provider as the row read it, since this
// runs off the app's goroutine
func (p *agentPage) setAccount(name, account string) (string, error) {
	response, err := p.d.agents.SetAccount(p.kit.Env.Ctx, &agentv1.SetAccountRequest{SessionId: p.chat, Provider: name, Account: account,
		Clear: account == "", Profile: p.profile})
	return response.GetSaid(), err
}

// First choice of a picker of this session, which lets go of the session's pick: the value new sessions take now, tagged profile
func (p *agentPage) letGo(value string) []tui.Choice {
	return []tui.Choice{{Title: tagged(p.kit, value, levelProfile)}}
}

// The model picker for this session, the model new sessions take now first
func (p *agentPage) chooseModel() tea.Cmd {
	h := p.held
	ask := tui.Ask{Title: "Model", Intro: []string{"The model this session uses."}, Profile: p.profile, First: p.letGo(modelWords(p.fresh)),
		Values: map[string]string{providerconfig.AskProvider: quoted(h.GetProvider()), providerconfig.AskModel: quoted(h.GetModel()),
			// The guards of the models host weigh a switch of the window's model by what it holds
			providerconfig.AskFrom: quoted(h.GetModel()), providerconfig.AskHeld: quoted(strconv.FormatInt(h.GetHeld(), 10))}}
	if !h.GetOwnModel() {
		ask.Values[providerconfig.AskModel] = "null"
	}
	ask.Done = func(values map[string]string) tea.Cmd {
		name, model := plain(values[providerconfig.AskProvider]), plain(values[providerconfig.AskModel])
		confirm := plain(values[providerconfig.AskConfirmed])
		if name == "" && model == "" {
			return p.keep(func() (string, error) { return p.setModel("", "", "", "", true) })
		}
		// How far the pick reaches is asked before it takes effect
		return p.chooseReach(cmp.Or(model, name), func(reach string) tea.Cmd {
			return p.keep(func() (string, error) { return p.setModel(name, model, confirm, reach, false) })
		})
	}
	cmd, _ := p.kit.Choose(p.hub, providerconfig.PickModel, ask)
	return cmd
}

// How hard the session's model thinks, picked from the efforts that model has, the effort it takes without a pick first: Reasoning by
// model for its model, else the profile's Reasoning effort
func (p *agentPage) chooseEffort() tea.Cmd {
	h := p.held
	current := ""
	if h.GetOwnEffort() {
		current = h.GetEffort()
	}
	first := p.letGo(effortTitle(cmp.Or(h.GetModelEffort(), plain(p.options.Setting(agentconfig.ReasoningEffort).GetValue()))))
	return p.d.chooseEffort(p.kit, p.hub, tui.Ask{Profile: p.profile, First: first}, h.GetProvider(), h.GetModel(), h.GetModel(), current,
		func(effort string) tea.Cmd {
			return p.keep(func() (string, error) { return p.setEffort(effort, effort == "") })
		})
}

// What enter does in the session while the agent works, picked from the choices of its setting, the profile's first
func (p *agentPage) chooseBusy() tea.Cmd {
	setting := p.options.Setting(agentconfig.BusyInputMode)
	choices := p.letGo(p.profileValue(agentconfig.BusyInputMode))
	for _, option := range setting.GetOptions() {
		choices = append(choices, tui.Choice{ID: option.GetValue(), Title: option.GetTitle(), Detail: option.GetDescription()})
	}
	current := ""
	if p.held.GetOwnBusy() {
		current = p.held.GetBusy()
	}
	return pickMarked(p.kit, p.hub, "Enter while busy", []string{"What happens to a message you send while the agent is working."},
		choices, current, func(mode string) tea.Cmd {
			return p.keep(func() (string, error) { return p.setBusy(mode, mode == "") })
		})
}

// How fast the session's model is asked to answer, picked from the choices of its setting, the profile's first
func (p *agentPage) chooseSpeed() tea.Cmd {
	choices := p.letGo(provider.SpeedTitle(plain(p.options.Setting(agentconfig.ServiceTier).GetValue())))
	for _, option := range provider.SpeedChoices() {
		choices = append(choices, tui.Choice{ID: option.Value, Title: option.Title, Detail: option.About})
	}
	current := ""
	if p.held.GetOwnSpeed() {
		current = p.held.GetSpeed()
	}
	return pickMarked(p.kit, p.hub, "Speed", []string{"Whether the model is asked to answer faster, at a higher price."}, choices,
		current, func(speed string) tea.Cmd {
			return p.keep(func() (string, error) { return p.setSpeed(speed, speed == "") })
		})
}

// Id of the choice of no mixture, which no mixture's name can be
const noMixture = ":off"

// The mixture the session's replies go through, picked from the mixtures of the profile, the profile's first and none after it
func (p *agentPage) chooseMixture() tea.Cmd {
	choices := append(p.letGo(p.profileValue(agentconfig.MixtureActive)), tui.Choice{ID: noMixture, Title: "Off"})
	if setting := p.options.Setting(agentconfig.MixtureActive); setting != nil {
		for _, option := range setting.GetOptions() {
			if option.GetValue() != "" {
				choices = append(choices, tui.Choice{ID: option.GetValue(), Title: option.GetTitle(), Detail: option.GetDescription()})
			}
		}
	}
	current := ""
	if p.held.GetOwnMixture() {
		current = cmp.Or(p.held.GetMixture(), noMixture)
	}
	return pickMarked(p.kit, p.hub, "Mixture", []string{"The mixture of agents every reply of this session goes through."}, choices, current,
		func(name string) tea.Cmd {
			return p.keep(func() (string, error) {
				if name == noMixture {
					return p.setMixture("", false)
				}
				return p.setMixture(name, name == "")
			})
		})
}

// The account of the session's provider, picked from its accounts, the one its provider's Account used picks first
func (p *agentPage) chooseAccount() tea.Cmd {
	h := p.held
	ask := tui.Ask{Title: "Account", Intro: []string{"The account of " + h.GetProviderTitle() + " this session is on."}, Profile: p.profile,
		First:  p.letGo(p.used),
		Values: map[string]string{providerconfig.AskProvider: quoted(h.GetProvider()), providerconfig.AskAccount: quoted(h.GetAccount())}}
	ask.Done = func(values map[string]string) tea.Cmd {
		account := plain(values[providerconfig.AskAccount])
		return p.keep(func() (string, error) { return p.setAccount(h.GetProvider(), account) })
	}
	cmd, _ := p.kit.Choose(p.hub, providerconfig.PickAccount, ask)
	return cmd
}

// Page of the prompt: your instructions and coding rules, your personalities, the rest of its settings, and those few people change
func (p *agentPage) prompt() tea.Cmd {
	info := p.options.Info(agentconfig.PromptKey)
	if info == nil {
		return nil
	}
	list := pageList(p.kit, pageSpec{
		title: info.GetTitle(),
		key:   agentScreen + ":prompt",
		intro: func() []string { return []string{info.GetDescription() + "."} },
		made:  p.made,
		rows: func() []pageRow {
			everyday, _ := p.options.Own(agentconfig.PromptKey, agentconfig.Personality)
			var rows []pageRow
			for _, setting := range everyday {
				rows = append(rows, optionRow(p.options, setting, ""))
				if setting.GetKey() == agentconfig.CodingInstructions {
					rows = append(rows, openRow(p.kit, "Your personalities", countOf(p.options.Setting(agentconfig.Personalities), "personality"),
						"Personalities of your own that you can pick by name.", func() tea.Cmd { return p.personalities("") }))
				}
			}
			cells, open, ok := p.options.OwnAdvanced(agentconfig.PromptKey, agentconfig.Personality)
			return append(rows, advancedRow(cells, open, ok, "Settings of the prompt that few people change.")...)
		},
	})
	p.options.Watch(list)
	return p.hub.Push(list)
}

// Page of the guards of tool loops
func (p *agentPage) loops() tea.Cmd {
	info := p.options.Info(agentconfig.LoopKey)
	if info == nil {
		return nil
	}
	list := pageList(p.kit, pageSpec{
		title: info.GetTitle(),
		key:   agentScreen + ":loops",
		intro: func() []string { return []string{info.GetDescription() + "."} },
		made:  p.made,
		rows: func() []pageRow {
			everyday, _ := p.options.Own(agentconfig.LoopKey)
			rows := optionRows(p.options, "", everyday...)
			cells, open, ok := p.options.OwnAdvanced(agentconfig.LoopKey)
			return append(rows, advancedRow(cells, open, ok, "Settings of tool loops that few people change.")...)
		},
	})
	p.options.Watch(list)
	return p.hub.Push(list)
}
