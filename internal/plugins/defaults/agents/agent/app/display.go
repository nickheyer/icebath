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
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/toggle"
	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// How the windows of the terminal show their transcripts and status lines, as Session display says, and the detail level a /detail
// --session gave one window alone
type displaying struct {
	timestamps bool
	density    string
	detail     string
	progress   string
	// Where the status line sits, and the facts it says
	at     string
	fields []string
	// Count of the clocks begun of the time of the sessions, which names the one still wanted. Each window keeps the time it said last
	ticks int
	// The battery is said on the status line. The battery of this computer as last read off the UI loop and whether it has one, and the
	// count of the readings begun, which names the one still wanted
	battery bool
	power   proc.Battery
	powered bool
	polls   int
	// How every part folds and each on its own, whether reasoning shows whole, and the strftime format of the times
	folds    string
	sections map[string]string
	full     bool
	format   string
	// The terminal's title and tab are named after the session in front, and told whether it works or waits on the user
	titled, stated bool
}

// What every part of a transcript is drawn for besides the width and the look: the times beside messages and how they are written, the
// room between parts, the tool lines and whether reasoning shows whole
type displayLook struct {
	timestamps, full          bool
	density, progress, format string
}

// How a part of the window's transcript starts: as it is set on its own, otherwise as every part is, otherwise as the detail level of the
// window or of the window has it
func (c *chat) fold(part string) string {
	if set := c.desk.display.sections[part]; set != "" {
		return set
	}
	if folds := c.desk.display.folds; folds != "" && folds != toggle.FoldDetail {
		return folds
	}
	level := c.desk.display.detail
	if c.ownDetail != "" {
		level = c.ownDetail
	}
	preset, ok := toggle.Of(level)
	switch {
	case !ok:
		return toggle.FoldFolded
	case preset.Progress == toggle.ProgressOff:
		return toggle.FoldHidden
	case preset.Open:
		return toggle.FoldOpen
	}
	return toggle.FoldFolded
}

// Folds the calls and the subagents of the window as their parts start now, drawing them again
func (c *chat) refolded() {
	c.expanded = c.fold(agentconfig.PartTools) == toggle.FoldOpen
	c.refold(":call", ":result", "spawn")
}

// Reasoning open in the transcript, its rows laid out at space.Lead: its first rows and a fold for the rest unless Whole reasoning is on,
// all of them once the fold opens
func (d *drawer) reasoned(id string, lines []string) {
	c := d.c
	if c.desk.display.full || len(lines) <= preview {
		d.adds(lines)
		return
	}
	more := id + ":more"
	if c.open(more, false) {
		d.adds(lines)
		d.foldText("Show less", more, true)
		return
	}
	d.adds(lines[:preview])
	d.foldText(strconv.Itoa(len(lines)-preview)+" more lines", more, false)
}

// How often the battery is read while the status line says it, as alpha polls it
const batteryEvery = 30 * time.Second

// How the parts of the window's transcript are drawn as the settings of Session display and the window's own detail level stand
func (c *chat) displayed() displayLook {
	return displayLook{timestamps: c.desk.display.timestamps, density: c.desk.display.density, progress: c.toolLines(),
		full: c.desk.display.full, format: c.desk.display.format}
}

// Which tool calls get a line in the window: none while the tool calls are hidden, otherwise those of its own detail level, otherwise those
// of the window's while it is a level, otherwise Tool lines
func (c *chat) toolLines() string {
	if c.fold(agentconfig.PartTools) == toggle.FoldHidden {
		return toggle.ProgressOff
	}
	level := c.desk.display.detail
	if c.ownDetail != "" {
		level = c.ownDetail
	}
	if preset, ok := toggle.Of(level); ok {
		return preset.Progress
	}
	return cmp.Or(c.desk.display.progress, toggle.ProgressAll)
}

// Whether every call and result of the window shows open, with what it was given and answered
func (c *chat) verbose() bool { return c.toolLines() == toggle.ProgressVerbose }

// Whether a call gets a line: none with the tool lines off, one only where the tool changes from the call before it with them at new
func (d *drawer) shows(e *entry, k int) bool {
	switch d.c.toolLines() {
	case toggle.ProgressOff:
		return false
	case toggle.ProgressNew:
		calls := e.message.GetToolCalls()
		return k == 0 || calls[k-1].GetName() != calls[k].GetName()
	}
	return true
}

// Whether a blank row goes between the blocks inside a part, and between the parts, at the density of the window
func (d *drawer) roomy() bool {
	return cmp.Or(d.c.desk.display.density, toggle.DensityComfortable) == toggle.DensityComfortable
}

func (c *chat) spaced() bool { return c.desk.display.density != toggle.DensityDense }

// Puts the time a message was sent on a row of its own at space.Lead over the first row of its part while the timestamps show, so the rows
// of the message keep their columns
func (d *drawer) stamp(i int) {
	message := d.c.log.entries[i].message
	role := message.GetRole()
	if !d.c.desk.display.timestamps || message.GetTime() == nil || len(d.rows) == 0 ||
		role != sessionsv1.Role_ROLE_USER && role != sessionsv1.Role_ROLE_ASSISTANT {
		return
	}
	format := cmp.Or(d.c.desk.display.format, "%H:%M")
	at := atLead("", strs.Strftime(message.GetTime().AsTime().Local(), format), d.w, d.dim)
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

// Applies the detail level of the terminal, or of its own, to how the window folds reasoning and calls. Nothing for custom
func (c *chat) detailed(level string) {
	preset, ok := toggle.Of(level)
	if !ok {
		return
	}
	c.thinking = preset.Reasoning
	c.refold(":thinking")
	c.refolded()
}

// A window opened takes the detail level of the terminal and the folds of its parts
func (d *desk) adopt(c *chat) {
	if preset, ok := toggle.Of(d.display.detail); ok {
		c.thinking = preset.Reasoning
	}
	c.expanded = c.fold(agentconfig.PartTools) == toggle.FoldOpen
}

// What follows the settings of Session display: each window drawn again by what changed, the detail level folding them as it says, the battery
// read every while it is said
func (d *desk) displayFollows() map[string]func(*tui.Kit, string) tea.Cmd {
	word := func(value string) string {
		var text string
		yaml.Unmarshal([]byte(value), &text)
		return strings.TrimSpace(text)
	}
	return map[string]func(*tui.Kit, string) tea.Cmd{
		agentconfig.Timestamps: func(_ *tui.Kit, value string) tea.Cmd { d.display.timestamps = app.On(value); return nil },
		agentconfig.Density: func(_ *tui.Kit, value string) tea.Cmd {
			d.display.density = cmp.Or(word(value), toggle.DensityComfortable)
			return nil
		},
		agentconfig.ToolProgress: func(_ *tui.Kit, value string) tea.Cmd {
			d.display.progress = cmp.Or(word(value), toggle.ProgressAll)
			return nil
		},
		agentconfig.Detail: func(_ *tui.Kit, value string) tea.Cmd {
			d.display.detail = cmp.Or(word(value), toggle.DetailNormal)
			for _, c := range d.chats {
				if c.ownDetail == "" {
					c.detailed(d.display.detail)
				}
			}
			return nil
		},
		agentconfig.StatusBar: func(kit *tui.Kit, value string) tea.Cmd {
			d.display.at = cmp.Or(word(value), toggle.StatusBottom)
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

// Reads the battery off the UI loop while the status line says it, again every while, a reading of an earlier switch on left to end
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

// Draws again what shows the facts after one changed outside a message to a window: the bar while Status line puts them there, and every
// window, whose line or panel may say them
func (d *desk) refacted() tea.Cmd {
	if d.display.at == toggle.StatusTop {
		d.restatus()
	}
	cmds := make([]tea.Cmd, 0, len(d.chats))
	for _, c := range d.chats {
		if d.display.at != toggle.StatusTop || c.panel != nil {
			cmds = append(cmds, d.kit.WM.Touch(c))
		}
	}
	return tea.Batch(cmds...)
}

// The battery as the status line says it, alpha's mark of a computer plugged in or not before its charge, and the category of a charge
// that runs low, which the bar's dial says in its colour too. Empty with none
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

// Colour of the battery's dial by alpha's category of it: good, warn as hot, bad and critical as bad, a charge not known dim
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

// Title of the terminal's tab while the session is in front: ⚠ while it waits on you, ⏳ while it works, ◇ else, then its title with what
// looks like a secret masked, cut to forty columns, the model and the project by its name alone
func (c *chat) terminalTitle() string {
	mark := "◇"
	switch {
	case len(c.log.approvals) > 0 || c.log.questions != nil:
		mark = "⚠"
	case c.log.busy:
		mark = "⏳"
	}
	state := c.log.state
	return tty.Title(mark, 40, redact.Text(c.Title(), false, redact.Ends), state.GetModel(), state.GetProject())
}

// Names the terminal's tab after the session in front and tells the terminal what that session does, as Terminal title and Terminal status
// say. Called each time the session in front, its title or what it does changes, or the settings do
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

// Tells the terminal what the session in front does while Terminal status is on, by the Program Status Protocol: waiting on the user for
// an approval or for answers, working while it replies, at rest else. Nothing while no session is in front or the setting is off, which
// takes back what was told
func (d *desk) restate() {
	c := d.front
	if !d.display.stated || c == nil {
		d.kit.WM.SetStatus(nil)
		return
	}
	status := tea.ProgramStatus{State: tea.ProgramStateIdle, App: "icebath", Title: redact.Text(c.Title(), false, redact.Ends)}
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

// One fact of a status line: the name of the fact Status facts gives it, its words, and the colour of its dial on the bar, dim when none
type fact struct {
	field, text string
	style       wm.SegmentStyle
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

// Facts of the session, most important first, those Status facts names alone when it names any: the profile, the model with its provider,
// the account where the provider has more than one, the context used, the cost, the time of the conversation, the effort, the speed, the
// mixture, approvals skipped, the project, the summaries, the share read from a cache, the latency and writing speed of the last finished
// reply, the background tasks, the messages put aside and the battery. Made again only once what they are made of changed
func (c *chat) facts() []fact {
	d := c.desk
	key := factsKey{state: c.log.state, busy: c.log.busy, aside: len(c.composer.PutAside()), stashing: c.composer.Stashing(),
		battery: d.batteryText(), clock: c.timeText(time.Now()), ticks: d.display.ticks, accounts: c.accounts, profile: c.on(),
		look: c.kit.Env.Theme.ID(), fast: c.fastNow()}
	if c.factsSaid.ok && c.factsSaid.key == key {
		return c.factsSaid.facts
	}
	state := c.log.state
	var out []fact
	styled := func(field, text string, style wm.SegmentStyle) {
		if text != "" && d.says(field) {
			out = append(out, fact{field: field, text: text, style: style})
		}
	}
	add := func(field, text string) { styled(field, text, wm.Dim) }
	if key.profile != "" {
		add(agentconfig.FieldProfile, "@"+key.profile)
	}
	// The model and its provider, then what runs it in its place (a fallback, a mixture, voice), " for this reply" while a pick for one reply
	// runs, and the model a pick for the next reply waits with
	model := strings.Join(slices.DeleteFunc([]string{state.GetModel(), cmp.Or(state.GetProviderTitle(), state.GetProvider()),
		state.GetRouteFrom()}, func(part string) bool { return part == "" }), " · ")
	if model != "" && state.GetModelFrom() == "once" {
		model += " for this reply"
	}
	if next := state.GetModelOnce(); next != "" {
		model = strings.TrimPrefix(model+" · next reply "+next, " · ")
	}
	styled(agentconfig.FieldModel, model, wm.Cool)
	if account := state.GetAccount(); account != "" && key.accounts > 1 {
		styled(agentconfig.FieldAccount, "account "+account, wm.Cool)
	}
	// The context as a share and in tokens, or either alone as Status facts names them (alpha's context, context_pct and context_detail)
	share := d.says(agentconfig.FieldContext, agentconfig.FieldContextShare)
	tokens := d.says(agentconfig.FieldContext, agentconfig.FieldContextTokens)
	if text, style := contextDial(state, share, tokens); text != "" {
		out = append(out, fact{field: agentconfig.FieldContext, text: text, style: style})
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
		add(agentconfig.FieldEffort, strings.ToLower(effortTitle(effort))+forModel)
	default:
		add(agentconfig.FieldEffort, strings.ToLower(effortTitle(effort))+" effort"+forModel)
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
		styled(agentconfig.FieldApprovals, "approvals skipped", wm.Bad)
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
	if hit := state.GetCacheHit(); hit > 0 {
		style := wm.Dim
		switch {
		case hit >= 70:
			style = wm.Good
		case hit >= 40:
			style = wm.Hot
		}
		styled(agentconfig.FieldCacheHit, strconv.Itoa(int(hit))+"% from cache", style)
	}
	// The pace of the last finished reply, kept through the next one
	if c.log.latency > 0 {
		add(agentconfig.FieldLatency, strconv.FormatFloat(c.log.latency, 'f', 1, 64)+"s a call")
	}
	if c.log.rate > 0 {
		add(agentconfig.FieldRate, strs.Thousands(int64(c.log.rate+0.5))+" tokens a second")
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

// What the facts of a window were made of: the state, whether a reply runs, the messages put aside, the battery, the clock of the
// conversation, the settings of the status line, the accounts of the provider, the profile, the look and whether a fast window is open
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
}

// Facts of a window as last made, with the same in the colours of the top edge
type saidFacts struct {
	ok    bool
	key   factsKey
	facts []fact
	line  []string
}

// Whether a fast window of the session's speed is open now
func (c *chat) fastNow() bool {
	until := c.log.state.GetFastUntil()
	return until != nil && until.AsTime().After(time.Now())
}

// Facts in the colours of the top edge of the window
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

// The time of the session as the status line says it, alpha's: hours and minutes past an hour, minutes and seconds past a minute, otherwise
// seconds. Empty while its start is not known
func (c *chat) timeText(now time.Time) string {
	started := c.log.state.GetStarted()
	if started == nil || !started.IsValid() || started.AsTime().IsZero() {
		return ""
	}
	t := int64(max(now.Sub(started.AsTime()), 0) / time.Second)
	h, m, s := t/3600, t%3600/60, t%60
	switch {
	case h > 0:
		return "session " + strconv.FormatInt(h, 10) + "h " + strconv.FormatInt(m, 10) + "m"
	case m > 0:
		return "session " + strconv.FormatInt(m, 10) + "m " + strconv.FormatInt(s, 10) + "s"
	}
	return "session " + strconv.FormatInt(s, 10) + "s"
}

// Draws again, each second, the windows whose status line says the time of their session where that time reads differently now than it
// was drawn, and the bar while it says the time of the window in front. A clock of an earlier setting is left to end, and none runs while
// the status line is off or Status facts leaves the time out
func (d *desk) clock(tick int) tea.Cmd {
	if tick != d.display.ticks || cmp.Or(d.display.at, toggle.StatusBottom) == toggle.StatusOff || !d.says(agentconfig.FieldDuration) {
		return nil
	}
	return tui.After(d.kit.Env.Ctx, time.Second, func() tea.Cmd {
		if tick != d.display.ticks {
			return nil
		}
		now := time.Now()
		cmds := []tea.Cmd{d.clock(tick)}
		for _, c := range d.chats {
			text := c.timeText(now)
			if text == c.timedText {
				continue
			}
			c.timedText = text
			if d.display.at == toggle.StatusTop && c == d.front {
				d.restatus()
			}
			// A window draws again only where it says the time: on its top edge, or in its open facts panel
			if d.display.at != toggle.StatusTop || c.panel != nil {
				cmds = append(cmds, d.kit.WM.Touch(c))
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

// Top edge of the window beside its title: what the session does now, then its facts, the first three kept before the title gives way.
// Facts sit here unless Status line puts them on the bar or turns them off. What the session does always shows
func (c *chat) Line() wm.Line {
	l := wm.Line{Doing: c.doing(), Keep: 3, Action: "session.facts"}
	if cmp.Or(c.desk.display.at, toggle.StatusBottom) == toggle.StatusBottom {
		l.Facts = c.lineFacts()
	}
	return l
}

// What the session does now, the subagents at work and what the voice hears, in the colour of the top edge
func (c *chat) doing() string {
	parts := []string{c.status()}
	if c.desk.says(agentconfig.FieldSubagents) {
		parts = append(parts, c.hudText())
	}
	if c.desk.says(agentconfig.FieldVoice) {
		parts = append(parts, c.desk.voice.status(c))
	}
	text := strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), " · ")
	if text == "" {
		return ""
	}
	return render.Warm(text, c.kit.Env.Theme)
}

// Draws the window again, and the bar where it shows the facts of the window in front, once a fact changed outside a message to the window
func (c *chat) restated() tea.Cmd {
	if c.desk.front == c && c.desk.display.at == toggle.StatusTop {
		c.desk.restatus()
	}
	return c.kit.WM.Touch(c)
}

// Draws the window again the moment the fast window of its speed closes, so the speed fact changes then and not at some later redraw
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

// Reads how many accounts the session's provider has once its provider changed, which says whether the account is a fact worth showing
func (c *chat) countAccounts(provider string) tea.Cmd {
	if provider == "" || provider == c.counted {
		return nil
	}
	c.counted = provider
	id, on, ctx := c.id, c.on(), c.kit.Env.Ctx
	return tui.AsyncTo(c, func() func() tea.Cmd {
		response, err := c.desk.agents.Chat(ctx, &agentv1.ChatRequest{SessionId: id, Profile: on})
		if err != nil {
			return nil
		}
		return func() tea.Cmd {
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

// Opens the panel of every fact of the session on the window, or closes it when it is open
func (c *chat) toggleFacts() tea.Cmd {
	if c.panel != nil {
		panel := c.panel
		c.panel = nil
		return c.kit.WM.DismissCard(panel)
	}
	c.panel = &factsSheet{chat: c}
	return c.kit.WM.Attach(c, c.panel)
}

// Keymap context of the panel of every fact of a session
const factsContext = "agent.facts"

// Panel on the window with what the session does and every fact of it, open until a second click on the line or esc closes it
type factsSheet struct {
	chat *chat
	// Rows as last made and what they were made from
	made  bool
	width int
	doing string
	facts factsKey
	rows  []string
}

func (f *factsSheet) Title() string      { return "Session" }
func (f *factsSheet) Key() string        { return f.chat.key + ":facts" }
func (f *factsSheet) Init() tea.Cmd      { return nil }
func (f *factsSheet) Contexts() []string { return []string{factsContext} }
func (f *factsSheet) ClosesItself() bool { return true }

func (f *factsSheet) FitIn(w, h int) (int, int) { return w, min(len(f.lines(w)), h) }

func (f *factsSheet) View(w, h int) string { return sheetView(f.lines(w), 0, h) }

// Rows of the panel at the width: what the session does, then every fact unless Status line turns them off, each whole and wrapped
func (f *factsSheet) lines(w int) []string {
	c := f.chat
	doing := c.doing()
	var facts []fact
	if cmp.Or(c.desk.display.at, toggle.StatusBottom) != toggle.StatusOff {
		facts = c.facts()
	}
	key := c.factsSaid.key
	if len(facts) == 0 {
		key = factsKey{}
	}
	if f.made && f.width == w && f.doing == doing && f.facts == key {
		return f.rows
	}
	t := c.kit.Env.Theme
	// Each fact is wrapped as plain words and every row painted in its colour, so a fact that wraps keeps its colour on every row
	shown := make([]fact, 0, len(facts)+1)
	if doing != "" {
		shown = append(shown, fact{text: ansi.Strip(doing), style: wm.Warm})
	}
	shown = append(shown, facts...)
	rows := []string{}
	for _, said := range shown {
		rows = append(rows, atLead("", said.text, w, func(part string) string { return paint(fact{text: part, style: said.style}, t) })...)
	}
	f.made, f.width, f.doing, f.facts, f.rows = true, w, doing, key, rows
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
	}
	return f, nil
}

// The facts of the session in front as dials on the bar while Status line puts them there, the least important first so the bar drops it
// first. Made with the bar's status, once each time it changes
func (d *desk) statusDials(status *wm.Status) {
	if d.display.at != toggle.StatusTop || d.front == nil {
		return
	}
	facts := d.front.facts()
	for i := len(facts) - 1; i >= 0; i-- {
		// The bar names the window's profile already, so the session's profile shows only when it is another one
		if facts[i].field == agentconfig.FieldProfile && facts[i].text == "@"+d.here {
			continue
		}
		status.Dials = append(status.Dials, wm.Segment{Text: facts[i].text, Style: cmp.Or(facts[i].style, wm.Dim)})
	}
}

// Says what a switch did in one line: in the window in hand as a note of the command, as alpha's switches answer, otherwise in a toast
func (d *desk) tell(kit *tui.Kit, echo, said string, level wm.Level) tea.Cmd {
	if c, ok := kit.Focused().(*chat); ok {
		c.say(echo, said)
		return nil
	}
	return kit.WM.Toast(said, level, wm.DefaultToastTTL)
}

// One setting to save, its key and its value as YAML
type written struct{ key, value string }

// Saves the settings, one after the other, each where its key is kept, those of Session display once for every profile and the reasoning
// display a detail level sets with them for the window's profile, and has every window follow them, saying what came of it in one line;
// a write refused says why, and what was saved before it stays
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
				return tea.Batch(append(cmds, d.tell(kit, echo, "The change was not saved. "+strs.Full(tui.Reason(err)), wm.Error))...)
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

// The slash words that turn the display of the windows, alpha's with their short names: /timestamps, /statusbar with the facts it says,
// /battery, /density, /detail with --session for the window in hand alone, and /verbose, each saying the new value in one line and kept for
// every profile, so every window follows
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
			"["+strings.Join(toggle.Densities, "|")+"|on|off|toggle]", []string{"density"}, (*desk).turnDensity),
		screen("detail", "Detail level", "Show more or less of the agent's tool work and reasoning",
			"["+strings.Join(toggle.Details, "|")+"] ["+toggle.SessionScope+"]", []string{"detail", "details"}, (*desk).turnDetail),
		screen("verbose", "Tool lines", "Choose which tool calls get a line",
			"["+strings.Join(toggle.Progresses, "|")+"]", []string{"verbose"}, (*desk).turnProgress),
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

// /statusbar: the place of the status line, as alpha's takes it, or with fields the facts it says, all of them again with fields all
func (d *desk) turnStatusBar(kit *tui.Kit, echo, argument string) tea.Cmd {
	if rest, ok := strings.CutPrefix(argument, "fields"); ok && (rest == "" || rest[0] == ' ') {
		return d.turnFields(kit, echo, strings.TrimSpace(rest))
	}
	next, ok := toggle.StatusBar(argument, cmp.Or(d.display.at, toggle.StatusBottom))
	if !ok {
		return d.tell(kit, echo, "Usage: /statusbar ["+strings.Join(toggle.StatusWords, "|")+"], or /statusbar fields and the facts to show.", wm.Warn)
	}
	said := map[string]string{toggle.StatusTop: "Session facts show on the bar.",
		toggle.StatusBottom: "Session facts show on the top edge of each window.", toggle.StatusOff: "Session facts are hidden."}[next]
	return d.keepDisplay(kit, echo, said, written{agentconfig.StatusBar, strconv.Quote(next)})
}

// The facts the status line says: those named, comma or space separated, all of them for all; alone, the facts it says now and those it
// can say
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
	next, ok := toggle.Density(argument, cmp.Or(d.display.density, toggle.DensityComfortable))
	if !ok {
		return d.tell(kit, echo, "Usage: /density ["+strings.Join(toggle.Densities, "|")+"|on|off|toggle].", wm.Warn)
	}
	return d.keepDisplay(kit, echo, "Density is "+next+".", written{agentconfig.Density, strconv.Quote(next)})
}

// /detail: says the detail level, or sets it for every window with its tool lines and how reasoning shows, or with --session for the window in
// hand alone, which keeps it until it closes
func (d *desk) turnDetail(kit *tui.Kit, echo, argument string) tea.Cmd {
	level, session, ok := toggle.Detail(argument)
	usage := "Usage: /detail [" + strings.Join(toggle.Details, "|") + "] [" + toggle.SessionScope + "]."
	if !ok {
		return d.tell(kit, echo, usage, wm.Warn)
	}
	c, inHand := kit.Focused().(*chat)
	if session && !inHand {
		return d.tell(kit, echo, "Open a session window first.", wm.Warn)
	}
	if level == "" {
		said := "Detail level: " + cmp.Or(d.display.detail, toggle.DetailNormal) + "."
		if inHand && c.ownDetail != "" {
			said = "Detail level for this session: " + c.ownDetail + ". Other sessions: " + cmp.Or(d.display.detail, toggle.DetailNormal) + "."
		}
		return d.tell(kit, echo, said, wm.Info)
	}
	if session {
		c.ownDetail = level
		c.detailed(level)
		return d.tell(kit, echo, "Detail level of this session is "+level+".", wm.Success)
	}
	preset, _ := toggle.Of(level)
	if inHand {
		c.ownDetail = ""
	}
	return d.keepDisplay(kit, echo, "Detail level is "+level+".", written{agentconfig.Detail, strconv.Quote(level)},
		written{agentconfig.ToolProgress, strconv.Quote(preset.Progress)}, written{agentconfig.Thinking, strconv.Quote(preset.Reasoning)})
}

// /verbose: which tool calls get a line, going on to the next with no word, as alpha's. The level of the window becomes custom unless the
// lines and the folds spell one
func (d *desk) turnProgress(kit *tui.Kit, echo, argument string) tea.Cmd {
	now := cmp.Or(d.display.progress, toggle.ProgressAll)
	if preset, ok := toggle.Of(d.display.detail); ok {
		now = preset.Progress
	}
	next, ok := toggle.Progress(argument, now)
	if !ok {
		return d.tell(kit, echo, "Usage: /verbose ["+strings.Join(toggle.Progresses, "|")+"].", wm.Warn)
	}
	parts := toggle.Preset{Progress: next, Reasoning: agentconfig.ThinkingFolded}
	if c, ok := kit.Focused().(*chat); ok {
		parts.Reasoning, parts.Open = c.thinking, c.expanded
	}
	said := map[string]string{toggle.ProgressOff: "No tool calls get a line.", toggle.ProgressNew: "A tool call gets a line when the tool changes.",
		toggle.ProgressAll: "Every tool call gets a line.", toggle.ProgressVerbose: "Every tool call gets an expanded line with its input and output."}[next]
	return d.keepDisplay(kit, echo, said, written{agentconfig.ToolProgress, strconv.Quote(next)},
		written{agentconfig.Detail, strconv.Quote(toggle.Level(parts))})
}
