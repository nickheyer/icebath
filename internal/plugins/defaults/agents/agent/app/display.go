package app

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/app"
	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/promptcache"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/display"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/toggle"
	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// displaying is how this terminal's windows show their transcripts and their facts by the Session display settings, and the detail level
// that /detail --session gave a single window.
type displaying struct {
	timestamps bool
	density    string
	detail     string
	progress   string
	// Where the status line sits, and the facts it says
	at     string
	fields []string
	// ticks counts the changes to the Status line settings and identifies the session clock that is still wanted. clocking is that count plus
	// one while its clock runs, and 0 while no clock runs. Each window keeps the time it showed last
	ticks, clocking int
	// battery reports whether the status line shows the battery. power is this computer's battery as last read off the UI loop, powered
	// reports whether the computer has a battery, and polls counts the readings started, so only the latest reading is applied
	battery bool
	power   proc.Battery
	powered bool
	polls   int
	// How every part folds and each on its own, whether reasoning shows whole, and the strftime format of the times
	folds    string
	sections map[string]string
	full     bool
	format   string
	// titled reports whether the terminal title and tab follow the front session. stated reports whether icebath tells the terminal when that
	// session works or waits on the user
	titled, stated bool
}

// displayLook has the display settings that change how every transcript part is drawn, besides the width and the look: the times beside
// messages and their format, the room between parts, the tool lines and whether reasoning shows in full
type displayLook struct {
	timestamps, full          bool
	density, progress, format string
}

// fold returns how a transcript part starts in the window: the fold set for that part, otherwise the fold set for every part, otherwise the
// fold that the detail level gives, from the window's own level when set and the terminal level otherwise
func (c *chat) fold(part string) string {
	if set := c.desk.display.sections[part]; set != "" {
		return set
	}
	if folds := c.desk.display.folds; folds != "" && folds != display.FoldDetail {
		return folds
	}
	level := c.desk.display.detail
	if c.ownDetail != "" {
		level = c.ownDetail
	}
	preset, ok := display.Preset(level)
	switch {
	case !ok:
		return display.FoldFolded
	case preset.Progress == display.ProgressOff:
		return display.FoldHidden
	case preset.Open:
		return display.FoldOpen
	}
	return display.FoldFolded
}

// refolded folds the calls and subagents in the window the way their parts start, and draws them again
func (c *chat) refolded() {
	c.expanded = c.fold(agentconfig.PartTools) == display.FoldOpen
	c.refold(":call", ":result", "spawn")
}

// reasoned adds the rows of reasoning open in the transcript, laid out from the block's mark column: its first rows and a fold for the
// rest right under them unless Whole reasoning is on, and all of them once that fold opens.
func (d *drawer) reasoned(id string, lines []string) {
	c := d.c
	if c.desk.display.full || len(lines) <= preview {
		d.lay(lines)
		return
	}
	more := id + ":more"
	if c.open(more, false) {
		d.lay(lines)
		d.foldText("Show less", more, true)
		return
	}
	d.lay(lines[:preview])
	d.foldText(strconv.Itoa(len(lines)-preview)+" more lines", more, false)
}

// batteryEvery is the interval between battery reads while the status line shows the battery, the same interval that alpha uses
const batteryEvery = 30 * time.Second

// displayed returns how the window draws its transcript parts under the Session display settings and the window's own detail level
func (c *chat) displayed() displayLook {
	return displayLook{timestamps: c.desk.display.timestamps, density: c.desk.display.density, progress: c.toolLines(),
		full: c.desk.display.full, format: c.desk.display.format}
}

// toolLines returns which tool calls get a line in the window: none while the tool calls are hidden, otherwise the tool lines that the
// detail level sets when the level is a preset, otherwise the Tool lines setting. The window's own detail level wins over the terminal level
func (c *chat) toolLines() string {
	if c.fold(agentconfig.PartTools) == display.FoldHidden {
		return display.ProgressOff
	}
	level := c.desk.display.detail
	if c.ownDetail != "" {
		level = c.ownDetail
	}
	if preset, ok := display.Preset(level); ok {
		return preset.Progress
	}
	return cmp.Or(c.desk.display.progress, display.ProgressAll)
}

// verbose reports whether every call and result in the window shows open, with its input and output
func (c *chat) verbose() bool { return c.toolLines() == display.ProgressVerbose }

// Whether a call gets a line: none with the tool lines off, one only where the tool changes from the call before it with them at new
func (d *drawer) shows(e *entry, k int) bool {
	switch d.c.toolLines() {
	case display.ProgressOff:
		return false
	case display.ProgressNew:
		calls := e.message.GetToolCalls()
		return k == 0 || calls[k-1].GetName() != calls[k].GetName()
	}
	return true
}

// roomy reports whether space.Gap rows go between the blocks inside a part, which only the comfortable density puts there.
func (d *drawer) roomy() bool {
	return cmp.Or(d.c.desk.display.density, display.DensityComfortable) == display.DensityComfortable
}

// spaced reports whether space.Gap rows go between the parts of the transcript, which every density but the dense one puts there.
func (c *chat) spaced() bool { return c.desk.display.density != display.DensityDense }

// stamp puts the message's send time on its own row at space.Lead right over the part's first row while the timestamps show, so the
// message's rows keep their columns. The time labels the message, so it sits directly over the message.
func (d *drawer) stamp(i int) {
	message := d.c.log.entries[i].message
	role := message.GetRole()
	if !d.c.desk.display.timestamps || message.GetTime() == nil || len(d.rows) == 0 ||
		role != sessionsv1.Role_ROLE_USER && role != sessionsv1.Role_ROLE_ASSISTANT {
		return
	}
	format := cmp.Or(d.c.desk.display.format, "%H:%M")
	at := atLead("", strs.Strftime(message.GetTime().AsTime().Local(), format), d.span(), d.dim)
	for k := range d.rows {
		if d.rows[k].text != "" {
			stamped := make([]row, 0, len(d.rows)+len(at))
			stamped = append(stamped, d.rows[:k]...)
			for _, text := range at {
				stamped = append(stamped, row{text: text})
			}
			d.rows = append(stamped, d.rows[k:]...)
			return
		}
	}
}

// detailed applies a detail level, the terminal level or the window's own level, to how the window folds reasoning and calls. A custom level
// changes nothing
func (c *chat) detailed(level string) {
	preset, ok := display.Preset(level)
	if !ok {
		return
	}
	c.thinking = preset.Reasoning
	c.refold(":thinking")
	c.refolded()
}

// adopt gives a new window the terminal detail level and the folds for its parts
func (d *desk) adopt(c *chat) {
	if preset, ok := display.Preset(d.display.detail); ok {
		c.thinking = preset.Reasoning
	}
	c.expanded = c.fold(agentconfig.PartTools) == display.FoldOpen
}

// displayFollows returns the handlers for the Session display settings. Each handler records the new value and redraws what the change
// affects. A new detail level refolds every window without its own level, and the battery is read periodically while the status line shows it
func (d *desk) displayFollows() map[string]func(*tui.Kit, string) tea.Cmd {
	word := func(value string) string {
		var text string
		yaml.Unmarshal([]byte(value), &text)
		return strings.TrimSpace(text)
	}
	return map[string]func(*tui.Kit, string) tea.Cmd{
		agentconfig.Timestamps: func(_ *tui.Kit, value string) tea.Cmd { d.display.timestamps = app.On(value); return nil },
		agentconfig.Density: func(_ *tui.Kit, value string) tea.Cmd {
			d.display.density = cmp.Or(word(value), display.DensityComfortable)
			return nil
		},
		agentconfig.ToolProgress: func(_ *tui.Kit, value string) tea.Cmd {
			d.display.progress = cmp.Or(word(value), display.ProgressAll)
			return nil
		},
		agentconfig.Detail: func(_ *tui.Kit, value string) tea.Cmd {
			d.display.detail = cmp.Or(word(value), display.DetailNormal)
			for _, c := range d.chats {
				if c.ownDetail == "" {
					c.detailed(d.display.detail)
				}
			}
			return nil
		},
		agentconfig.StatusBar: func(kit *tui.Kit, value string) tea.Cmd {
			d.display.at = cmp.Or(word(value), display.StatusBottom)
			d.display.ticks++
			// The facts move between the bar and the windows, so the bar and every window are drawn again
			d.at(kit).restatus()
			cmds := []tea.Cmd{d.clock(d.display.ticks)}
			for _, c := range d.chats {
				cmds = append(cmds, kit.WM.Touch(c))
			}
			return tea.Batch(cmds...)
		},
		agentconfig.StatusFields: func(kit *tui.Kit, value string) tea.Cmd {
			var fields []string
			yaml.Unmarshal([]byte(value), &fields)
			d.display.fields = fields
			d.display.ticks++
			d.at(kit).restatus()
			return tea.Batch(d.refacted(), d.clock(d.display.ticks))
		},
		agentconfig.Folds: func(_ *tui.Kit, value string) tea.Cmd {
			d.display.folds = word(value)
			for _, c := range d.chats {
				c.refolded()
			}
			return nil
		},
		agentconfig.Sections: func(_ *tui.Kit, value string) tea.Cmd {
			sections := map[string]string{}
			yaml.Unmarshal([]byte(value), &sections)
			d.display.sections = sections
			for _, c := range d.chats {
				c.refolded()
			}
			return nil
		},
		agentconfig.ReasoningFull: func(_ *tui.Kit, value string) tea.Cmd { d.display.full = app.On(value); return nil },
		appconfig.TerminalTitle: func(kit *tui.Kit, value string) tea.Cmd {
			d.display.titled = app.On(value)
			d.at(kit).terminal()
			return nil
		},
		appconfig.TerminalStatus: func(kit *tui.Kit, value string) tea.Cmd {
			d.display.stated = app.On(value)
			d.at(kit).terminal()
			return nil
		},
		agentconfig.TimeFormat: func(_ *tui.Kit, value string) tea.Cmd {
			d.display.format = cmp.Or(word(value), "%H:%M")
			return nil
		},
		agentconfig.Battery: func(kit *tui.Kit, value string) tea.Cmd {
			d.display.battery = app.On(value)
			d.display.polls++
			// A battery turned off leaves the facts at once. One turned on joins them once it is read
			if !d.display.battery {
				return d.at(kit).refacted()
			}
			return d.at(kit).readBattery(d.display.polls)
		},
	}
}

// readBattery reads the battery off the UI loop while the status line shows it, then again every batteryEvery. A reading from an earlier
// switch-on changes nothing
func (d *desk) readBattery(poll int) tea.Cmd {
	if !d.display.battery || poll != d.display.polls {
		return nil
	}
	return tui.Async(func() func() tea.Cmd {
		read, has := proc.ReadBattery()
		return func() tea.Cmd {
			if poll != d.display.polls {
				return nil
			}
			before := d.batteryText()
			d.display.power, d.display.powered = read, has
			next := tui.After(d.kit.Env.Ctx, batteryEvery, func() tea.Cmd { return d.readBattery(poll) })
			if d.batteryText() == before {
				return next
			}
			return tea.Batch(next, d.refacted())
		}
	})
}

// refacted redraws the places that show the facts after a fact changed outside a window message: the bar while Status line puts the facts
// there, and each window's edge, content or panel (factsChanged).
func (d *desk) refacted() tea.Cmd {
	if d.display.at == display.StatusTop {
		d.restatus()
	}
	cmds := make([]tea.Cmd, 0, len(d.chats))
	for _, c := range d.chats {
		cmds = append(cmds, c.factsChanged())
	}
	return tea.Batch(cmds...)
}

// factsChanged redraws a window's facts after one of them changed. While the facts or the open panel show in the window's content, the
// window is drawn again. Otherwise only the frame is drawn again: the window manager paints the top edge from Line and keeps the content.
func (c *chat) factsChanged() tea.Cmd {
	if c.panel != nil || c.factsIn() {
		return c.kit.WM.Touch(c)
	}
	if facts, _ := c.ownFacts(); len(facts) > 0 {
		c.kit.WM.Redraw()
	}
	return nil
}

// batteryText returns the battery text for the status line: alpha's mark for a plugged-in or unplugged computer, the charge, and the
// category for a low charge, which the bar dial also shows in its colour. It returns an empty string when the battery is off or missing
func (d *desk) batteryText() string {
	if !d.display.battery || !d.display.powered {
		return ""
	}
	b := d.display.power
	mark := "🔋"
	if b.Plugged {
		mark = "⚡"
	}
	if b.Percent < 0 {
		return mark
	}
	text := mark + " " + strconv.Itoa(b.Percent) + "%"
	if category := b.Category(); category == proc.BatteryBad || category == proc.BatteryCritical {
		text += " " + map[string]string{proc.BatteryBad: "low", proc.BatteryCritical: "critical"}[category]
	}
	return text
}

// batteryStyle returns the battery dial colour for alpha's battery category: good as good, warn as hot, bad and critical as bad, and an
// unknown charge as dim
func (d *desk) batteryStyle() wm.SegmentStyle {
	switch d.display.power.Category() {
	case proc.BatteryGood:
		return wm.Good
	case proc.BatteryWarn:
		return wm.Hot
	case proc.BatteryBad, proc.BatteryCritical:
		return wm.Bad
	}
	return wm.Dim
}

// The battery in a sentence, as /battery status says it: its charge, whether the computer runs on it, charges or is plugged in, how long
// it lasts and whether the system saves power
func batteryWords(b proc.Battery, has bool) string {
	if !has {
		return "This computer has no battery icebath can read."
	}
	charge := ""
	if b.Percent >= 0 {
		charge = " at " + strconv.Itoa(b.Percent) + "%"
	}
	var said string
	switch {
	case b.Draining && b.Left > 0:
		said = "The computer runs on its battery" + charge + ", " + strs.Rounded(b.Left) + " left."
	case b.Draining:
		said = "The computer runs on its battery" + charge + "."
	case b.Charging:
		said = "The computer is plugged in and charging" + charge + "."
	case b.Plugged:
		said = "The computer is plugged in" + charge + "."
	case charge != "":
		said = "The battery is" + charge + "."
	default:
		said = "The system does not tell the battery's charge."
	}
	if b.Saver {
		said += " The system saves power."
	}
	return said
}

// maskedTitle returns the session title as the terminal and its notifications show it: the values the session's profile holds and any
// text that looks like a secret masked whatever the profile says. The terminal's current profile stands in for the session's before the
// session exists, and the values of every profile are masked where neither is known
func (c *chat) maskedTitle() string {
	return redact.Text(cmp.Or(c.on(), c.desk.here), c.Title(), redact.Mode{Force: true})
}

// terminalTitle returns the terminal tab title while the session is the front session: ⚠ while it waits on the user, ⏳ while it works and
// ◇ otherwise, then the masked session title cut to forty columns, the model, and the project name only
func (c *chat) terminalTitle() string {
	mark := "◇"
	switch {
	case len(c.log.approvals) > 0 || c.log.questions != nil:
		mark = "⚠"
	case c.log.busy:
		mark = "⏳"
	}
	// The model and the project come with the session's state, so they go through safeLine like the title (nameWith)
	state := c.log.state
	return tty.Title(mark, c.maskedTitle(), safeLine(state.GetModel()), safeLine(state.GetProject()))
}

// terminal sets the terminal tab title from the front session and reports the session activity to the terminal, following the Terminal
// title and Terminal status settings. It runs each time the front session, its title or its activity changes, and when those settings change
func (d *desk) terminal() {
	if d.kit == nil {
		return
	}
	title := ""
	if d.display.titled {
		title = "icebath"
		if d.front != nil {
			title = d.front.terminalTitle()
		}
	}
	d.kit.WM.SetWindowTitle(title)
	d.restate()
}

// restate reports the front session activity to the terminal through the Program Status Protocol while Terminal status is on: blocked on
// the user for an approval or for answers, working while it replies, and idle otherwise. While there is no front session or the setting is
// off, it clears the earlier status
func (d *desk) restate() {
	c := d.front
	if !d.display.stated || c == nil {
		d.kit.WM.SetStatus(nil)
		return
	}
	status := tea.ProgramStatus{State: tea.ProgramStateIdle, App: "icebath", Title: c.maskedTitle()}
	switch {
	case len(c.log.approvals) > 0:
		status.State, status.Kind = tea.ProgramStateBlocked, tea.ProgramStatusKindPermission
	case c.log.questions != nil:
		status.State, status.Kind = tea.ProgramStateBlocked, tea.ProgramStatusKindQuestion
	case c.log.busy:
		status.State = tea.ProgramStateWorking
	}
	d.kit.WM.SetStatus(&status)
}

// fact is one status line fact: the field name that Status facts uses for it, its words, and its dial colour on the bar. A zero style means
// dim. about has the words the facts panel adds after the fact, empty for none
type fact struct {
	field, text string
	style       wm.SegmentStyle
	about       string
}

// says reports whether Status facts names any of the facts.
func (d *desk) says(fields ...string) bool {
	for _, field := range fields {
		if slices.Contains(d.display.fields, field) {
			return true
		}
	}
	return false
}

// facts returns the session facts that Status facts lists, most important first: the profile, the model with its provider, the account
// where the provider has more than one account, the context used, the cost, the conversation time, the effort, the speed, the mixture,
// skipped approvals, the project, the summaries, the cache hit share with the prompt cache's state, the latency and writing speed for the
// last finished reply, the background tasks, the stashed messages and the battery. It builds them again only after one of their inputs
// changed
func (c *chat) facts() []fact {
	d := c.desk
	now := time.Now()
	key := factsKey{state: c.log.state, busy: c.log.busy, aside: len(c.composer.PutAside()), stashing: c.composer.Stashing(),
		battery: d.batteryText(), clock: c.timeText(now), ticks: d.display.ticks, accounts: c.accounts, profile: c.on(),
		look: c.kit.Env.Theme.ID(), fast: c.fastNow(), cache: cacheWords(c.log.state.GetPromptCache(), now)}
	if c.factsSaid.ok && c.factsSaid.key == key {
		return c.factsSaid.facts
	}
	state := c.log.state
	var out []fact
	// A fact can quote the model, the provider, the account, the mixture or the project from the session's state, so every fact goes
	// through safeLine, and so do the words the facts panel adds after it
	explained := func(field, text, about string, style wm.SegmentStyle) {
		if text = safeLine(text); text != "" && d.says(field) {
			out = append(out, fact{field: field, text: text, style: style, about: safeLine(about)})
		}
	}
	styled := func(field, text string, style wm.SegmentStyle) { explained(field, text, "", style) }
	add := func(field, text string) { styled(field, text, wm.Dim) }
	if key.profile != "" && key.profile != d.here {
		add(agentconfig.FieldProfile, "@"+key.profile)
	}
	// The model and its provider, then what runs it in its place (a fallback, a mixture, voice), " for this reply" while a pick for one reply
	// runs, and the model a pick for the next reply waits with
	model := strings.Join(slices.DeleteFunc([]string{servedModel(state), cmp.Or(state.GetProviderTitle(), state.GetProvider()),
		state.GetRouteFrom()}, func(part string) bool { return part == "" }), " · ")
	if model != "" && state.GetModelFrom() == "once" {
		model += " for this reply"
	}
	if next := state.GetModelOnce(); next != "" {
		model = strings.TrimPrefix(model+" · next reply "+next, " · ")
	}
	styled(agentconfig.FieldModel, model, wm.Cool)
	if account := state.GetAccount(); account != "" && key.accounts > 1 {
		if len(account) > 8 && strings.EqualFold(account[:8], "account ") {
			styled(agentconfig.FieldAccount, account, wm.Cool)
		} else {
			styled(agentconfig.FieldAccount, "account "+account, wm.Cool)
		}
	}
	// The context shows as a share and in tokens, or only one of the two when Status facts lists only that field (alpha's context,
	// context_pct and context_detail)
	share := d.says(agentconfig.FieldContext, agentconfig.FieldContextShare)
	tokens := d.says(agentconfig.FieldContext, agentconfig.FieldContextTokens)
	if text, style := contextDial(state, share, tokens); text != "" {
		out = append(out, fact{field: agentconfig.FieldContext, text: safeLine(text), style: style, about: safeLine(contextAbout(state))})
	}
	if cost := state.GetCost(); cost > 0 {
		add(agentconfig.FieldCost, money(cost))
	}
	add(agentconfig.FieldDuration, key.clock)
	// The effort, and that it is the model's own where Reasoning by model gives it
	forModel := ""
	if state.GetEffortFrom() == "model" {
		forModel = " for this model"
	}
	switch effort := state.GetReasoningEffort(); effort {
	case "":
	case "none":
		add(agentconfig.FieldEffort, "effort: "+strings.ToLower(effortTitle(effort))+forModel)
	default:
		add(agentconfig.FieldEffort, strings.ToLower(effortTitle(effort))+forModel)
	}
	// The speed its requests ask for: fast or ultrafast with each, automatic speed fast while its window is open, first reply speed the same
	switch speed := state.GetSpeed(); {
	case speed == provider.SpeedAuto && key.fast:
		add(agentconfig.FieldSpeed, "auto fast")
	case speed == provider.SpeedAuto:
		add(agentconfig.FieldSpeed, "auto speed")
	case speed == provider.SpeedCold && key.fast:
		add(agentconfig.FieldSpeed, "fast first reply")
	case speed == provider.SpeedFast || speed == provider.SpeedUltrafast:
		add(agentconfig.FieldSpeed, speed)
	}
	if mixture := state.GetMixture(); mixture != "" {
		add(agentconfig.FieldMixture, "mixture "+mixture)
	}
	if state.GetYolo() {
		styled(agentconfig.FieldApprovals, "auto-approve", wm.Bad)
	}
	if project := state.GetProject(); project != "" {
		add(agentconfig.FieldProject, "project "+project)
	}
	if n := state.GetCompressions(); n > 0 {
		style := wm.Dim
		switch {
		case n >= 10:
			style = wm.Bad
		case n >= 5:
			style = wm.Hot
		}
		styled(agentconfig.FieldCompressions, "summarized "+times(int(n)), style)
	}
	// The prompt cache's state follows the cache hit in the hit's colour, and stands alone in its own colour before the first hit: live and
	// the time left in good, cold in hot
	cache := state.GetPromptCache()
	switch hit := state.GetCacheHit(); {
	case hit > 0:
		style := wm.Dim
		switch {
		case hit >= 70:
			style = wm.Good
		case hit >= 40:
			style = wm.Hot
		}
		text := strconv.Itoa(int(hit)) + "% cache"
		if key.cache != "" {
			text += " · " + key.cache
		}
		explained(agentconfig.FieldCacheHit, text, cacheAbout(cache, key.cache != ""), style)
	case key.cache != "":
		style := wm.Good
		if key.cache == promptcache.Gone.String() {
			style = wm.Hot
		}
		explained(agentconfig.FieldCacheHit, "cache "+key.cache, cacheAbout(cache, true), style)
	}
	// The last finished reply sets the pace, which stays through the next reply
	if c.log.latency > 0 {
		add(agentconfig.FieldLatency, strconv.FormatFloat(c.log.latency, 'f', 1, 64)+"s/call")
	}
	if c.log.rate > 0 {
		add(agentconfig.FieldRate, strs.Thousands(int64(c.log.rate+0.5))+" tok/s")
	}
	if n := int(state.GetBackground()); n > 0 {
		add(agentconfig.FieldBackground, strs.Count(n, "background task"))
	}
	if key.aside > 0 {
		aside := strconv.Itoa(key.aside) + " stashed"
		if key.stashing {
			aside += " ▲"
		}
		add(agentconfig.FieldStash, aside)
	}
	styled(agentconfig.FieldBattery, key.battery, d.batteryStyle())
	c.factsSaid = saidFacts{ok: true, key: key, facts: out}
	return out
}

// factsKey has the inputs for the window facts: the state, whether a reply runs, the stashed messages, the battery, the conversation clock,
// the status line settings, the provider account count, the profile, the look, whether a fast window is open and the prompt cache's state
// with its time left as worked out when the facts were asked for
type factsKey struct {
	state          *agentv1.State
	busy, stashing bool
	aside          int
	battery, clock string
	ticks          int
	accounts       int32
	profile        string
	look           theme.ID
	fast           bool
	cache          string
}

// cacheWords returns the prompt cache's state beside the cache hit at now: live and the time left until it goes cold, in whole minutes and
// <1m in the last minute, cold once it went cold, and nothing while its state is not known. The time is worked out from the state's own
// moment each time the facts are drawn
func cacheWords(cache *agentv1.PromptCache, now time.Time) string {
	cold := promptcache.Gone.String()
	switch cache.GetState() {
	case promptcache.Live.String():
		until, known := knownTime(cache.GetWarmUntil())
		switch {
		case !known:
			return ""
		case now.Before(until):
			return promptcache.Live.String() + " " + promptcache.TimeLeft(until, now)
		}
		return cold
	case cold:
		return cold
	}
	return ""
}

// cacheAbout returns what the facts panel says after the prompt cache's state while that state is known: how long the provider keeps the
// cache and whether it moves to 1h, how sure that is, until when the cache is warm for certain, when a request last read or wrote it, what
// icebath learned of how the route caches, and whether keep-alives stopped
func cacheAbout(cache *agentv1.PromptCache, known bool) string {
	if !known {
		return ""
	}
	var parts []string
	if tier := strings.TrimSpace(cache.GetTier()); tier != "" {
		kept := "kept " + tier
		switch promptcache.Confidence(cache.GetConfidence()) {
		case promptcache.Proven:
			kept += " as the provider's reply said"
		case promptcache.Declared:
			kept += " as the request asked"
		case promptcache.Assumed:
			kept += " by estimate"
		}
		if cache.GetTierPending() {
			kept += ", then 1h after the first pause over 5 minutes"
		}
		parts = append(parts, kept)
	}
	if until, set := knownTime(cache.GetGuaranteedUntil()); set {
		parts = append(parts, "warm for certain until "+clockAt(until, time.Now()))
	}
	if at, set := knownTime(cache.GetRefreshedAt()); set {
		parts = append(parts, "last used at "+clockAt(at, time.Now()))
	}
	switch learned := cache.GetLearned(); learned {
	case "":
	case promptcache.RuleNoCache:
		parts = append(parts, "this route never reads its cache back")
	case promptcache.RuleWriteOnHit:
		parts = append(parts, "this route writes the whole prompt again on every hit")
	case promptcache.RuleShortLived:
		parts = append(parts, "this route keeps its cache too briefly to keep it warm")
	default:
		parts = append(parts, "learned of this route: "+learned)
	}
	if cache.GetWarmingOff() {
		parts = append(parts, "keep-alives stopped after they missed the cache")
	}
	return strings.Join(parts, " · ")
}

// servedModel returns the session's model as its facts name it: the model the last call asked for and the model that served it where the
// provider named another, such as a deployment behind a routing proxy or the fallback in place of the main model, otherwise the session's
// model
func servedModel(state *agentv1.State) string {
	model := state.GetModel()
	asked, served := cmp.Or(state.GetRequestedModel(), model), cmp.Or(state.GetServedModel(), model)
	if asked == "" || served == "" || asked == served {
		return model
	}
	return asked + " → " + served
}

// Where the size of the session's context comes from, as State.context_source names it: the provider's count of the newest request, that
// count with the messages since counted here, or a count made here alone
const (
	sizedByProvider     = "provider_usage"
	sizedByProviderPlus = "provider_usage_plus_estimate"
	sizedHere           = "local_estimate"
)

// contextAbout returns what the facts panel says after the context dial: who counted the size the dial shows, and how the window behind it
// is known, pinned by a setting or assumed because the model publishes none
func contextAbout(state *agentv1.State) string {
	var parts []string
	estimated := state.GetContextEstimated()
	switch state.GetContextSource() {
	case sizedByProvider:
		parts = append(parts, "counted by the provider")
	case sizedByProviderPlus:
		if estimated {
			parts = append(parts, "counted by the provider with the newer messages estimated")
		} else {
			parts = append(parts, "counted by the provider with the newer messages counted by icebath")
		}
	case sizedHere:
		if estimated {
			parts = append(parts, "estimated by icebath")
		} else {
			parts = append(parts, "counted by icebath with the model's tokenizer")
		}
	}
	switch state.GetContextMarker() {
	case models.MarkerPinned:
		parts = append(parts, "window set in your settings")
	case models.MarkerFallback:
		parts = append(parts, "window assumed because the model does not publish one")
	}
	return strings.Join(parts, " · ")
}

// saidFacts caches the window facts from the last build, and the same facts in the top edge colours
type saidFacts struct {
	ok    bool
	key   factsKey
	facts []fact
	line  []string
}

// fastNow reports whether the session speed has an open fast window
func (c *chat) fastNow() bool {
	until := c.log.state.GetFastUntil()
	return until != nil && until.AsTime().After(time.Now())
}

// lineFacts returns the window facts painted in the top edge colours
func (c *chat) lineFacts() []string {
	facts := c.facts()
	if c.factsSaid.line != nil || len(facts) == 0 {
		return c.factsSaid.line
	}
	t := c.kit.Env.Theme
	line := make([]string, len(facts))
	for i, f := range facts {
		line[i] = paint(f, t)
	}
	c.factsSaid.line = line
	return line
}

// A fact in the colour its dial has on the bar
func paint(f fact, t theme.Theme) string {
	switch f.style {
	case wm.Cool:
		return render.Cool(f.text, t)
	case wm.Hot, wm.Warm:
		return render.Warm(f.text, t)
	case wm.Bad:
		return render.Bad(f.text, t)
	case wm.Good:
		return render.Good(f.text, t)
	}
	return render.Dim(f.text, t)
}

// timeText returns the session's time for its facts: the running time since its conversation started, and empty while the start is
// unknown. The time keeps every part it reached (render.Clock), so a session that runs for hours shows its time to the second, just like
// in its first minute (I2).
func (c *chat) timeText(now time.Time) string {
	started, known := knownTime(c.log.state.GetStarted())
	if !known {
		return ""
	}
	return render.Clock(now.Sub(started))
}

// clock redraws, each second, every place where the shown session time changed: the window's frame while the time shows on its
// top edge, its content while its facts or its facts panel show there, and the bar while it shows the focused window's time. A frame
// drawn again for its edge redraws nothing in the window's content, so a ticking clock redraws only the cells that show the time. A clock
// for an earlier setting stops on its own, and no clock runs while the facts are off with no panel open or while Status facts leaves the
// time out. The clock never stops while the settings stay the same, however long a session runs or sits idle, and one clock runs at a
// time.
func (d *desk) clock(tick int) tea.Cmd {
	if tick != d.display.ticks || d.display.clocking == tick+1 || !d.timed() {
		return nil
	}
	d.display.clocking = tick + 1
	return d.ticked(tick)
}

// timed reports whether a session's time shows anywhere: Status facts includes the time, and the facts show on the windows or on the bar,
// or a facts panel is open.
func (d *desk) timed() bool {
	if !d.says(agentconfig.FieldDuration) {
		return false
	}
	if cmp.Or(d.display.at, display.StatusBottom) != display.StatusOff {
		return true
	}
	return slices.ContainsFunc(d.chats, func(c *chat) bool { return c.panel != nil })
}

// ticked is the clock's next second (clock).
func (d *desk) ticked(tick int) tea.Cmd {
	return tui.After(d.kit.Env.Ctx, time.Second, func() tea.Cmd {
		if tick != d.display.ticks || !d.timed() {
			if d.display.clocking == tick+1 {
				d.display.clocking = 0
			}
			return nil
		}
		cmds := []tea.Cmd{d.ticked(tick)}
		// Skip clock redraws while an overlay covers or focuses the screen so modal typing and cursor
		// blink are never disrupted; c.timedText stays unchanged so the first tick after closing updates immediately.
		if d.kit != nil && d.kit.WM.Overlay() != nil {
			return tea.Batch(cmds...)
		}
		now := time.Now()
		var active *wm.Workspace
		if d.kit != nil {
			active = d.kit.WM.Active()
		}
		for _, c := range d.chats {
			if active != nil && c != d.front {
				if _, ws := d.kit.WM.Find(c.Key()); ws != active {
					continue
				}
			}
			text := c.timeText(now)
			if text == c.timedText {
				continue
			}
			c.timedText = text
			if d.display.at == display.StatusTop && c == d.front {
				d.restatus()
			}
			if c.panel != nil || c.factsIn() || d.display.at != display.StatusTop {
				cmds = append(cmds, c.factsChanged())
			}
		}
		return tea.Batch(cmds...)
	})
}

// Bottom edge of a window that may not write its session: who runs the session and the button that clones it. Any other window keeps its
// buttons there
func (c *chat) Footer(int) wm.FooterLine {
	if !c.readOnly() {
		return wm.FooterLine{}
	}
	t := c.kit.Env.Theme
	button := "Clone"
	if key := c.kit.Env.Keys.Display("session.clone"); key != "" {
		button += " " + key
	}
	return wm.FooterLine{Left: render.Warm(c.runBy(), t), Right: render.Cool(button, t),
		Spans: []wm.FooterSpan{{X0: 0, X1: ansi.StringWidth(button), Right: true, Action: "session.clone"}}}
}

// Line returns the window's top edge line beside its title: the session activity, which always shows where it fits, then every fact that
// the window shows itself (ownFacts). The window manager puts the facts on the edge only when they all fit there in full beside the title and
// the activity, and otherwise the window shows them in its content (FactsInside), so at every width every fact shows in full.
func (c *chat) Line() wm.Line {
	_, painted := c.ownFacts()
	return wm.Line{Doing: c.doing(), Facts: painted, Action: "session.facts"}
}

// ownFacts returns the facts that the window shows itself, on its top edge or in its content, and the same facts in the edge's colours.
// It follows the Status line setting. While the facts sit on the windows, it returns every fact. While they sit on the bar, the focused
// window shows the facts that the bar leaves out for want of room, so a fact never leaves the screen when the bar is full. While the
// facts are off, it returns none, and the facts panel shows them.
func (c *chat) ownFacts() ([]fact, []string) {
	switch cmp.Or(c.desk.display.at, display.StatusBottom) {
	case display.StatusBottom:
		return c.facts(), c.lineFacts()
	case display.StatusTop:
		if c.desk.front != c {
			return nil, nil
		}
		all, line := c.facts(), c.lineFacts()
		var facts []fact
		var painted []string
		for i, f := range all {
			if c.kit.WM.BarHides(factKey(f.field)) {
				facts, painted = append(facts, f), append(painted, line[i])
			}
		}
		return facts, painted
	}
	return nil, nil
}

// factKey returns the key for a fact's dial on the bar. The bar reports with it whether it left the dial out (wm.Model.BarHides).
func factKey(field string) string { return "fact:" + field }

// factsInside records where a window's facts sit, from the window manager's last call (FactsInside), and their last layout in the
// window's content.
type factsInside struct {
	// rows has, for each content width, the most rows that the facts have needed in the content, and ticks counts the Status line
	// settings in force then: a change to those settings starts the reservations over. width is the last width the window manager gave.
	// at and shown are the window rows that the facts took in the last drawing, and at is -1 while the facts showed on the edge.
	rows      map[int]int
	ticks     int
	width     int
	at, shown int
	// drawn has the last laid out fact rows and the inputs for that layout.
	drawn struct {
		ok    bool
		width int
		look  theme.ID
		said  string
		lines []string
	}
}

// FactsInside tells the window manager where the window's facts sit, before it draws the window's content w columns wide. The rule: the
// facts sit on the top edge while they all fit there whole beside the title and the session's activity (fit), and otherwise in the
// window's content, above the prompt, wrapped over as many rows as they need. Once the facts needed the content at a width, they stay
// there at that width, on the most rows that they have needed at that width. So the transcript never moves when a fact grows, appears or
// leaves, or when the activity changes. Only new Status line settings lay them out again. It reports whether the content
// changed.
func (c *chat) FactsInside(w int, fit bool) (inside, changed bool) {
	k := &c.inside
	was := c.factsIn()
	if k.rows == nil || k.ticks != c.desk.display.ticks {
		k.rows, k.ticks = map[int]int{}, c.desk.display.ticks
	}
	k.width = w
	facts, _ := c.ownFacts()
	if fit || len(facts) == 0 {
		delete(k.rows, w)
	} else {
		k.rows[w] = max(len(c.factLines(w)), 1)
	}
	inside = k.rows[w] > 0
	return inside, inside != was
}

// factsIn reports whether the window's facts sit in its content at the width it was last told.
func (c *chat) factsIn() bool { return c.inside.rows[c.inside.width] > 0 }

// factsBlock returns the rows the window's facts take in its content w columns wide. It returns nil while the facts sit on the top edge.
func (c *chat) factsBlock(w int) []string {
	k := &c.inside
	if !c.factsIn() {
		return nil
	}
	lines := c.factLines(w)
	k.rows[k.width] = len(lines)
	return lines
}

// factLines returns the window's own facts laid out for its content w columns wide: from space.Lead to the last text column, short of the
// scrollbar's rail. Each fact sits whole after the previous fact where it fits on that row, with " · " between two facts on a row, and a
// fact wider than a row wraps at its words onto its own rows, so no fact is ever cut. Each fact keeps its colour on every row.
func (c *chat) factLines(w int) []string {
	facts, _ := c.ownFacts()
	t := c.kit.Env.Theme
	var said strings.Builder
	for _, f := range facts {
		said.WriteString(f.text)
		said.WriteByte(byte('0' + f.style))
		said.WriteByte(0)
	}
	d := &c.inside.drawn
	if d.ok && d.width == w && d.look == t.ID() && d.said == said.String() {
		return d.lines
	}
	cols := max(lineWidth(w)-space.Lead, 1)
	sep := render.Dim(lineSep, t)
	var lines []string
	row, used := "", 0
	flush := func() {
		if used > 0 {
			lines = append(lines, indent+row)
		}
		row, used = "", 0
	}
	for _, f := range facts {
		fw := ansi.StringWidth(f.text)
		switch {
		case used > 0 && used+ansi.StringWidth(lineSep)+fw <= cols:
			row, used = row+sep+paint(f, t), used+ansi.StringWidth(lineSep)+fw
		case fw <= cols:
			flush()
			row, used = paint(f, t), fw
		default:
			flush()
			parts := strings.Split(render.Wrap(f.text, cols), "\n")
			for _, part := range parts[:len(parts)-1] {
				lines = append(lines, indent+paint(fact{text: part, style: f.style}, t))
			}
			last := parts[len(parts)-1]
			row, used = paint(fact{text: last, style: f.style}, t), ansi.StringWidth(last)
		}
	}
	flush()
	d.ok, d.width, d.look, d.said, d.lines = true, w, t.ID(), said.String(), lines
	return lines
}

// lineSep separates two facts on a row inside the window, the same separator as on the top edge.
const lineSep = " · "

// onFacts reports whether a window row showed the window's facts in its last drawing. A click there opens the facts panel.
func (c *chat) onFacts(y int) bool {
	return c.inside.at >= 0 && c.inside.shown > 0 && y >= c.inside.at && y < c.inside.at+c.inside.shown
}

// doing returns the session activity, the tokens the running reply wrote, the active subagents and the voice status in the top edge colour:
// cool during normal activity, and warm when a subagent cap or pause holds new launches back.
func (c *chat) doing() string {
	flow := ""
	if c.log.busy && c.desk.says(agentconfig.FieldReplyTokens) {
		flow = tokenFlow(c.log.state.GetReplyOutput())
	}
	hud := ""
	if c.desk.says(agentconfig.FieldSubagents) {
		hud = c.hudText()
	}
	voice := ""
	if c.desk.says(agentconfig.FieldVoice) {
		voice = c.desk.voice.status(c)
	}
	parts := slices.DeleteFunc([]string{c.status(), flow, hud, voice}, func(part string) bool { return part == "" })
	text := strings.Join(parts, " · ")
	if text == "" {
		return ""
	}
	t := c.kit.Env.Theme
	if strings.HasPrefix(hud, "at the limit:") || strings.Contains(hud, "held back") {
		return render.Warm(text, t)
	}
	return render.Cool(text, t)
}

// restated redraws the window, and also the bar while the bar shows the front window facts, after a fact changed outside a window message
func (c *chat) restated() tea.Cmd {
	if c.desk.front == c && c.desk.display.at == display.StatusTop {
		c.desk.restatus()
	}
	return c.kit.WM.Touch(c)
}

// fastClosing redraws the window the moment its fast speed window closes, so the speed fact changes then and not at some later redraw
func (c *chat) fastClosing() tea.Cmd {
	until := c.log.state.GetFastUntil()
	if until == nil {
		return nil
	}
	at := until.AsTime()
	wait := time.Until(at)
	if wait <= 0 {
		return nil
	}
	return tui.After(c.kit.Env.Ctx, wait+10*time.Millisecond, func() tea.Cmd {
		// A newer state set another window, which schedules its own
		if !c.log.state.GetFastUntil().AsTime().Equal(at) {
			return nil
		}
		return c.restated()
	})
}

// countAccounts reads how many accounts the session's provider has once its provider changed, which says whether the account is a fact
// worth showing. A read that failed is made again with the next state, and the count read before stays meanwhile, so the account fact
// never leaves for a server that did not answer once (I3).
func (c *chat) countAccounts(provider string) tea.Cmd {
	if provider == "" || provider == c.counted {
		return nil
	}
	c.counted = provider
	id, on, ctx := c.id, c.on(), c.kit.Env.Ctx
	return tui.AsyncTo(c, func() func() tea.Cmd {
		response, err := c.desk.agents.Chat(ctx, &agentv1.ChatRequest{SessionId: id, Profile: on})
		return func() tea.Cmd {
			if err != nil {
				if c.counted == provider {
					c.counted = ""
				}
				return nil
			}
			c.accounts = response.GetAccounts()
			return c.restated()
		}
	})
}

// Asks the server what a window with no session yet would start with, so its facts show from the moment it opens: the profile, the
// provider and model, the effort, the speed, the mixture and the account
func (c *chat) preview() tea.Cmd {
	on, ctx := c.on(), c.kit.Env.Ctx
	return tui.AsyncTo(c, func() func() tea.Cmd {
		response, err := c.desk.agents.Chat(ctx, &agentv1.ChatRequest{Profile: on})
		if err != nil {
			return nil
		}
		return func() tea.Cmd {
			if c.id != "" || c.log.state != nil {
				return nil
			}
			c.log.state = &agentv1.State{Profile: response.GetProfile(), Provider: response.GetProvider(),
				ProviderTitle: response.GetProviderTitle(), Model: response.GetModel(), ModelOnce: response.GetModelOnce(),
				ReasoningEffort: response.GetEffort(), EffortFrom: response.GetEffortFrom(), Speed: response.GetSpeed(),
				Mixture: response.GetMixture(), Account: response.GetAccountTitle(), FastUntil: response.GetFastUntil(), Mine: true}
			c.accounts, c.counted = response.GetAccounts(), response.GetProvider()
			return tea.Batch(c.restated(), c.fastClosing())
		}
	})
}

// toggleFacts opens the session's facts panel on the window, or closes the panel when it is open. The clock runs while the panel is open.
func (c *chat) toggleFacts() tea.Cmd {
	if c.panel != nil {
		panel := c.panel
		c.panel = nil
		return c.kit.WM.DismissCard(panel)
	}
	c.panel = &factsSheet{chat: c}
	// The panel says the session's time even while the facts are off, so the clock runs while it is open
	return tea.Batch(c.kit.WM.Attach(c, c.panel), c.desk.clock(c.desk.display.ticks), c.panel.readFiles())
}

// readFiles asks the server which context files the session's prompt looks for and what became of each, which the panel lists after the
// facts. A window with no session yet lists none, and an answer for a panel closed meanwhile or for another session is dropped
func (f *factsSheet) readFiles() tea.Cmd {
	c := f.chat
	if c.id == "" {
		return nil
	}
	id, on, ctx := c.id, c.on(), c.kit.Env.Ctx
	return tui.AsyncTo(f, func() func() tea.Cmd {
		view, err := c.desk.agents.ContextView(ctx, &agentv1.ContextViewRequest{SessionId: id, Profile: on})
		if err != nil {
			return nil
		}
		return func() tea.Cmd {
			if c.panel != f || c.id != id {
				return nil
			}
			f.files, f.read = view.GetContextFiles(), f.read+1
			return nil
		}
	})
}

// fileRows returns a fact for each context file the session's prompt looks for: its mark and name, then its size and what became of it in
// plain words, in the colour of what became of it
func fileRows(files []*agentv1.ContextFile) []fact {
	if len(files) == 0 {
		return nil
	}
	rows := []fact{{text: "Context files"}}
	for _, file := range files {
		status := prompt.SourceStatus(file.GetStatus())
		style := wm.Dim
		switch status {
		case prompt.SourceTruncated, prompt.SourceFlagged:
			style = wm.Hot
		case prompt.SourceBlocked, prompt.SourceUnreadable, prompt.SourceSkipped:
			style = wm.Bad
		}
		rows = append(rows, fact{text: status.Glyph() + " " + safeLine(file.GetLabel()), style: style,
			about: "~" + strs.Thousands(file.GetTokens()) + " tokens" + lineSep + cmp.Or(status.Note(), "loaded")})
	}
	return rows
}

// factsContext is the keymap context for a session's facts panel.
const factsContext = "agent.facts"

// factsSheet is the panel on the window with the session's activity, every session fact and the context files its prompt looks for. It
// stays open until a second click on the facts or esc closes it.
type factsSheet struct {
	chat *chat
	// made is true once the rows exist, and width, look, doing and facts record their inputs: the width, the look, the session's activity
	// and the facts.
	made  bool
	width int
	look  theme.ID
	doing string
	facts factsKey
	rows  []string
	// files are the context files the session's prompt looks for as the server last listed them, read counts its answers and shown the
	// answers the rows were made with
	files       []*agentv1.ContextFile
	read, shown int
	// scroll scrolls the rows beside the panel's scrollbar while they run past the panel's height
	scroll sheetScroll
}

func (f *factsSheet) Title() string      { return "Session" }
func (f *factsSheet) Key() string        { return f.chat.key + ":facts" }
func (f *factsSheet) Init() tea.Cmd      { return nil }
func (f *factsSheet) Contexts() []string { return []string{factsContext} }
func (f *factsSheet) ClosesItself() bool { return true }

func (f *factsSheet) FitIn(w, h int) (int, int) { return w, min(len(f.lines(w)), h) }

// Grabs reports whether a press on the cell grabs the thumb on the panel's scrollbar, so the drag moves the thumb.
func (f *factsSheet) Grabs(x, y int) bool { return f.scroll.scroll.Grabs(x, y) }

// Hover lights the part of the panel's scrollbar under the pointer and reports whether that changed.
func (f *factsSheet) Hover(x, y int) bool { return f.scroll.hover(x, y) }

// View returns the panel's visible rows beside a scrollbar while they run past the panel's height, so every fact can be reached.
func (f *factsSheet) View(w, h int) string {
	return f.scroll.view(f.lines(w), nil, -1, w, h, f.chat.kit.Env.Theme)
}

// lines returns the panel's rows w columns wide: the session's activity, then every fact Status facts names, wherever the Status line puts
// the facts and while it turns them off, then the context files the session's prompt looks for, each fact complete with the words the panel
// adds after it and wrapped from space.Lead to the panel's last text column.
func (f *factsSheet) lines(w int) []string {
	c := f.chat
	doing := c.doing()
	facts := c.facts()
	key := c.factsSaid.key
	if len(facts) == 0 {
		key = factsKey{}
	}
	t := c.kit.Env.Theme
	if f.made && f.width == w && f.look == t.ID() && f.doing == doing && f.facts == key && f.shown == f.read {
		return f.rows
	}
	// Each fact is wrapped as plain words and every row painted in its colour, so a fact that wraps keeps its colour on every row
	listed := fileRows(f.files)
	shown := make([]fact, 0, len(facts)+len(listed)+1)
	if doing != "" {
		shown = append(shown, fact{text: ansi.Strip(doing), style: wm.Warm})
	}
	shown = append(append(shown, facts...), listed...)
	rows := []string{}
	for _, said := range shown {
		text := said.text
		if said.about != "" {
			text += lineSep + said.about
		}
		rows = append(rows, atLead("", text, lineWidth(w), func(part string) string { return paint(fact{text: part, style: said.style}, t) })...)
	}
	f.made, f.width, f.look, f.doing, f.facts, f.rows, f.shown = true, w, t.ID(), doing, key, rows, f.read
	return rows
}

func (f *factsSheet) Hints() []wm.Hint {
	return []wm.Hint{{Action: "palette.close", Label: "close"}}
}

func (f *factsSheet) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	switch msg := msg.(type) {
	case wm.ClosedMsg:
		if f.chat.panel == f {
			f.chat.panel = nil
		}
	case wm.ActionMsg:
		if msg.ID == "palette.close" || msg.ID == "palette.pick" {
			return f, f.chat.toggleFacts()
		}
		f.scroll.act(msg.ID)
	default:
		f.scroll.mouse(msg)
	}
	return f, nil
}

// statusDials puts the focused session's facts on the bar as dials while Status line puts the facts there, the least important first so
// the bar drops it first. Each dial has its fact's key, so the focused window shows every fact that the bar leaves out for want of room
// (ownFacts), and a click on a dial opens the facts panel. The dials are made with the bar's status, once for each change.
func (d *desk) statusDials(status *wm.Status) {
	if d.display.at != display.StatusTop || d.front == nil {
		return
	}
	facts := d.front.facts()
	for i := len(facts) - 1; i >= 0; i-- {
		// The bar already shows the window profile, so the session profile shows only when it differs from the window profile
		if facts[i].field == agentconfig.FieldProfile && facts[i].text == "@"+d.here {
			continue
		}
		status.Dials = append(status.Dials, wm.Segment{Text: facts[i].text, Style: cmp.Or(facts[i].style, wm.Dim), Key: factKey(facts[i].field),
			Action: "session.facts"})
	}
}

// Says what a switch did in a toast without injecting synthetic messages into the transcript.
func (d *desk) tell(kit *tui.Kit, _, said string, level wm.Level) tea.Cmd {
	return kit.WM.Toast(said, level, wm.DefaultToastTTL)
}

// One setting to save, its key and its value as YAML
type written struct{ key, value string }

// keepDisplay saves the settings one after the other, each in the place that keeps its key: the Session display settings once for every
// profile, and the reasoning display that a detail level sets with them for the window profile. Every window then follows the saved values,
// and a toast reports the outcome in one line. A refused write stops the saving and reports the reason, and the settings saved before it
// stay saved
func (d *desk) keepDisplay(kit *tui.Kit, echo, said string, writes ...written) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		ctx := kit.Env.Ctx
		var kept []written
		var err error
		for _, w := range writes {
			if _, err = d.settings.Set(ctx, &configv1.SetRequest{Key: w.key, Value: w.value}); err != nil {
				break
			}
			now, read := d.settings.Get(ctx, &configv1.GetRequest{Key: w.key})
			if err = read; err != nil {
				break
			}
			kept = append(kept, written{key: w.key, value: now.GetSetting().GetValue()})
		}
		return func() tea.Cmd {
			var cmds []tea.Cmd
			for _, w := range kept {
				cmds = append(cmds, kit.Changed(w.key, w.value))
			}
			if err != nil {
				return tea.Batch(append(cmds, d.tell(kit, echo, "The change was not saved. "+strs.Full(lang.Reason(err)), wm.Error))...)
			}
			return tea.Batch(append(cmds, d.tell(kit, echo, said, wm.Success))...)
		}
	})
}

// The word for a switch that is on or off
func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// switches returns the slash commands that change the window display, with alpha's short names: /timestamps, /statusbar with the facts to
// show, /battery, /density, /detail with --session for only the focused window, and /verbose. Each command reports the new value in one
// line and saves the value for every profile, so every window follows
func (d *desk) switches() []tui.Screen {
	screen := func(id, title, short, usage string, words []string, run func(d *desk, kit *tui.Kit, echo, argument string) tea.Cmd) tui.Screen {
		return tui.Screen{ID: id, Group: tui.GroupApp, Order: 84, Title: title, Short: short, Slash: words[:1], Aliases: words[1:], Usage: usage,
			Open: func(kit *tui.Kit, argument string) tea.Cmd {
				argument = strings.TrimSpace(argument)
				return run(d.at(kit), kit, strings.TrimSpace("/"+words[0]+" "+argument), argument)
			}}
	}
	return []tui.Screen{
		screen("timestamps", "Timestamps", "Show or hide the time beside each message", "[on|off|status]", []string{"timestamps", "ts"},
			(*desk).turnTimestamps),
		screen("statusbar", "Status line", "Choose where session facts show",
			"["+strings.Join(toggle.StatusWords, "|")+"] [fields <fact,...>|fields all]", []string{"statusbar", "sb"}, (*desk).turnStatusBar),
		screen("battery", "Battery", "Show the battery charge with the session facts", "[on|off|status]", []string{"battery"},
			(*desk).turnBattery),
		screen("density", "Density", "Leave more or less room between the parts of a session",
			"["+strings.Join(display.Densities, "|")+"|on|off|toggle]", []string{"density"}, (*desk).turnDensity),
		screen("detail", "Detail level", "Show more or less of the agent's tool work and reasoning",
			"["+strings.Join(display.Details, "|")+"] ["+toggle.SessionScope+"]", []string{"detail", "details"}, (*desk).turnDetail),
		screen("verbose", "Tool lines", "Choose which tool calls get a line",
			"["+strings.Join(display.Progresses, "|")+"]", []string{"verbose"}, (*desk).turnProgress),
	}
}

func (d *desk) turnTimestamps(kit *tui.Kit, echo, argument string) tea.Cmd {
	if strings.EqualFold(argument, "status") {
		return d.tell(kit, echo, "Timestamps are "+onOff(d.display.timestamps)+".", wm.Info)
	}
	next, ok := toggle.Flag(argument, d.display.timestamps)
	if !ok {
		return d.tell(kit, echo, "Usage: /timestamps [on|off|status].", wm.Warn)
	}
	return d.keepDisplay(kit, echo, "Timestamps are "+onOff(next)+".", written{agentconfig.Timestamps, strconv.FormatBool(next)})
}

// turnStatusBar answers /statusbar: it moves the facts to the bar, the windows or nowhere, or with fields sets the facts shown, and with
// fields all shows every fact again.
func (d *desk) turnStatusBar(kit *tui.Kit, echo, argument string) tea.Cmd {
	if rest, ok := strings.CutPrefix(argument, "fields"); ok && (rest == "" || rest[0] == ' ') {
		return d.turnFields(kit, echo, strings.TrimSpace(rest))
	}
	next, ok := toggle.StatusBar(argument, cmp.Or(d.display.at, display.StatusBottom))
	if !ok {
		return d.tell(kit, echo, "Usage: /statusbar ["+strings.Join(toggle.StatusWords, "|")+"], or /statusbar fields and the facts to show.", wm.Warn)
	}
	said := map[string]string{display.StatusTop: "Session facts show on the bar, and in the focused window when the bar is full.",
		display.StatusBottom: "Session facts show on each window's border, and above the prompt when the border is full.",
		display.StatusOff:    "Session facts show only in the facts panel."}[next]
	return d.keepDisplay(kit, echo, said, written{agentconfig.StatusBar, strconv.Quote(next)})
}

// turnFields answers /statusbar fields: it shows the named facts, separated by commas or spaces, or every fact for all. With no names, it
// reports the facts that show and every fact that can show
func (d *desk) turnFields(kit *tui.Kit, echo, named string) tea.Cmd {
	known := agentconfig.FieldNames()
	if strings.EqualFold(named, "all") {
		every, _ := yaml.Marshal(known)
		return d.keepDisplay(kit, echo, "Every session fact shows.", written{agentconfig.StatusFields, string(every)})
	}
	// Each fact once, in the order first named
	var fields []string
	for _, field := range strings.FieldsFunc(strings.ToLower(named), func(r rune) bool { return r == ',' || r == ' ' }) {
		if !slices.Contains(known, field) {
			return d.tell(kit, echo, "There is no fact called "+field+". The facts are "+strings.Join(known, ", ")+".", wm.Warn)
		}
		if !slices.Contains(fields, field) {
			fields = append(fields, field)
		}
	}
	if len(fields) == 0 {
		if len(d.display.fields) == 0 {
			return d.tell(kit, echo, "No fact shows. The facts are "+strings.Join(known, ", ")+".", wm.Info)
		}
		return d.tell(kit, echo, "Showing "+strings.Join(d.display.fields, ", ")+". The facts are "+strings.Join(known, ", ")+".", wm.Info)
	}
	value, _ := yaml.Marshal(fields)
	return d.keepDisplay(kit, echo, "Showing "+strings.Join(fields, ", ")+".", written{agentconfig.StatusFields, string(value)})
}

// /battery: says the battery and whether the status line says it, or turns it on or off
func (d *desk) turnBattery(kit *tui.Kit, echo, argument string) tea.Cmd {
	if word := strings.ToLower(argument); word == "status" || word == "show" {
		state := onOff(d.display.battery)
		return tui.Async(func() func() tea.Cmd {
			read, has := proc.ReadBattery()
			return func() tea.Cmd {
				level := wm.Info
				if has && read.Draining && read.Category() == proc.BatteryCritical {
					level = wm.Warn
				}
				return d.tell(kit, echo, "The battery fact is "+state+". "+batteryWords(read, has), level)
			}
		})
	}
	next, ok := toggle.Flag(argument, d.display.battery)
	if !ok {
		return d.tell(kit, echo, "Usage: /battery [on|off|status].", wm.Warn)
	}
	return d.keepDisplay(kit, echo, "The battery fact is "+onOff(next)+".", written{agentconfig.Battery, strconv.FormatBool(next)})
}

func (d *desk) turnDensity(kit *tui.Kit, echo, argument string) tea.Cmd {
	next, ok := toggle.Density(argument, cmp.Or(d.display.density, display.DensityComfortable))
	if !ok {
		return d.tell(kit, echo, "Usage: /density ["+strings.Join(display.Densities, "|")+"|on|off|toggle].", wm.Warn)
	}
	return d.keepDisplay(kit, echo, "Density is "+next+".", written{agentconfig.Density, strconv.Quote(next)})
}

// turnDetail answers /detail: it reports the detail level, or sets the level with its tool lines and reasoning display for every window,
// or with --session for only the focused window, which keeps that level until the window closes
func (d *desk) turnDetail(kit *tui.Kit, echo, argument string) tea.Cmd {
	level, session, ok := toggle.Detail(argument)
	usage := "Usage: /detail [" + strings.Join(display.Details, "|") + "] [" + toggle.SessionScope + "]."
	if !ok {
		return d.tell(kit, echo, usage, wm.Warn)
	}
	c, inHand := kit.Focused().(*chat)
	if session && !inHand {
		return d.tell(kit, echo, "Open a session window first.", wm.Warn)
	}
	if level == "" {
		said := "Detail level: " + cmp.Or(d.display.detail, display.DetailNormal) + "."
		if inHand && c.ownDetail != "" {
			said = "Detail level for this session: " + c.ownDetail + ". Other sessions: " + cmp.Or(d.display.detail, display.DetailNormal) + "."
		}
		return d.tell(kit, echo, said, wm.Info)
	}
	if session {
		c.ownDetail = level
		c.detailed(level)
		return d.tell(kit, echo, "Detail level of this session is "+level+".", wm.Success)
	}
	preset, _ := display.Preset(level)
	if inHand {
		c.ownDetail = ""
	}
	return d.keepDisplay(kit, echo, "Detail level is "+level+".", written{agentconfig.Detail, strconv.Quote(level)},
		written{agentconfig.ToolProgress, strconv.Quote(preset.Progress)}, written{agentconfig.Thinking, strconv.Quote(preset.Reasoning)})
}

// turnProgress answers /verbose: it sets which tool calls get a line, and with no argument it moves to the next setting, like alpha. The
// window detail level becomes custom unless the tool lines and the folds match a preset level
func (d *desk) turnProgress(kit *tui.Kit, echo, argument string) tea.Cmd {
	now := cmp.Or(d.display.progress, display.ProgressAll)
	if preset, ok := display.Preset(d.display.detail); ok {
		now = preset.Progress
	}
	next, ok := toggle.Progress(argument, now)
	if !ok {
		return d.tell(kit, echo, "Usage: /verbose ["+strings.Join(display.Progresses, "|")+"].", wm.Warn)
	}
	parts := display.Parts{Progress: next, Reasoning: agentconfig.ThinkingFolded}
	if c, ok := kit.Focused().(*chat); ok {
		parts.Reasoning, parts.Open = c.thinking, c.expanded
	}
	said := map[string]string{display.ProgressOff: "No tool calls get a line.", display.ProgressNew: "A tool call gets a line when the tool changes.",
		display.ProgressAll: "Every tool call gets a line.", display.ProgressVerbose: "Every tool call gets an expanded line with its input and output."}[next]
	return d.keepDisplay(kit, echo, said, written{agentconfig.ToolProgress, strconv.Quote(next)},
		written{agentconfig.Detail, strconv.Quote(display.Level(parts))})
}
