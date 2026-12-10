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
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Agent screen ID and sub-view job targets opened from screen arguments.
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

// Agent page section headings.
const (
	thisChat = "This session"
	newChats = "New sessions"
)

// agentArea returns the Agent settings screen.
func (d *desk) agentArea() tui.Screen {
	return tui.Screen{
		ID:      agentScreen,
		Group:   tui.GroupModels,
		Order:   10,
		Title:   "Agent",
		Short:   "Configure the agent and its default model",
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
	// Profile shown on the page. Empty selects the active profile.
	profile string
	// Session ID and settings snapshot for the focused window, or nil if missing, in another profile, or read-only.
	chat string
	held *agentv1.ChatResponse
	// Default settings for new sessions in this profile, loaded alongside held.
	fresh *agentv1.ChatResponse
	list  *cards.List
	// Whether settings loaded and any load error.
	loaded bool
	err    error
	// Monotonic counter incremented when displayed data changes.
	moved uint64
	// True while a manual refresh status message is active.
	noted bool
}

// openAgent opens the Agent settings screen and runs any requested sub-view job after loading.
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

// made returns a counter that increments whenever page data changes.
func (p *agentPage) made() uint64 { return p.moved + readsOf(p.options) }

// reread triggers a manual reload of the page data.
func (p *agentPage) reread() tea.Cmd {
	p.hub.Busy("Refreshing settings...")
	p.noted = true
	return p.load("")
}

// endNote clears the active refresh status message.
func (p *agentPage) endNote() {
	if p.noted {
		p.noted = false
		if p.hub.Waiting() {
			p.hub.Quiet()
		}
	}
}

// load fetches session settings, profile defaults, and agent settings, then opens job if set.
func (p *agentPage) load(job string) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		held, fresh := p.read(), p.readNew()
		_, err := p.d.settings.Get(p.kit.Env.Ctx, &configv1.GetRequest{Key: agentconfig.Model, Profile: p.profile})
		return func() tea.Cmd {
			p.held, p.fresh, p.err = held, fresh, err
			p.moved++
			if err != nil {
				p.endNote()
				p.loaded = false
				p.list.Refresh()
				return p.hub.Fail(lang.Reason(err))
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

// read fetches the focused session's settings, or nil if unavailable or in another profile.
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

// readNew fetches default settings for new sessions in the page's profile, or nil on error.
func (p *agentPage) readNew() *agentv1.ChatResponse {
	fresh, err := p.d.agents.Chat(p.kit.Env.Ctx, &agentv1.ChatRequest{Profile: p.profile})
	if err != nil {
		return nil
	}
	return fresh
}

// Source tags shown dimmed after inherited values.
const (
	levelSession  = "session"
	levelProfile  = "profile"
	levelProvider = "provider"
	levelModel    = "model"
)

// tagged appends a dimmed source label to value when level is non-empty.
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

// modelWords formats the model and provider title, or returns "" if unset.
func modelWords(h *agentv1.ChatResponse) string {
	if h.GetModel() == "" {
		return ""
	}
	return safeLine(h.GetModel()) + " · " + safeLine(h.GetProviderTitle())
}

// profileEffort returns the profile's reasoning effort formatted with a profile tag.
func (p *agentPage) profileEffort() string {
	if effort := plain(p.options.Setting(agentconfig.ReasoningEffort).GetValue()); effort != "" {
		return tagged(p.kit, effortTitle(effort), levelProfile)
	}
	return ""
}

// job opens the requested sub-view over the Agent page.
func (p *agentPage) job(job string) tea.Cmd {
	var open func() tea.Cmd
	// Map setting keys passed from the Settings search to their corresponding sub-views.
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

// change edits the session-level setting if available, otherwise the profile default.
func (p *agentPage) change(key string, chat func() tea.Cmd) tea.Cmd {
	if p.held != nil && chat != nil {
		return chat()
	}
	if setting := p.options.Setting(key); setting != nil {
		return p.options.Change(setting)
	}
	return nil
}

// rows returns the sections and rows for the Agent page.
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
	// Per-model reasoning effort for this profile, falling back to the profile default.
	if h := p.held; h != nil && h.GetModel() != "" {
		model := safeLine(h.GetModel())
		value := effortTitle(h.GetModelEffort())
		if value == "" {
			value = p.profileEffort()
		}
		about := "Reasoning effort for " + model + " in all sessions for this profile."
		rows = append(rows, pageRow{
			group:  newChats,
			cells:  []string{model + " effort", changed(p.kit, h.GetModelEffort() != ""), value},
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
		"Short aliases for full model names.", func() tea.Cmd { return p.shortcuts("") })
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
	return append(rows, advancedRow(cells, open, ok, "Advanced settings.")...)
}

// inside summarizes the total and customized setting counts for a subpage row.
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

// countOf formats the entry count of a table setting with noun, or returns "" if empty.
func countOf(setting *configv1.Setting, noun string) string {
	if n := len(groupOf(setting.GetValue())); n > 0 {
		return strs.Count(n, noun)
	}
	return ""
}

// newRow builds a New sessions row, showing inherited provider or model defaults when the profile setting is empty.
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
		if p.fresh.GetEffortFrom() == "model" {
			value, level = effortTitle(p.fresh.GetEffort()), levelModel
		}
	}
	if value == "" {
		return row
	}
	row.cells = slices.Clone(row.cells)
	row.cells[2] = tagged(p.kit, value, level)
	return row
}

// chatRows builds the This session rows, tagging session-specific overrides.
func (p *agentPage) chatRows(h *agentv1.ChatResponse) []pageRow {
	chosen := func(own bool) string {
		if own {
			return levelSession
		}
		return ""
	}
	// Sanitize session strings before rendering.
	var modelNotes []string
	if next := safeLine(h.GetModelOnce()); next != "" {
		modelNotes = append(modelNotes, "Your next reply uses "+next+".")
	}
	// Show the account row only when the provider has multiple accounts.
	account, accountLevel := "", ""
	if h.GetAccounts() > 1 {
		account, accountLevel = safeLine(h.GetAccountTitle()), chosen(h.GetAccount() != "")
	}
	return []pageRow{
		p.chatRow("Model", tagged(p.kit, modelWords(h), chosen(h.GetOwnModel())), "The model this session uses.", "/model", modelNotes,
			h.GetOwnModel(), p.chooseModel, func() (string, error) { return p.setModel("", "", "", "", true) }),
		p.chatRow("Reasoning effort", tagged(p.kit, effortTitle(h.GetEffort()), chosen(h.GetOwnEffort())),
			"Reasoning effort for this session.", "/reasoning", effortNotes(h), h.GetOwnEffort(), p.chooseEffort,
			func() (string, error) { return p.setEffort("", true) }),
		p.chatRow("Enter while busy", tagged(p.kit, agentconfig.BusyTitle(h.GetBusy()), chosen(h.GetOwnBusy())),
			"How to handle messages sent while the agent is working.", "/busy", nil, h.GetOwnBusy(), p.chooseBusy,
			func() (string, error) { return p.setBusy("", true) }),
		p.chatRow("Speed", tagged(p.kit, provider.SpeedTitle(h.GetSpeed()), chosen(h.GetOwnSpeed())),
			"Request faster responses at higher cost.", "/fast", speedNotes(h), h.GetOwnSpeed(), p.chooseSpeed,
			func() (string, error) { return p.setSpeed("", true) }),
		p.chatRow("Mixture", tagged(p.kit, safeLine(h.GetMixture()), chosen(h.GetOwnMixture())),
			"The agent mixture used for every reply in this session.", "/moa use", nil, h.GetOwnMixture(), p.chooseMixture,
			func() (string, error) { return p.setMixture("", true) }),
		p.chatRow("Account", tagged(p.kit, account, accountLevel), "Active "+safeLine(h.GetProviderTitle())+" account for this session.", "", nil,
			h.GetAccount() != "", p.chooseAccount, func() (string, error) { return p.setAccount(h.GetProvider(), "") }),
	}
}

// chatRow builds a row under This session with detail text, slash hint, and optional reset confirmation.
func (p *agentPage) chatRow(name, value, about, slash string, notes []string, own bool, open func() tea.Cmd,
	reset func() (string, error)) pageRow {
	t := p.kit.Env.Theme
	detail := append([]string{about}, notes...)
	if slash != "" {
		detail = append(detail, render.Dim("Also "+slash, t))
	}
	hints := []wm.Hint{{Action: "hub.use", Label: "change"}}
	if own {
		detail = append(detail, render.Cool("Set for this session. Resetting restores the profile default.", t))
		hints = append(hints, wm.Hint{Action: "hub.remove", Label: "reset"})
	}
	return pageRow{group: thisChat, cells: []string{name, "", value}, detail: detail, hints: hints, words: about + " " + slash,
		use: func(*cards.List) tea.Cmd { return open() },
		remove: func(l *cards.List) tea.Cmd {
			if !own {
				return nil
			}
			l.Confirm(cards.Question{Text: "Reset " + strings.ToLower(name) + " to the profile default for this session?", Verb: "Reset"}, func() tea.Cmd {
				return p.keep(reset)
			})
			return nil
		}}
}

// keep applies a session mutation, reloads state, and displays the server response.
func (p *agentPage) keep(set func() (string, error)) tea.Cmd {
	if p.hub.Shown() {
		p.hub.Busy("Saving...")
	}
	return tui.Async(func() func() tea.Cmd {
		said, err := set()
		held, fresh := p.read(), p.readNew()
		return func() tea.Cmd {
			if err != nil {
				return p.hub.Fail(lang.Reason(err))
			}
			if held != nil {
				p.held = held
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

// setModel updates or clears the session model across the specified scope.
func (p *agentPage) setModel(name, model, confirm, reach string, clear bool) (string, error) {
	response, err := p.d.agents.SetModel(p.kit.Env.Ctx, &agentv1.SetModelRequest{SessionId: p.chat, Provider: name, Model: model, Clear: clear,
		Profile: p.profile, Confirm: confirm, Reach: reach})
	return response.GetSaid(), err
}

// Scope values expected by SetModelRequest.
const (
	reachSession = "session"
	reachGlobal  = "global"
	reachOnce    = "once"
)

// chooseReach prompts for how broadly to apply the selected model.
func (p *agentPage) chooseReach(model string, done func(reach string) tea.Cmd) tea.Cmd {
	choices := []tui.Choice{
		{ID: reachSession, Title: "This session", Detail: "Use " + model + " for this session"},
		{ID: reachGlobal, Title: "Every session", Detail: "New sessions in this profile also start with " + model},
		{ID: reachOnce, Title: "Next reply", Detail: "Use for the next message only, then revert"},
	}
	return p.kit.PickFrom(p.hub, "Use "+model+" for", nil, "choose", choices, reachSession, func(choice tui.Choice) tea.Cmd {
		return done(choice.ID)
	})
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

// setMixture sets, clears, or resets the session mixture.
func (p *agentPage) setMixture(name string, clear bool) (string, error) {
	response, err := p.d.agents.SetMixture(p.kit.Env.Ctx, &agentv1.SetMixtureRequest{SessionId: p.chat, Mixture: name, Clear: clear, Profile: p.profile})
	return response.GetSaid(), err
}

// speedNotes returns status lines explaining the active speed tier and its source.
func speedNotes(h *agentv1.ChatResponse) []string {
	var notes []string
	switch {
	case h.GetSpeed() != provider.SpeedNormal && h.GetTier() == "":
		notes = append(notes, "This model has no fast tier, so requests use normal speed.")
	case h.GetFastUntil().AsTime().After(time.Now()):
		notes = append(notes, "Fast now.")
	}
	switch h.GetSpeedFrom() {
	case "run":
		notes = append(notes, "Set by the active run.")
	case "subagent":
		notes = append(notes, "Set by the subagent task.")
	}
	return notes
}

// setAccount pins the session to a specific provider account, or clears the pin when account is empty.
func (p *agentPage) setAccount(name, account string) (string, error) {
	response, err := p.d.agents.SetAccount(p.kit.Env.Ctx, &agentv1.SetAccountRequest{SessionId: p.chat, Provider: name, Account: account,
		Clear: account == "", Profile: p.profile})
	return response.GetSaid(), err
}

// chooseModel opens the model picker for this session.
func (p *agentPage) chooseModel() tea.Cmd {
	h := p.held
	ask := tui.Ask{Title: "Model", Intro: []string{"The model this session uses."}, Profile: p.profile,
		Values: map[string]string{providerconfig.AskProvider: quoted(h.GetProvider()), providerconfig.AskModel: quoted(h.GetModel()),
			// Guard checks weigh switching away from the active model against accumulated token count.
			providerconfig.AskFrom: quoted(h.GetModel()), providerconfig.AskHeld: quoted(strconv.FormatInt(h.GetHeld(), 10))}}
	if h.GetOwnModel() {
		ask.Empty = func() tea.Cmd { return p.keep(func() (string, error) { return p.setModel("", "", "", "", true) }) }
	}
	ask.Done = func(values map[string]string) tea.Cmd {
		name, model := plain(values[providerconfig.AskProvider]), plain(values[providerconfig.AskModel])
		confirm := plain(values[providerconfig.AskConfirmed])
		// Prompt for scope before applying the model change.
		return p.chooseReach(cmp.Or(model, name), func(reach string) tea.Cmd {
			return p.keep(func() (string, error) { return p.setModel(name, model, confirm, reach, false) })
		})
	}
	cmd, _ := p.kit.Choose(p.hub, providerconfig.PickModel, ask)
	return cmd
}

// chooseEffort opens the reasoning effort picker for the session's active model.
func (p *agentPage) chooseEffort() tea.Cmd {
	h := p.held
	ask := tui.Ask{Profile: p.profile}
	if h.GetOwnEffort() {
		ask.Empty = func() tea.Cmd { return p.keep(func() (string, error) { return p.setEffort("", true) }) }
	}
	return p.d.chooseEffort(p.kit, p.hub, ask, h.GetProvider(), h.GetModel(), h.GetModel(), h.GetEffort(), func(effort string) tea.Cmd {
		return p.keep(func() (string, error) { return p.setEffort(effort, false) })
	})
}

// chooseBusy opens the picker for Enter behavior during an active reply.
func (p *agentPage) chooseBusy() tea.Cmd {
	var choices []tui.Choice
	for _, option := range p.options.Setting(agentconfig.BusyInputMode).GetOptions() {
		choices = append(choices, tui.Choice{ID: option.GetValue(), Title: option.GetTitle(), Detail: option.GetDescription()})
	}
	return pickOwn(p.kit, p.hub, "Enter while busy", []string{"How to handle messages sent while the agent is working."},
		choices, p.held.GetBusy(), p.held.GetOwnBusy(), func(mode string) tea.Cmd {
			return p.keep(func() (string, error) { return p.setBusy(mode, mode == "") })
		})
}

// chooseSpeed opens the response speed picker for the session.
func (p *agentPage) chooseSpeed() tea.Cmd {
	var choices []tui.Choice
	for _, option := range provider.SpeedChoices() {
		choices = append(choices, tui.Choice{ID: option.Value, Title: option.Title, Detail: option.About})
	}
	return pickOwn(p.kit, p.hub, "Speed", []string{"Request faster responses at higher cost."}, choices,
		p.held.GetSpeed(), p.held.GetOwnSpeed(), func(speed string) tea.Cmd {
			return p.keep(func() (string, error) { return p.setSpeed(speed, speed == "") })
		})
}

// noMixture disables the mixture override. A leading dot prevents collisions with valid table keys.
const noMixture = ".off"

// chooseMixture opens the mixture picker for the session.
func (p *agentPage) chooseMixture() tea.Cmd {
	var choices []tui.Choice
	if setting := p.options.Setting(agentconfig.MixtureActive); setting != nil {
		for _, option := range setting.GetOptions() {
			if option.GetValue() != "" {
				choices = append(choices, tui.Choice{ID: option.GetValue(), Title: option.GetTitle(), Detail: option.GetDescription()})
			}
		}
		if plain(setting.GetValue()) != "" {
			choices = append(choices, tui.Choice{ID: noMixture, Title: "Off"})
		}
	}
	own := p.held.GetOwnMixture()
	current := p.held.GetMixture()
	if own && current == "" {
		current = noMixture
	}
	return pickOwn(p.kit, p.hub, "Mixture", []string{"The agent mixture used for every reply in this session."}, choices, current, own,
		func(name string) tea.Cmd {
			return p.keep(func() (string, error) {
				if name == noMixture {
					return p.setMixture("", false)
				}
				return p.setMixture(name, name == "")
			})
		})
}

// chooseAccount opens the provider account picker for the session.
func (p *agentPage) chooseAccount() tea.Cmd {
	h := p.held
	ask := tui.Ask{Title: "Account", Intro: []string{"Active " + safeLine(h.GetProviderTitle()) + " account for this session."}, Profile: p.profile,
		Values: map[string]string{providerconfig.AskProvider: quoted(h.GetProvider()), providerconfig.AskAccount: quoted(h.GetAccount())}}
	if h.GetAccount() != "" {
		ask.Empty = func() tea.Cmd { return p.keep(func() (string, error) { return p.setAccount(h.GetProvider(), "") }) }
	}
	ask.Done = func(values map[string]string) tea.Cmd {
		account := plain(values[providerconfig.AskAccount])
		return p.keep(func() (string, error) { return p.setAccount(h.GetProvider(), account) })
	}
	cmd, _ := p.kit.Choose(p.hub, providerconfig.PickAccount, ask)
	return cmd
}

// prompt opens the Prompt settings subpage.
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
						"Custom personalities selectable by name.", func() tea.Cmd { return p.personalities("") }))
				}
			}
			cells, open, ok := p.options.OwnAdvanced(agentconfig.PromptKey, agentconfig.Personality)
			return append(rows, advancedRow(cells, open, ok, "Advanced settings.")...)
		},
	})
	p.options.Watch(list)
	return p.hub.Push(list)
}

// loops opens the Tool loops settings subpage.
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
			return append(rows, advancedRow(cells, open, ok, "Advanced settings.")...)
		},
	})
	p.options.Watch(list)
	return p.hub.Push(list)
}
