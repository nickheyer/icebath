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
	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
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

// displaying stores terminal-wide transcript and status display settings.
type displaying struct {
	timestamps bool
	density    string
	detail     string
	progress   string
	// Status bar placement and visible fact fields.
	at     string
	fields []string
	// Settings change counter and active clock generation (clocking == ticks+1 when running).
	ticks, clocking int
	// Battery indicator state and polling counter.
	battery bool
	power   proc.Battery
	powered bool
	polls   int
	// Part folding, full reasoning toggle, and strftime timestamp format.
	folds    string
	sections map[string]string
	full     bool
	format   string
	// Terminal window title and status reporting flags.
	titled, stated bool
	// Whether a tip is shown when a new session starts (app.window.tips).
	tips bool
	// Whether focus view is on, and the tool line mode turning it off restores (focus.go).
	focus bool
	saved string
}

// displayLook caches transcript-affecting display options for redraw comparisons.
type displayLook struct {
	timestamps, full          bool
	density, progress, format string
}

// fold returns the initial fold state for a transcript part.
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

// refolded resets tool and subagent folds to their defaults and triggers a redraw.
func (c *chat) refolded() {
	c.expanded = c.fold(agentconfig.PartTools) == display.FoldOpen
	c.refold(":call", ":result", "spawn")
}

// reasoned renders reasoning lines, collapsing long blocks unless full reasoning is enabled.
func (d *drawer) reasoned(id string, lines []string) {
	c := d.c
	if c.desk.display.full || len(lines) <= preview {
		d.layIndented(lines)
		return
	}
	more := id + ":more"
	if c.open(more, false) {
		d.layIndented(lines)
		d.foldText("Show less", more, true)
		return
	}
	d.layIndented(lines[:preview])
	d.foldText(strconv.Itoa(len(lines)-preview)+" more lines", more, false)
}

// batteryEvery is the polling interval for battery status when enabled.
const batteryEvery = 30 * time.Second

// displayed returns the current displayLook for this window.
func (c *chat) displayed() displayLook {
	return displayLook{timestamps: c.desk.display.timestamps, density: c.desk.display.density, progress: c.toolLines(),
		full: c.desk.display.full, format: c.desk.display.format}
}

// toolLines returns the effective tool progress mode for this window.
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

// verbose reports whether tool calls render expanded with input and output.
func (c *chat) verbose() bool { return c.toolLines() == display.ProgressVerbose }

// shows reports whether tool call k in entry e should render a line.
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

// roomy reports whether comfortable spacing separates blocks inside a part.
func (d *drawer) roomy() bool {
	return cmp.Or(d.c.desk.display.density, display.DensityComfortable) == display.DensityComfortable
}

// spaced reports whether spacing separates transcript parts.
func (c *chat) spaced() bool { return c.desk.display.density != display.DensityDense }

// stamp prepends a formatted timestamp row above user and assistant messages when enabled.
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
				stamped = append(stamped, row{text: text, lead: led(d.span())})
			}
			d.rows = append(stamped, d.rows[k:]...)
			return
		}
	}
}

// detailed applies a preset detail level to reasoning and tool fold states.
func (c *chat) detailed(level string) {
	preset, ok := display.Preset(level)
	if !ok {
		return
	}
	c.thinking = preset.Reasoning
	c.refold(":thinking")
	c.refolded()
}

// adopt initializes a new window with the terminal's detail level and fold settings.
func (d *desk) adopt(c *chat) {
	if preset, ok := display.Preset(d.display.detail); ok {
		c.thinking = preset.Reasoning
	}
	c.expanded = c.fold(agentconfig.PartTools) == display.FoldOpen
}

// displayFollows returns setting-change handlers for Session display options.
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
		agentconfig.FocusView: func(kit *tui.Kit, value string) tea.Cmd {
			d.display.focus = app.On(value)
			d.at(kit).restatus()
			return nil
		},
		agentconfig.FocusSaved: func(_ *tui.Kit, value string) tea.Cmd {
			d.display.saved = display.ProgressOf(word(value), display.ProgressAll)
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
			// Move facts between the top bar and windows, triggering redraws.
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
		appconfig.Tips:            func(_ *tui.Kit, value string) tea.Cmd { d.display.tips = app.On(value); return nil },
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
			// Clear battery facts immediately when disabled. Poll asynchronously when enabled.
			if !d.display.battery {
				return d.at(kit).refacted()
			}
			return d.at(kit).readBattery(d.display.polls)
		},
	}
}

// readBattery polls battery status off the UI thread on batteryEvery intervals.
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

// refacted redraws the top bar and affected windows after a fact changes.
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

// factsChanged redraws a window's content or frame when its facts update.
func (c *chat) factsChanged() tea.Cmd {
	if c.panel != nil || c.factsIn() {
		return c.kit.WM.Touch(c)
	}
	if facts, _ := c.ownFacts(); len(facts) > 0 {
		c.kit.WM.Redraw()
	}
	return nil
}

// batteryText formats the battery icon, charge percentage, and low-charge label for the status line.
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

// batteryStyle returns the status bar segment style for the current battery state.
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

// batteryWords formats a sentence describing the current battery status for /battery status.
func batteryWords(b proc.Battery, has bool) string {
	if !has {
		return "No readable battery detected."
	}
	charge := ""
	if b.Percent >= 0 {
		charge = " at " + strconv.Itoa(b.Percent) + "%"
	}
	var said string
	switch {
	case b.Draining && b.Left > 0:
		said = "On battery" + charge + ", " + strs.Rounded(b.Left) + " remaining."
	case b.Draining:
		said = "On battery" + charge + "."
	case b.Charging:
		said = "Plugged in and charging" + charge + "."
	case b.Plugged:
		said = "Plugged in" + charge + "."
	case charge != "":
		said = "Battery" + charge + "."
	default:
		said = "Battery charge unknown."
	}
	if b.Saver {
		said += " Power saver mode active."
	}
	return said
}

// maskedTitle returns the session title with profile secrets redacted.
func (c *chat) maskedTitle() string {
	return redact.Text(cmp.Or(c.on(), c.desk.here), c.Title(), redact.Mode{Force: true})
}

// terminalTitle formats the terminal window title with status icon, masked title, model, and project.
func (c *chat) terminalTitle() string {
	mark := "◇"
	switch {
	case len(c.log.approvals) > 0 || c.log.questions != nil:
		mark = "⚠"
	case c.log.busy:
		mark = "⏳"
	}
	// Sanitize model and project strings from session state.
	state := c.log.state
	return tty.Title(mark, c.maskedTitle(), safeLine(state.GetModel()), safeLine(state.GetProject()))
}

// terminal updates the terminal window title and status indicator from the front session.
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

// restate reports the front session state via the Program Status Protocol.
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

// fact represents a status line item with its field name, text, style, and detail description.
type fact struct {
	field, text string
	style       wm.SegmentStyle
	about       string
}

// says reports whether any of fields is enabled in Status facts.
func (d *desk) says(fields ...string) bool {
	for _, field := range fields {
		if slices.Contains(d.display.fields, field) {
			return true
		}
	}
	return false
}

// facts builds and caches the ordered list of status facts for this session.
func (c *chat) facts() []fact {
	d := c.desk
	now := time.Now()
	key := factsKey{state: c.log.state, busy: c.log.busy, aside: len(c.composer.PutAside()), stashing: c.composer.Stashing(),
		battery: d.batteryText(), clock: c.timeText(now), ticks: d.display.ticks, focus: d.display.focus, accounts: c.accounts, profile: c.on(),
		look: c.kit.Env.Theme.ID(), fast: c.fastNow(), cache: cacheWords(c.log.state.GetPromptCache(), now)}
	if c.factsSaid.ok && c.factsSaid.key == key {
		return c.factsSaid.facts
	}
	state := c.log.state
	var out []fact
	// Sanitize session-derived fact text and detail descriptions.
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
	// Format model, provider, routing source, and one-shot overrides.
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
	// Render context usage as percentage, token counts, or both according to Status facts.
	share := d.says(agentconfig.FieldContext, agentconfig.FieldContextShare)
	tokens := d.says(agentconfig.FieldContext, agentconfig.FieldContextTokens)
	if text, style := contextDial(state, share, tokens); text != "" {
		out = append(out, fact{field: agentconfig.FieldContext, text: safeLine(text), style: style, about: safeLine(contextAbout(state))})
	}
	if cost := state.GetCost(); cost > 0 {
		add(agentconfig.FieldCost, money(cost))
	}
	add(agentconfig.FieldDuration, key.clock)
	// Format reasoning effort and indicate model-specific overrides.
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
	// Format response speed tier and active fast windows.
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
	// Highlight skipped approvals, and display any session-specific approval mode override.
	if state.GetYolo() {
		styled(agentconfig.FieldApprovals, "auto-approve", wm.Bad)
	} else if badge := approvalsconfig.ModeBadge(state.GetApprovalMode()); badge != "" {
		add(agentconfig.FieldApprovals, strings.ToLower(badge))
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
	// Style prompt cache status according to hit rate and cache warmth.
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
	// Show latency and token rate from the last completed reply.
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
	// Focus view shows its badge whatever fields are chosen, since it hides tool lines (focus.go).
	if key.focus {
		out = append(out, fact{field: agentconfig.FocusView, text: toggle.FocusBadge, style: wm.Dim})
	}
	c.factsSaid = saidFacts{ok: true, key: key, facts: out}
	return out
}

// factsKey captures all inputs that determine the cached facts list.
type factsKey struct {
	state          *agentv1.State
	busy, stashing bool
	aside          int
	battery, clock string
	// Whether focus view is on, which shows its badge.
	focus    bool
	ticks    int
	accounts int32
	profile  string
	look     theme.ID
	fast     bool
	cache    string
}

// cacheWords formats the prompt cache state and remaining TTL.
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

// cacheAbout formats detail metadata explaining prompt cache retention, timing, and learned rules.
func cacheAbout(cache *agentv1.PromptCache, known bool) string {
	if !known {
		return ""
	}
	var parts []string
	if tier := strings.TrimSpace(cache.GetTier()); tier != "" {
		retained := "retained " + tier
		switch promptcache.Confidence(cache.GetConfidence()) {
		case promptcache.Proven:
			retained += " confirmed by provider"
		case promptcache.Declared:
			retained += " requested"
		case promptcache.Assumed:
			retained += " estimated"
		}
		if cache.GetTierPending() {
			retained += ", then 1h after the first pause over 5 minutes"
		}
		parts = append(parts, retained)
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
		parts = append(parts, "this route re-sends the full prompt on every hit")
	case promptcache.RuleShortLived:
		parts = append(parts, "this route expires its cache too quickly to stay warm")
	default:
		parts = append(parts, "learned for this route: "+learned)
	}
	if cache.GetWarmingOff() {
		parts = append(parts, "keep-alives stopped after they missed the cache")
	}
	return strings.Join(parts, " · ")
}

// servedModel formats the requested and served model names when they differ.
func servedModel(state *agentv1.State) string {
	model := state.GetModel()
	asked, served := cmp.Or(state.GetRequestedModel(), model), cmp.Or(state.GetServedModel(), model)
	if asked == "" || served == "" || asked == served {
		return model
	}
	return asked + " → " + served
}

// Context size source identifiers matching State.context_source.
const (
	sizedByProvider     = "provider_usage"
	sizedByProviderPlus = "provider_usage_plus_estimate"
	sizedHere           = "local_estimate"
)

// contextAbout formats detail metadata describing how context usage and limits were determined.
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

// saidFacts caches the built facts and their styled top-edge strings.
type saidFacts struct {
	ok    bool
	key   factsKey
	facts []fact
	line  []string
}

// fastNow reports whether a fast-speed window is currently active.
func (c *chat) fastNow() bool {
	until := c.log.state.GetFastUntil()
	return until != nil && until.AsTime().After(time.Now())
}

// lineFacts returns the cached facts styled for the window border.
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

// paint styles a fact according to its segment style.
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

// timeText formats the elapsed duration since the session started.
func (c *chat) timeText(now time.Time) string {
	started, known := knownTime(c.log.state.GetStarted())
	if !known {
		return ""
	}
	return render.Clock(now.Sub(started))
}

// clock starts a 1-second ticker to keep displayed session durations updated.
func (d *desk) clock(tick int) tea.Cmd {
	if tick != d.display.ticks || d.display.clocking == tick+1 || !d.timed() {
		return nil
	}
	d.display.clocking = tick + 1
	return d.ticked(tick)
}

// timed reports whether any view displays session duration.
func (d *desk) timed() bool {
	if !d.says(agentconfig.FieldDuration) {
		return false
	}
	if cmp.Or(d.display.at, display.StatusBottom) != display.StatusOff {
		return true
	}
	return slices.ContainsFunc(d.chats, func(c *chat) bool { return c.panel != nil })
}

// ticked advances the 1-second session duration timer.
func (d *desk) ticked(tick int) tea.Cmd {
	return tui.After(d.kit.Env.Ctx, time.Second, func() tea.Cmd {
		if tick != d.display.ticks || !d.timed() {
			if d.display.clocking == tick+1 {
				d.display.clocking = 0
			}
			return nil
		}
		cmds := []tea.Cmd{d.ticked(tick)}
		// Skip clock redraws while a modal overlay is open so cursor blink is uninterrupted.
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

// Footer returns the owner notice and Clone button for read-only windows.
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

// Line returns the top-border activity and facts line for the window.
func (c *chat) Line() wm.Line {
	_, painted := c.ownFacts()
	return wm.Line{Doing: c.doing(), Facts: painted, Action: "session.facts"}
}

// ownFacts returns the facts displayed on this window rather than the top bar.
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

// factKey returns the status bar segment key for a fact field.
func factKey(field string) string { return "fact:" + field }

// factsInside caches inline fact block layout and height reservations.
type factsInside struct {
	// Maximum row height reserved per width, current settings generation, and rendered screen coordinates.
	rows      map[int]int
	ticks     int
	width     int
	at, shown int
	// Cached fact lines and layout inputs.
	drawn struct {
		ok    bool
		width int
		look  theme.ID
		said  string
		lines []string
	}
}

// FactsInside reserves inline content rows when facts overflow the window border.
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

// factsIn reports whether facts currently render inside the window content.
func (c *chat) factsIn() bool { return c.inside.rows[c.inside.width] > 0 }

// factsBlock returns inline fact rows when facts overflow the border, or nil.
func (c *chat) factsBlock(w int) []string {
	k := &c.inside
	if !c.factsIn() {
		return nil
	}
	lines := c.factLines(w)
	k.rows[k.width] = len(lines)
	return lines
}

// factLines wraps and styles inline fact items to fit width w.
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

// lineSep separates inline facts on the same row.
const lineSep = " · "

// onFacts reports whether window row y lies within the inline facts block.
func (c *chat) onFacts(y int) bool {
	return c.inside.at >= 0 && c.inside.shown > 0 && y >= c.inside.at && y < c.inside.at+c.inside.shown
}

// doing formats the window activity string (status, output tokens, subagents, and voice).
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

// restated refreshes the window and top bar after an async fact update.
func (c *chat) restated() tea.Cmd {
	if c.desk.front == c && c.desk.display.at == display.StatusTop {
		c.desk.restatus()
	}
	return c.kit.WM.Touch(c)
}

// fastClosing schedules a redraw when the active fast-speed window expires.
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
		// Ignore if a newer state updated the deadline.
		if !c.log.state.GetFastUntil().AsTime().Equal(at) {
			return nil
		}
		return c.restated()
	})
}

// countAccounts fetches the provider's account count to decide whether to show the account fact.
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

// preview fetches initial session defaults for an empty draft window so its facts appear immediately.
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

// toggleFacts opens or closes the session facts panel.
func (c *chat) toggleFacts() tea.Cmd {
	if c.panel != nil {
		panel := c.panel
		c.panel = nil
		return c.kit.WM.DismissCard(panel)
	}
	c.panel = &factsSheet{chat: c}
	// Run the clock while the panel is open so elapsed time stays live.
	return tea.Batch(c.kit.WM.Attach(c, c.panel), c.desk.clock(c.desk.display.ticks), c.panel.readFiles())
}

// readFiles fetches prompt context file statuses for the open facts panel.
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

// fileRows formats context file statuses as fact items for the panel.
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

// factsContext is the keymap context for the facts panel.
const factsContext = "agent.facts"

// factsSheet displays full session activity, facts, and context files in a scrollable panel.
type factsSheet struct {
	chat *chat
	// Cached layout inputs and rendered rows.
	made  bool
	width int
	look  theme.ID
	doing string
	facts factsKey
	rows  []string
	// Latest loaded context files and version counters.
	files       []*agentv1.ContextFile
	read, shown int
	// Scroll state for the facts panel.
	scroll sheetScroll
}

func (f *factsSheet) Title() string      { return "Session" }
func (f *factsSheet) Key() string        { return f.chat.key + ":facts" }
func (f *factsSheet) Init() tea.Cmd      { return nil }
func (f *factsSheet) Contexts() []string { return []string{factsContext} }
func (f *factsSheet) ClosesItself() bool { return true }

func (f *factsSheet) FitIn(w, h int) (int, int) { return w, min(len(f.lines(w)), h) }

// Grabs reports whether (x, y) is on the scrollbar thumb.
func (f *factsSheet) Grabs(x, y int) bool { return f.scroll.scroll.Grabs(x, y) }

// Hover updates scrollbar hover state and reports whether it changed.
func (f *factsSheet) Hover(x, y int) bool { return f.scroll.hover(x, y) }

// View renders visible panel rows beside a scrollbar.
func (f *factsSheet) View(w, h int) string {
	return f.scroll.view(f.lines(w), nil, -1, w, h, f.chat.kit.Env.Theme)
}

// lines renders and caches wrapped activity, facts, and context file rows.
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
	// Wrap plain text per fact and tint each wrapped line so color persists across wraps.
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

// statusDials adds the focused session's facts to the top status bar.
func (d *desk) statusDials(status *wm.Status) {
	if d.display.at != display.StatusTop || d.front == nil {
		return
	}
	facts := d.front.facts()
	for i := len(facts) - 1; i >= 0; i-- {
		// Omit the session profile dial when it matches the active terminal profile.
		if facts[i].field == agentconfig.FieldProfile && facts[i].text == "@"+d.here {
			continue
		}
		status.Dials = append(status.Dials, wm.Segment{Text: facts[i].text, Style: cmp.Or(facts[i].style, wm.Dim), Key: factKey(facts[i].field),
			Action: "session.facts"})
	}
}

// tell displays a status toast without injecting messages into the transcript.
func (d *desk) tell(kit *tui.Kit, _, said string, level wm.Level) tea.Cmd {
	return kit.WM.Toast(said, level, wm.DefaultToastTTL)
}

// written pairs a config key with its YAML-encoded value.
type written struct{ key, value string }

// keepDisplay saves display settings sequentially, notifies windows, and shows a toast.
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
				return tea.Batch(append(cmds, d.tell(kit, echo, "Could not save change. "+strs.Full(lang.Reason(err)), wm.Error))...)
			}
			return tea.Batch(append(cmds, d.tell(kit, echo, said, wm.Success))...)
		}
	})
}

// onOff formats a boolean as "on" or "off".
func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// switches defines display slash commands (/timestamps, /statusbar, /battery, /density, /detail, /verbose).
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
			"["+strings.Join(display.StatusWords, "|")+"] [fields <fact,...>|fields all]", []string{"statusbar", "sb"}, (*desk).turnStatusBar),
		screen("battery", "Battery", "Show the battery charge with the session facts", "[on|off|status]", []string{"battery"},
			(*desk).turnBattery),
		screen("density", "Density", "Leave more or less room between the parts of a session",
			"["+strings.Join(display.Densities, "|")+"|on|off|toggle]", []string{"density"}, (*desk).turnDensity),
		screen("detail", "Detail level", "Show more or less of the agent's tool work and reasoning",
			"["+strings.Join(display.Details, "|")+"] ["+display.SessionScope+"]", []string{"detail", "details"}, (*desk).turnDetail),
		screen("verbose", "Tool lines", "Choose which tool calls get a line",
			"["+strings.Join(display.Progresses, "|")+"|"+display.FocusWord+" ["+strings.Join(display.FocusWords, "|")+"]|status]", []string{"verbose"},
			(*desk).turnProgress),
	}
}

func (d *desk) turnTimestamps(kit *tui.Kit, echo, argument string) tea.Cmd {
	if strings.EqualFold(argument, "status") {
		return d.tell(kit, echo, "Timestamps are "+onOff(d.display.timestamps)+".", wm.Info)
	}
	next, ok := display.Flag(argument, d.display.timestamps)
	if !ok {
		return d.tell(kit, echo, "Usage: /timestamps [on|off|status].", wm.Warn)
	}
	return d.keepDisplay(kit, echo, "Timestamps are "+onOff(next)+".", written{agentconfig.Timestamps, strconv.FormatBool(next)})
}

// turnStatusBar handles /statusbar placement and field filtering.
func (d *desk) turnStatusBar(kit *tui.Kit, echo, argument string) tea.Cmd {
	if rest, ok := strings.CutPrefix(argument, "fields"); ok && (rest == "" || rest[0] == ' ') {
		return d.turnFields(kit, echo, strings.TrimSpace(rest))
	}
	next, ok := display.StatusBar(argument, cmp.Or(d.display.at, display.StatusBottom))
	if !ok {
		return d.tell(kit, echo, "Usage: /statusbar ["+strings.Join(display.StatusWords, "|")+"] or /statusbar fields <fact,...|all>.", wm.Warn)
	}
	said := map[string]string{display.StatusTop: "Session facts show on the bar, and in the focused window when the bar is full.",
		display.StatusBottom: "Session facts show on each window's border, and above the prompt when the border is full.",
		display.StatusOff:    "Session facts show only in the facts panel."}[next]
	return d.keepDisplay(kit, echo, said, written{agentconfig.StatusBar, strconv.Quote(next)})
}

// turnFields handles /statusbar fields to list or set displayed fact fields.
func (d *desk) turnFields(kit *tui.Kit, echo, named string) tea.Cmd {
	known := agentconfig.FieldNames()
	if strings.EqualFold(named, "all") {
		every, _ := yaml.Marshal(known)
		return d.keepDisplay(kit, echo, "Showing all session facts.", written{agentconfig.StatusFields, string(every)})
	}
	// Deduplicate fields while preserving order.
	var fields []string
	for _, field := range strings.FieldsFunc(strings.ToLower(named), func(r rune) bool { return r == ',' || r == ' ' }) {
		if !slices.Contains(known, field) {
			return d.tell(kit, echo, "Unknown fact "+field+". Available facts: "+strings.Join(known, ", ")+".", wm.Warn)
		}
		if !slices.Contains(fields, field) {
			fields = append(fields, field)
		}
	}
	if len(fields) == 0 {
		if len(d.display.fields) == 0 {
			return d.tell(kit, echo, "No facts shown. Available facts: "+strings.Join(known, ", ")+".", wm.Info)
		}
		return d.tell(kit, echo, "Showing "+strings.Join(d.display.fields, ", ")+". Available facts: "+strings.Join(known, ", ")+".", wm.Info)
	}
	value, _ := yaml.Marshal(fields)
	return d.keepDisplay(kit, echo, "Showing "+strings.Join(fields, ", ")+".", written{agentconfig.StatusFields, string(value)})
}

// turnBattery handles /battery status and toggle subcommands.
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
	next, ok := display.Flag(argument, d.display.battery)
	if !ok {
		return d.tell(kit, echo, "Usage: /battery [on|off|status].", wm.Warn)
	}
	return d.keepDisplay(kit, echo, "The battery fact is "+onOff(next)+".", written{agentconfig.Battery, strconv.FormatBool(next)})
}

func (d *desk) turnDensity(kit *tui.Kit, echo, argument string) tea.Cmd {
	next, ok := display.Density(argument, cmp.Or(d.display.density, display.DensityComfortable))
	if !ok {
		return d.tell(kit, echo, "Usage: /density ["+strings.Join(display.Densities, "|")+"|on|off|toggle].", wm.Warn)
	}
	return d.keepDisplay(kit, echo, "Density is "+next+".", written{agentconfig.Density, strconv.Quote(next)})
}

// turnDetail handles /detail to report or update terminal-wide or session-scoped detail levels for the focused window.
func (d *desk) turnDetail(kit *tui.Kit, echo, argument string) tea.Cmd {
	c, _ := kit.Focused().(*chat)
	return d.detailFor(kit, c, echo, argument)
}

// detailFor handles /detail for window c, or for no window when c is nil: a detail level for one session is kept for c.
func (d *desk) detailFor(kit *tui.Kit, c *chat, echo, argument string) tea.Cmd {
	level, session, ok := display.Detail(argument)
	usage := "Usage: /detail [" + strings.Join(display.Details, "|") + "] [" + display.SessionScope + "]."
	if !ok {
		return d.tell(kit, echo, usage, wm.Warn)
	}
	inHand := c != nil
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

// turnProgress handles /verbose to report, cycle, or set tool call line verbosity.
func (d *desk) turnProgress(kit *tui.Kit, echo, argument string) tea.Cmd {
	now := cmp.Or(d.display.progress, display.ProgressAll)
	if preset, ok := display.Preset(d.display.detail); ok {
		now = preset.Progress
	}
	if word, rest, _ := strings.Cut(strings.TrimSpace(argument), " "); strings.EqualFold(word, display.FocusWord) {
		return d.focusView(kit, echo, now, rest)
	}
	// Status words report the tool line mode as the server's /verbose does, with the mode focus view restores while it is on.
	if word := strings.ToLower(strings.TrimSpace(argument)); word == "status" || word == "show" {
		if d.display.focus {
			return d.tell(kit, echo, display.FocusSaid(true, display.ProgressOf(cmp.Or(d.display.saved, now), display.ProgressAll)), wm.Info)
		}
		return d.tell(kit, echo, "Tool lines: "+now+".", wm.Info)
	}
	next, ok := display.Progress(argument, now)
	if !ok {
		return d.tell(kit, echo, "Usage: /verbose ["+strings.Join(display.Progresses, "|")+"|"+display.FocusWord+"|status].", wm.Warn)
	}
	parts := display.Parts{Progress: next, Reasoning: agentconfig.ThinkingFolded}
	if c, ok := kit.Focused().(*chat); ok {
		parts.Reasoning, parts.Open = c.thinking, c.expanded
	}
	said := map[string]string{display.ProgressOff: "No tool calls get a line.", display.ProgressNew: "A tool call gets a line when the tool changes.",
		display.ProgressAll: "Every tool call gets a line.", display.ProgressVerbose: "Every tool call gets an expanded line with its input and output."}[next]
	writes := []written{{agentconfig.ToolProgress, strconv.Quote(next)}, {agentconfig.Detail, strconv.Quote(display.Level(parts))}}
	// Choosing a tool line mode while focus view is on releases it.
	if d.display.focus {
		writes = append(writes, written{agentconfig.FocusView, "false"})
	}
	return d.keepDisplay(kit, echo, said, writes...)
}
