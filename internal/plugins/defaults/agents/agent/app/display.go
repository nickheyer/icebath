package app

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/app"
	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/toggle"
	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// How the chats of the window show their transcripts and status lines, as Chat display says, and the detail level a /detail --session
// gave one chat alone
type displaying struct {
	timestamps bool
	density    string
	detail     string
	progress   string
	// Where the status line sits, and the facts it says, all of them for none
	at     string
	fields []string
	// Count of the clocks begun of the time of the sessions, which names the one still wanted, and that time as each chat said it last
	ticks int
	timed map[*chat]string
	// The battery is said on the status line; the battery of this computer as last read off the UI loop and whether it has one, and the count
	// of the readings begun, which names the one still wanted
	battery bool
	power   proc.Battery
	powered bool
	polls   int
	// Detail level of the chats a /detail --session set
	own map[*chat]string
	// How every part folds and each on its own, whether reasoning shows whole, and the strftime format of the times
	folds    string
	sections map[string]string
	full     bool
	format   string
	// The terminal's window and tab are named after the chat in front, and told whether it works or waits on the person
	titled, stated bool
}

// What every part of a transcript is drawn for besides the width and the look: the times beside messages and how they are written, the
// room between parts, the tool lines and whether reasoning shows whole
type displayLook struct {
	timestamps, full          bool
	density, progress, format string
}

// How a part of the chat's transcript starts: as it is set on its own, else as every part is, else as the detail level of the chat or of
// the window has it
func (c *chat) fold(part string) string {
	if set := c.desk.display.sections[part]; set != "" {
		return set
	}
	if c.desk.display.folds != "" {
		return c.desk.display.folds
	}
	level := c.desk.display.detail
	if own, ok := c.desk.display.own[c]; ok {
		level = own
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

// Folds the calls and the subagents of the chat as their parts start now, drawing them again
func (c *chat) refolded() {
	c.expanded = c.fold(agentconfig.PartTools) == toggle.FoldOpen
	c.refold(":call", ":result", "spawn")
}

// Reasoning open in the transcript: its first lines and a fold for the rest unless Whole reasoning is on, all of it once the fold opens
func (d *drawer) reasoned(id string, lines []string) {
	c := d.c
	if c.desk.display.full || len(lines) <= preview {
		for _, line := range lines {
			d.add(line)
		}
		return
	}
	more := id + ":more"
	if c.open(more, false) {
		for _, line := range lines {
			d.add(line)
		}
		d.fold(render.Dim(d.mark(true)+" Show less", d.look), more, true)
		return
	}
	for _, line := range lines[:preview] {
		d.add(line)
	}
	d.fold(render.Dim(d.mark(false)+" "+strconv.Itoa(len(lines)-preview)+" more lines", d.look), more, false)
}

// How often the battery is read while the status line says it, as alpha polls it
const batteryEvery = 30 * time.Second

// How the parts of the chat's transcript are drawn as the settings of Chat display and the chat's own detail level stand
func (c *chat) displayed() displayLook {
	return displayLook{timestamps: c.desk.display.timestamps, density: c.desk.display.density, progress: c.toolLines(),
		full: c.desk.display.full, format: c.desk.display.format}
}

// Which tool calls get a line in the chat: none while the tool calls are hidden, else those of its own detail level, else those of the
// window's while it is a level, else Tool lines
func (c *chat) toolLines() string {
	if c.fold(agentconfig.PartTools) == toggle.FoldHidden {
		return toggle.ProgressOff
	}
	level := c.desk.display.detail
	if own, ok := c.desk.display.own[c]; ok {
		level = own
	}
	if preset, ok := toggle.Of(level); ok {
		return preset.Progress
	}
	return cmp.Or(c.desk.display.progress, toggle.ProgressAll)
}

// Whether every call and result of the chat shows open, with what it was given and answered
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

// Puts the time a message was sent before the first row of its part while the timestamps show, as alpha's [HH:MM]
func (d *drawer) stamp(i int) {
	message := d.c.log.entries[i].message
	role := message.GetRole()
	if !d.c.desk.display.timestamps || message.GetTime() == nil || len(d.rows) == 0 ||
		role != sessionsv1.Role_ROLE_USER && role != sessionsv1.Role_ROLE_ASSISTANT {
		return
	}
	format := cmp.Or(d.c.desk.display.format, "%H:%M")
	at := render.Dim("["+strs.Strftime(message.GetTime().AsTime().Local(), format)+"]", d.look) + " "
	for k := range d.rows {
		if d.rows[k].text != "" {
			d.rows[k].text = render.Truncate(at+d.rows[k].text, d.w, d.look)
			return
		}
	}
}

// Applies the detail level of the window, or of its own, to how the chat folds reasoning and calls; nothing for custom
func (c *chat) detailed(level string) {
	preset, ok := toggle.Of(level)
	if !ok {
		return
	}
	c.thinking = preset.Reasoning
	c.refold(":thinking")
	c.refolded()
}

// A chat opened takes the detail level of the window and the folds of its parts
func (d *desk) adopt(c *chat) {
	if preset, ok := toggle.Of(d.display.detail); ok {
		c.thinking = preset.Reasoning
	}
	c.expanded = c.fold(agentconfig.PartTools) == toggle.FoldOpen
}

// What follows the settings of Chat display: each chat drawn again by what changed, the detail level folding them as it says, the battery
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
				if _, own := d.display.own[c]; !own {
					c.detailed(d.display.detail)
				}
			}
			return nil
		},
		agentconfig.StatusBar: func(kit *tui.Kit, value string) tea.Cmd {
			d.display.at = cmp.Or(word(value), toggle.StatusBottom)
			d.display.ticks++
			return d.at(kit).clock(d.display.ticks)
		},
		agentconfig.StatusFields: func(kit *tui.Kit, value string) tea.Cmd {
			var fields []string
			yaml.Unmarshal([]byte(value), &fields)
			d.display.fields = fields
			d.display.ticks++
			return d.at(kit).clock(d.display.ticks)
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
		appconfig.TerminalTitle:   func(_ *tui.Kit, value string) tea.Cmd { d.display.titled = app.On(value); return nil },
		appconfig.TerminalStatus:  func(_ *tui.Kit, value string) tea.Cmd { d.display.stated = app.On(value); return nil },
		agentconfig.TimeFormat: func(_ *tui.Kit, value string) tea.Cmd {
			d.display.format = cmp.Or(word(value), "%H:%M")
			return nil
		},
		agentconfig.Battery: func(kit *tui.Kit, value string) tea.Cmd {
			d.display.battery = app.On(value)
			d.display.polls++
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
			d.display.power, d.display.powered = read, has
			return tui.After(d.kit.Env.Ctx, batteryEvery, func() tea.Cmd { return d.readBattery(poll) })
		}
	})
}

// The battery as the status line says it, alpha's mark of a computer plugged in or not before its charge, and the category of a charge
// that runs low, which the bar's dial says in its colour too; empty with none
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

// Title of the terminal's window and tab while the chat is in front, as alpha's: ⚠ while it waits on you, ⏳ while it works, ◇ else, then
// the title of its session with what looks like a secret masked as the logs mask it, cut to forty columns, the model and the project. No
// path of the person's files: the project by its name alone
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

// Names the terminal's window and tab after the chat in front while Terminal title is on, icebath while no chat is; nothing while it is
// off, which gives the terminal its own title back. Asked with the bar on every frame, so a title that stays is no change
func (d *desk) retitle() {
	title := ""
	if d.display.titled {
		title = "icebath"
		if d.front != nil {
			title = d.front.terminalTitle()
		}
	}
	d.kit.WM.SetWindowTitle(title)
}

// Tells the terminal what the chat in front does while Terminal status is on, by the Program Status Protocol: waiting on the person for
// an approval or for answers to the agent's questions, working while it replies, at rest else, as icebath under the title of the chat;
// nothing while no chat is in front or the setting is off, which takes back what was told. Asked with the bar on every frame, so a state
// that stays is no change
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

// Whether Status facts names any of the facts, every fact being said while it names none
func (d *desk) says(fields ...string) bool {
	if len(d.display.fields) == 0 {
		return true
	}
	for _, field := range fields {
		if slices.Contains(d.display.fields, field) {
			return true
		}
	}
	return false
}

// Facts of the session the status line says, in its order, those Status facts names alone when it names any: the profile, the project the
// session works in, provider and model, effort, speed, approvals skipped, how full the context is, what the session cost, how long ago it
// began, how often it was summarized, the share of its prompts read from a cache, how long its model takes and how fast it writes once a
// reply ended, the mixture its replies go through, the background tasks it runs, the messages put aside in its prompt and the battery
func (c *chat) facts() []fact {
	state := c.log.state
	d := c.desk
	var out []fact
	styled := func(field, text string, style wm.SegmentStyle) {
		if text != "" && d.says(field) {
			out = append(out, fact{field: field, text: text, style: style})
		}
	}
	add := func(field, text string) { styled(field, text, wm.Dim) }
	if profile := c.on(); profile != "" {
		add(agentconfig.FieldProfile, "@"+profile)
	}
	if project := state.GetProject(); project != "" {
		add(agentconfig.FieldProject, "project "+render.Truncate(project, projectColumns, c.kit.Env.Theme))
	}
	// The model and the provider that runs it, as a row of Settings names them, and how far its pick reaches: the reply running alone, this
	// chat, or as the profile has it, which says nothing; then the model a pick for the next reply alone waits with
	reach := ""
	switch state.GetModelFrom() {
	case "once":
		reach = " for this reply"
	case "chat":
		reach = " for this chat"
	}
	switch runs := cmp.Or(state.GetProviderTitle(), state.GetProvider()); {
	case state.GetModel() != "" && runs != "":
		styled(agentconfig.FieldModel, state.GetModel()+" · "+runs+reach, wm.Cool)
	case state.GetModel() != "":
		styled(agentconfig.FieldModel, state.GetModel()+reach, wm.Cool)
	case runs != "":
		styled(agentconfig.FieldModel, runs+reach, wm.Cool)
	}
	if next := state.GetModelOnce(); next != "" {
		styled(agentconfig.FieldModel, "next reply "+next, wm.Cool)
	}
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
	switch speed, open := state.GetSpeed(), state.GetFastUntil().AsTime().After(time.Now()); {
	case speed == agentconfig.SpeedAuto && open:
		add(agentconfig.FieldSpeed, "auto fast")
	case speed == agentconfig.SpeedAuto:
		add(agentconfig.FieldSpeed, "auto speed")
	case speed == agentconfig.SpeedCold && open:
		add(agentconfig.FieldSpeed, "fast first reply")
	case speed == agentconfig.SpeedFast || speed == agentconfig.SpeedUltrafast:
		add(agentconfig.FieldSpeed, speed)
	}
	if state.GetYolo() {
		styled(agentconfig.FieldApprovals, "approvals skipped", wm.Bad)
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
	add(agentconfig.FieldDuration, c.timeText(time.Now()))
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
	// The averages of the newest calls wait for the reply to end, so a reply running never reads as having the last one's pace (alpha's)
	if !c.log.busy {
		if latency := state.GetLatency(); latency > 0 {
			add(agentconfig.FieldLatency, strconv.FormatFloat(latency, 'f', 1, 64)+"s a call")
		}
		if rate := state.GetTokensPerSecond(); rate > 0 {
			add(agentconfig.FieldRate, strs.Thousands(int64(rate+0.5))+" tokens a second")
		}
	}
	if mixture := state.GetMixture(); mixture != "" {
		add(agentconfig.FieldMixture, "mixture "+mixture)
	}
	if n := int(state.GetBackground()); n > 0 {
		add(agentconfig.FieldBackground, strs.Count(n, "background task"))
	}
	if n := len(c.composer.PutAside()); n > 0 {
		aside := strconv.Itoa(n) + " put aside"
		if c.composer.Stashing() {
			aside += " ▲"
		}
		add(agentconfig.FieldStash, aside)
	}
	styled(agentconfig.FieldBattery, d.batteryText(), d.batteryStyle())
	return out
}

// The time of the session as the status line says it, alpha's: hours and minutes past an hour, minutes and seconds past a minute, else
// seconds; empty while its start is not known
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

// Draws again, each second, the chats whose status line says the time of their session where that time reads differently now than it
// was drawn, and the bar while it says the time of the chat in front; a clock of an earlier setting is left to end, and none runs while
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
		timed := map[*chat]string{}
		for _, c := range d.chats {
			text := c.timeText(now)
			timed[c] = text
			if text == d.display.timed[c] {
				continue
			}
			if d.display.at == toggle.StatusTop && c == d.front {
				d.kit.WM.Redraw()
			}
			cmds = append(cmds, d.kit.WM.Touch(c))
		}
		d.display.timed = timed
		return tea.Batch(cmds...)
	})
}

// Status line of the chat on the bottom edge of its frame, as Status line places it: what the chat does, or the facts of the session while
// it does nothing and they sit there, then the subagents and the voice; what it does alone where the facts sit on the bar, nothing where
// the status line is off
func (c *chat) statusLine() string {
	at := cmp.Or(c.desk.display.at, toggle.StatusBottom)
	if at == toggle.StatusOff {
		return ""
	}
	parts := []string{c.status()}
	if parts[0] == "" && at == toggle.StatusBottom {
		for _, f := range c.facts() {
			parts = append(parts, f.text)
		}
	}
	if c.desk.says(agentconfig.FieldSubagents) {
		parts = append(parts, c.hudText())
	}
	if c.desk.says(agentconfig.FieldVoice) {
		parts = append(parts, c.desk.voice.status(c))
	}
	return strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), " · ")
}

// The facts of the session of the chat in front, as dials on the bar at the top of the window while the status line sits there, the least
// said first so the bar drops it first
func (d *desk) statusDials(status *wm.Status) {
	if d.display.at != toggle.StatusTop || d.front == nil {
		return
	}
	facts := d.front.facts()
	for i := len(facts) - 1; i >= 0; i-- {
		status.Dials = append(status.Dials, wm.Segment{Text: facts[i].text, Style: cmp.Or(facts[i].style, wm.Dim)})
	}
}

// Says what a switch did in one line: in the chat in hand as a note of the command, as alpha's switches answer, else in a toast
func (d *desk) tell(kit *tui.Kit, echo, said string, level wm.Level) tea.Cmd {
	if c, ok := kit.Focused().(*chat); ok {
		c.say(echo, said)
		return nil
	}
	return kit.WM.Toast(said, level, wm.DefaultToastTTL)
}

// One setting to save, its key and its value as YAML
type written struct{ key, value string }

// Saves the settings, one after the other, each where its key is kept, those of Chat display once for every profile and the reasoning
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

// The slash words that turn the display of the chats, alpha's with their short names: /timestamps, /statusbar with the facts it says,
// /battery, /density, /detail with --session for the chat in hand alone, and /verbose, each saying the new value in one line and kept for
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
		screen("statusbar", "Status line", "Move or hide the line with the model, context use and cost",
			"["+strings.Join(toggle.StatusWords, "|")+"] [fields <fact,…>|fields all]", []string{"statusbar", "sb"}, (*desk).turnStatusBar),
		screen("battery", "Battery", "Say the battery of this computer on the status line", "[on|off|status]", []string{"battery"},
			(*desk).turnBattery),
		screen("density", "Density", "Leave more or less room between the parts of a chat",
			"["+strings.Join(toggle.Densities, "|")+"|on|off|toggle]", []string{"density"}, (*desk).turnDensity),
		screen("detail", "Detail level", "Show more or less of the agent's tool work and reasoning",
			"["+strings.Join(toggle.Details, "|")+"] ["+toggle.SessionScope+"]", []string{"detail", "details"}, (*desk).turnDetail),
		screen("verbose", "Tool lines", "Go on to the next of which tool calls get a line",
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
		return d.tell(kit, echo, "Usage: /statusbar ["+strings.Join(toggle.StatusWords, "|")+"], or /statusbar fields and the facts.", wm.Warn)
	}
	said := map[string]string{toggle.StatusTop: "The status line is on the bar at the top of the window.",
		toggle.StatusBottom: "The status line is on the bottom edge of each chat.", toggle.StatusOff: "The status line is off."}[next]
	return d.keepDisplay(kit, echo, said, written{agentconfig.StatusBar, strconv.Quote(next)})
}

// The facts the status line says: those named, comma or space separated, all of them for all; alone, the facts it says now and those it
// can say
func (d *desk) turnFields(kit *tui.Kit, echo, named string) tea.Cmd {
	var known []string
	for _, field := range agentconfig.Fields() {
		known = append(known, field.Value)
	}
	if strings.EqualFold(named, "all") {
		return d.keepDisplay(kit, echo, "The status line says every fact.", written{agentconfig.StatusFields, "[]"})
	}
	// Each fact once, in the order first named
	var fields []string
	for _, field := range strings.FieldsFunc(strings.ToLower(named), func(r rune) bool { return r == ',' || r == ' ' }) {
		if !slices.Contains(known, field) {
			return d.tell(kit, echo, "The status line has no fact "+field+". It can say "+strings.Join(known, ", ")+".", wm.Warn)
		}
		if !slices.Contains(fields, field) {
			fields = append(fields, field)
		}
	}
	if len(fields) == 0 {
		now := "every fact"
		if len(d.display.fields) > 0 {
			now = strings.Join(d.display.fields, ", ")
		}
		return d.tell(kit, echo, "The status line says "+now+". It can say "+strings.Join(known, ", ")+".", wm.Info)
	}
	value, _ := yaml.Marshal(fields)
	return d.keepDisplay(kit, echo, "The status line says "+strings.Join(fields, ", ")+".", written{agentconfig.StatusFields, string(value)})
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
				return d.tell(kit, echo, "The battery on the status line is "+state+". "+batteryWords(read, has), level)
			}
		})
	}
	next, ok := toggle.Flag(argument, d.display.battery)
	if !ok {
		return d.tell(kit, echo, "Usage: /battery [on|off|status].", wm.Warn)
	}
	return d.keepDisplay(kit, echo, "The battery on the status line is "+onOff(next)+".", written{agentconfig.Battery, strconv.FormatBool(next)})
}

func (d *desk) turnDensity(kit *tui.Kit, echo, argument string) tea.Cmd {
	next, ok := toggle.Density(argument, cmp.Or(d.display.density, toggle.DensityComfortable))
	if !ok {
		return d.tell(kit, echo, "Usage: /density ["+strings.Join(toggle.Densities, "|")+"|on|off|toggle].", wm.Warn)
	}
	return d.keepDisplay(kit, echo, "Density is "+next+".", written{agentconfig.Density, strconv.Quote(next)})
}

// /detail: says the detail level, or sets it for every chat with its tool lines and how reasoning shows, or with --session for the chat in
// hand alone, which keeps it until it closes
func (d *desk) turnDetail(kit *tui.Kit, echo, argument string) tea.Cmd {
	level, session, ok := toggle.Detail(argument)
	usage := "Usage: /detail [" + strings.Join(toggle.Details, "|") + "] [" + toggle.SessionScope + "]."
	if !ok {
		return d.tell(kit, echo, usage, wm.Warn)
	}
	c, inHand := kit.Focused().(*chat)
	if session && !inHand {
		return d.tell(kit, echo, "No chat is in hand, so --session has nothing to keep the level to.", wm.Warn)
	}
	if level == "" {
		said := "Detail level: " + cmp.Or(d.display.detail, toggle.DetailNormal) + "."
		if own, kept := d.display.own[c]; inHand && kept {
			said = "Detail level of this chat: " + own + ". Every other chat's is " + cmp.Or(d.display.detail, toggle.DetailNormal) + "."
		}
		return d.tell(kit, echo, said, wm.Info)
	}
	if session {
		if d.display.own == nil {
			d.display.own = map[*chat]string{}
		}
		d.display.own[c] = level
		c.detailed(level)
		return d.tell(kit, echo, "Detail level of this chat is "+level+".", wm.Success)
	}
	preset, _ := toggle.Of(level)
	if inHand {
		delete(d.display.own, c)
	}
	return d.keepDisplay(kit, echo, "Detail level is "+level+".", written{agentconfig.Detail, strconv.Quote(level)},
		written{agentconfig.ToolProgress, strconv.Quote(preset.Progress)}, written{agentconfig.Thinking, strconv.Quote(preset.Reasoning)})
}

// /verbose: which tool calls get a line, going on to the next with no word, as alpha's; the level of the window becomes custom unless the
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
		toggle.ProgressAll: "Every tool call gets a line.", toggle.ProgressVerbose: "Every tool call gets a line, open, with what it was given and answered."}[next]
	return d.keepDisplay(kit, echo, said, written{agentconfig.ToolProgress, strconv.Quote(next)},
		written{agentconfig.Detail, strconv.Quote(toggle.Level(parts))})
}
