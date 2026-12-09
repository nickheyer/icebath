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

// Agent area screen ID and the jobs its argument opens over the page: the model, the reasoning effort, what enter does while the agent
// works, the speed, the mixture, the personality, and the pages for model shortcuts, the prompt, your personalities and tool loops. The
// shortcut and personality prefixes followed by a name open the page for that one shortcut or personality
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

// Agent page headings: the settings for the focused window's session, and the starting settings for new sessions in the profile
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
	// Profile shown on the page, the one in use when empty
	profile string
	// Session in the focused window when the menu opened, and the page's copy of its settings. The settings stay nil when there is no such
	// session, when it belongs to another profile, or when this terminal may not write it
	chat string
	held *agentv1.ChatResponse
	// Starting settings for new sessions in the profile, read along with held
	fresh *agentv1.ChatResponse
	list  *cards.List
	// Whether the settings were read, and the error when reading them failed
	loaded bool
	err    error
	// Count that moves as what the pages show changes: the settings read or saved, what the window keeps read again, the names of the
	// providers come in
	moved uint64
	// The note under the page says the settings are being read again, until they are in
	noted bool
}

// Opens the page: what the area is, This session when the menu was opened over a window with a session this terminal may write, New
// sessions for that session's profile, then the pages inside it. The job named by the argument opens over the page once it is read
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

// Count that moves whenever what the area's pages show changes. The pages make their rows again when it moves
func (p *agentPage) made() uint64 { return p.moved + readsOf(p.options) }

// Reads the page again at the user's asking, the note under it saying so until it is in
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

// load reads what the window keeps for itself, then the settings, then opens the job. The page is made of the settings, so when they can't
// be read the page shows the kit's static failed text in place of its rows, and the reason is a toast.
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

// Reads the settings the focused window keeps for its session. Nil when the page has no session, when the session belongs to a profile
// the page does not show, or when reading fails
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

// Reads the settings a new session in the page's profile starts with, nil when reading fails
func (p *agentPage) readNew() *agentv1.ChatResponse {
	fresh, err := p.d.agents.Chat(p.kit.Env.Ctx, &agentv1.ChatRequest{Profile: p.profile})
	if err != nil {
		return nil
	}
	return fresh
}

// Level words for the source of a value, shown dim after a value that comes from somewhere other than the setting itself
const (
	levelSession  = "session"
	levelProfile  = "profile"
	levelProvider = "provider"
	levelModel    = "model"
)

// The value followed by the dim word for its level, the plain value when there is no level, and the bare word when the value is empty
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

// The model and its provider, or nothing when there is no model. Both come with the session, so they go through safeLine
func modelWords(h *agentv1.ChatResponse) string {
	if h.GetModel() == "" {
		return ""
	}
	return safeLine(h.GetModel()) + " · " + safeLine(h.GetProviderTitle())
}

// The effort set by the profile's Reasoning effort setting, tagged profile, or nothing when that setting is empty
func (p *agentPage) profileEffort() string {
	if effort := plain(p.options.Setting(agentconfig.ReasoningEffort).GetValue()); effort != "" {
		return tagged(p.kit, effortTitle(effort), levelProfile)
	}
	return ""
}

// Opens the job over the page. When the user came straight to the job, the menu closes once it is done
func (p *agentPage) job(job string) tea.Cmd {
	var open func() tea.Cmd
	// Settings opens this page with a setting key as the job when that setting has its own view here, so the key turns into the job for
	// that view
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

// Opens the control under This session when the page shows that heading, otherwise the setting's row under New sessions
func (p *agentPage) change(key string, chat func() tea.Cmd) tea.Cmd {
	if p.held != nil && chat != nil {
		return chat()
	}
	if setting := p.options.Setting(key); setting != nil {
		return p.options.Change(setting)
	}
	return nil
}

// The page rows, empty until the settings are read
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
	// How hard the session's model thinks in every session in the profile, a profile setting kept per model. When it is not set, the row
	// shows the effort from the profile's Reasoning effort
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
	return append(rows, advancedRow(cells, open, ok, "Advanced settings.")...)
}

// Words for a row that opens a page, saying what is inside: how many settings, and how many of them were changed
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

// countOf returns the number of table entries counted with the given noun, or nothing when the table is empty.
func countOf(setting *configv1.Setting, noun string) string {
	if n := len(groupOf(setting.GetValue())); n > 0 {
		return strs.Count(n, noun)
	}
	return ""
}

// newRow returns the row for a New sessions setting. When the profile leaves the setting unset, the row shows the value new sessions get
// from another level, tagged with that level: the provider's default model, or the effort that Reasoning by model sets for the model. The
// value stays empty when no level sets it.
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

// Rows for the session settings: its model, its effort, what enter does while the agent works, its speed, the mixture for its replies,
// and the provider account it uses. Each shows the value in force for the session, tagged session when the session chose it
func (p *agentPage) chatRows(h *agentv1.ChatResponse) []pageRow {
	chosen := func(own bool) string {
		if own {
			return levelSession
		}
		return ""
	}
	// The models, the account, the mixture and the provider come with the session, so they go through safeLine
	var modelNotes []string
	if next := safeLine(h.GetModelOnce()); next != "" {
		modelNotes = append(modelNotes, "Your next reply uses "+next+".")
	}
	// The account shows only where the provider has more than one
	account, accountLevel := "", ""
	if h.GetAccounts() > 1 {
		account, accountLevel = safeLine(h.GetAccountTitle()), chosen(h.GetAccount() != "")
	}
	return []pageRow{
		p.chatRow("Model", tagged(p.kit, modelWords(h), chosen(h.GetOwnModel())), "The model this session uses.", "/model", modelNotes,
			h.GetOwnModel(), p.chooseModel, func() (string, error) { return p.setModel("", "", "", "", true) }),
		p.chatRow("Reasoning effort", tagged(p.kit, effortTitle(h.GetEffort()), chosen(h.GetOwnEffort())),
			"How much the model thinks before it answers in this session.", "/reasoning", effortNotes(h), h.GetOwnEffort(), p.chooseEffort,
			func() (string, error) { return p.setEffort("", true) }),
		p.chatRow("Enter while busy", tagged(p.kit, agentconfig.BusyTitle(h.GetBusy()), chosen(h.GetOwnBusy())),
			"How to handle messages sent while the agent is working.", "/busy", nil, h.GetOwnBusy(), p.chooseBusy,
			func() (string, error) { return p.setBusy("", true) }),
		p.chatRow("Speed", tagged(p.kit, provider.SpeedTitle(h.GetSpeed()), chosen(h.GetOwnSpeed())),
			"Whether the model is asked to answer faster, at a higher price.", "/fast", speedNotes(h), h.GetOwnSpeed(), p.chooseSpeed,
			func() (string, error) { return p.setSpeed("", true) }),
		p.chatRow("Mixture", tagged(p.kit, safeLine(h.GetMixture()), chosen(h.GetOwnMixture())),
			"The agent mixture used for every reply in this session.", "/moa use", nil, h.GetOwnMixture(), p.chooseMixture,
			func() (string, error) { return p.setMixture("", true) }),
		p.chatRow("Account", tagged(p.kit, account, accountLevel), "This session's "+safeLine(h.GetProviderTitle())+" account.", "", nil,
			h.GetAccount() != "", p.chooseAccount, func() (string, error) { return p.setAccount(h.GetProvider(), "") }),
	}
}

// One row under This session: its name and its tagged value. The pane shows what it is, where the value comes from, and the command that
// changes it. Enter opens its control, and reset clears the session's pick so the session takes the profile's value again
func (p *agentPage) chatRow(name, value, about, slash string, notes []string, own bool, open func() tea.Cmd,
	reset func() (string, error)) pageRow {
	t := p.kit.Env.Theme
	detail := append([]string{about}, notes...)
	if slash != "" {
		detail = append(detail, render.Dim("Also "+slash, t))
	}
	hints := []wm.Hint{{Action: "hub.use", Label: "change"}}
	if own {
		detail = append(detail, render.Cool("Chosen for this session. Reset gives it the profile's value.", t))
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

// Keeps a value of the window through the server's one function for it, then reads the window again and says what the control says. The job
// finishes, closing the menu when the user came straight to it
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

// Switches the session to the provider's model for as far as the reach says, this session when the reach is empty. The confirmation token
// from the user goes along when the guards warned about the switch. With clear, the session takes the new-session model instead
func (p *agentPage) setModel(name, model, confirm, reach string, clear bool) (string, error) {
	response, err := p.d.agents.SetModel(p.kit.Env.Ctx, &agentv1.SetModelRequest{SessionId: p.chat, Provider: name, Model: model, Clear: clear,
		Profile: p.profile, Confirm: confirm, Reach: reach})
	return response.GetSaid(), err
}

// Reach values for a model pick, spelled the way SetModelRequest expects them
const (
	reachSession = "session"
	reachGlobal  = "global"
	reachOnce    = "once"
)

// Asks how far the model pick reaches, after the model and before the pick takes effect: this session, new sessions and this one, or
// the next reply only
func (p *agentPage) chooseReach(model string, done func(reach string) tea.Cmd) tea.Cmd {
	choices := []tui.Choice{
		{ID: reachSession, Title: "This session", Detail: "This session answers with " + model + " from now on"},
		{ID: reachGlobal, Title: "Every session", Detail: "New sessions in this profile also start with " + model},
		{ID: reachOnce, Title: "Next reply", Detail: "Your next message only, then the session goes back to its model"},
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

// Sends the session's replies through the named mixture, or through no mixture when the name is empty. With clear, the session takes the
// new-session mixture instead
func (p *agentPage) setMixture(name string, clear bool) (string, error) {
	response, err := p.d.agents.SetMixture(p.kit.Env.Ctx, &agentv1.SetMixtureRequest{SessionId: p.chat, Mixture: name, Clear: clear, Profile: p.profile})
	return response.GetSaid(), err
}

// Pane lines for the session speed: that its model has no faster tier, so requests go at normal speed, or that automatic or first reply
// speed is currently fast. Then a line when a run or a subagent's task set the speed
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

// Puts the session on an account with the provider, or with an empty account lets the provider choose again. The provider comes in from
// the row, since this runs off the app's goroutine
func (p *agentPage) setAccount(name, account string) (string, error) {
	response, err := p.d.agents.SetAccount(p.kit.Env.Ctx, &agentv1.SetAccountRequest{SessionId: p.chat, Provider: name, Account: account,
		Clear: account == "", Profile: p.profile})
	return response.GetSaid(), err
}

// Opens the model picker for this session with the session's model marked. While the session has its own model, the empty key clears it
// and the session takes the new-session model again
func (p *agentPage) chooseModel() tea.Cmd {
	h := p.held
	ask := tui.Ask{Title: "Model", Intro: []string{"The model this session uses."}, Profile: p.profile,
		Values: map[string]string{providerconfig.AskProvider: quoted(h.GetProvider()), providerconfig.AskModel: quoted(h.GetModel()),
			// The models host guards weigh the switch away from the window's model against how many tokens the session has
			providerconfig.AskFrom: quoted(h.GetModel()), providerconfig.AskHeld: quoted(strconv.FormatInt(h.GetHeld(), 10))}}
	if h.GetOwnModel() {
		ask.Empty = func() tea.Cmd { return p.keep(func() (string, error) { return p.setModel("", "", "", "", true) }) }
	}
	ask.Done = func(values map[string]string) tea.Cmd {
		name, model := plain(values[providerconfig.AskProvider]), plain(values[providerconfig.AskModel])
		confirm := plain(values[providerconfig.AskConfirmed])
		// How far the pick reaches is asked before it takes effect
		return p.chooseReach(cmp.Or(model, name), func(reach string) tea.Cmd {
			return p.keep(func() (string, error) { return p.setModel(name, model, confirm, reach, false) })
		})
	}
	cmd, _ := p.kit.Choose(p.hub, providerconfig.PickModel, ask)
	return cmd
}

// Opens the effort picker for how hard the session's model thinks, listing the efforts that model has with the effort in force marked.
// While the session has its own effort, the empty key clears it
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

// Picks what enter does in the session while the agent works, from the options its setting offers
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

// Picks how fast the session's model is asked to answer, from the choices in provider.SpeedChoices
func (p *agentPage) chooseSpeed() tea.Cmd {
	var choices []tui.Choice
	for _, option := range provider.SpeedChoices() {
		choices = append(choices, tui.Choice{ID: option.Value, Title: option.Title, Detail: option.About})
	}
	return pickOwn(p.kit, p.hub, "Speed", []string{"Whether the model is asked to answer faster, at a higher price."}, choices,
		p.held.GetSpeed(), p.held.GetOwnSpeed(), func(speed string) tea.Cmd {
			return p.keep(func() (string, error) { return p.setSpeed(speed, speed == "") })
		})
}

// Choice ID that turns the mixture off. A mixture name is a table entry name, which can't contain a dot, so no mixture has this ID
const noMixture = ".off"

// Picks the mixture for the session's replies from the choices the Mixture setting offers. Off sends the session's replies through no
// mixture, and it is a choice while the profile sets a default mixture to turn off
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

// Picks the account for the session's provider from its accounts. While the session is pinned to an account, the empty key clears the pin
// and the provider chooses again
func (p *agentPage) chooseAccount() tea.Cmd {
	h := p.held
	ask := tui.Ask{Title: "Account", Intro: []string{"This session's " + safeLine(h.GetProviderTitle()) + " account."}, Profile: p.profile,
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

// Opens the prompt page: your instructions and coding rules, your personalities, the rest of its settings, and the advanced settings few
// people change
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
						"Custom personalities that you can pick by name.", func() tea.Cmd { return p.personalities("") }))
				}
			}
			cells, open, ok := p.options.OwnAdvanced(agentconfig.PromptKey, agentconfig.Personality)
			return append(rows, advancedRow(cells, open, ok, "Advanced settings.")...)
		},
	})
	p.options.Watch(list)
	return p.hub.Push(list)
}

// Opens the tool loop guards page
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
