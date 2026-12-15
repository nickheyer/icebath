// Package app provides the Approvals settings page and /approvals command.
package app

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	approvalsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/approvals/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/approvals/v1/approvalsv1connect"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the Approvals screen name.
const Screen = "approvals"

// patternHelp explains allowed-command syntax below input fields.
const patternHelp = "An exact command or glob pattern (* matches any text).\nCommands chained with && or semicolons never match."

// Action rows: allow a command, allow an action kind, suggest commands, check a command.
const (
	actCommand = "command"
	actKind    = "kind"
	actSuggest = "suggest"
	actCheck   = "check"
)

// allowedHeading is the heading over the allowlist.
const allowedHeading = "Allowed"

// List columns: setting rows use all columns; allowlist and action kind entries use the first column.
var entryColumns = []render.Column{{}, {}, {Flex: 1}}

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := approvalsv1connect.NewApprovalsServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	backends := terminalv1connect.NewBackendServiceClient(conn)
	return []tui.Screen{
		{
			ID:    Screen,
			Group: tui.GroupSafety,
			Order: 10,
			Title: "Approvals",
			Short: "Configure command approvals",
			Usage: "[@profile] [command|kind|suggest|check]",
			Area:  approvalsconfig.Key,
			Open: func(kit *tui.Kit, argument string) tea.Cmd {
				name, target := profile.Split(argument)
				p := &page{kit: kit, service: service, settings: settings, backends: backends, profile: name, session: session(kit)}
				return p.open(strings.ToLower(strings.TrimSpace(target)))
			},
			Pages: func(kit *tui.Kit, name string) []tui.Page {
				head := kit.Remembered(rememberKey(kit, Screen, name), func() []tui.Page {
					listed, err := service.List(kit.Env.Ctx, &approvalsv1.ListRequest{Profile: name})
					if err != nil {
						return nil
					}
					words := strings.TrimSpace("allowlist allowed commands " + strings.Join(listed.GetAllowed(), " "))
					return []tui.Page{{Title: allowedHeading, About: "Commands and kinds of action that run without asking", Words: words}}
				})
				if len(head) == 0 {
					head = []tui.Page{{Title: allowedHeading, About: "Commands and kinds of action that run without asking", Words: "allowlist allowed commands"}}
				}
				return append(head,
					tui.Page{Title: "Command", About: "Allow a command or pattern without approval", Argument: actCommand},
					tui.Page{Title: "Kind", About: "Allow an entire risky action kind without approval", Argument: actKind},
					tui.Page{Title: "Suggest", About: "Commands you approved often that can be allowlisted", Argument: actSuggest},
					tui.Page{Title: "Check", About: "Check how rules evaluate a command without running it", Argument: actCheck},
				)
			},
		},
		{
			ID:    Screen + ".command",
			Short: "Configure approval for risky commands",
			Slash: []string{"approvals"},
			Usage: "[manual|smart|off|default] [--session]",
			Open:  func(kit *tui.Kit, argument string) tea.Cmd { return command(kit, service, argument) },
		},
	}
}

// rememberKey builds a profile-scoped Remembered cache key, resolving the active profile when name is empty.
func rememberKey(kit *tui.Kit, prefix, name string) string {
	if name == "" && kit != nil && kit.Env != nil && kit.Env.Settings != nil {
		raw := kit.Env.Settings()[profileconfig.Active]
		if unquoted, err := strconv.Unquote(raw); err == nil {
			name = unquoted
		} else {
			name = raw
		}
	}
	return prefix + ":" + name
}

// session returns the focused session, or "" when the focused window has no session.
func session(kit *tui.Kit) string {
	if shown, ok := kit.Focused().(tui.Sessioned); ok {
		return shown.Session()
	}
	return ""
}

// command handles /approvals: opening the page, updating Mode, or setting per-session approval overrides.
func command(kit *tui.Kit, service approvalsv1connect.ApprovalsServiceClient, argument string) tea.Cmd {
	name, rest := profile.Split(argument)
	mode, chat, clearMode := "", false, false
	for _, word := range strings.Fields(strings.ToLower(rest)) {
		switch word {
		case "--session":
			chat = true
		case approvalsconfig.Manual, approvalsconfig.Smart, approvalsconfig.Off:
			mode = word
		case "default", "inherit", "reset":
			clearMode = true
		default:
			return kit.WM.Toast(word+" is not a valid approval mode. Use manual, smart, off, or default, and --session to update only "+
				"this session.", wm.Warn, wm.DefaultToastTTL)
		}
	}
	if clearMode && mode != "" {
		return kit.WM.Toast("Use manual, smart, off, or default, and --session to update only this session.", wm.Warn,
			wm.DefaultToastTTL)
	}
	say := func(note string, err error) tea.Cmd {
		if err != nil {
			return kit.WM.Toast(lang.Reason(err), wm.Error, wm.DefaultToastTTL)
		}
		return kit.WM.Toast(note, wm.Success, wm.DefaultToastTTL)
	}
	switch {
	case !chat && mode == "" && !clearMode:
		return kit.Open(Screen, profile.Join(name, ""))
	case !chat:
		// Without --session the word default takes the profile back to the default mode.
		asked := mode
		if clearMode {
			asked = "default"
		}
		return tui.Async(func() func() tea.Cmd {
			response, err := service.Mode(kit.Env.Ctx, &approvalsv1.ModeRequest{Profile: name, Mode: asked})
			return func() tea.Cmd { return say(response.GetNote(), err) }
		})
	}
	id := session(kit)
	return tui.Async(func() func() tea.Cmd {
		on := mode == approvalsconfig.Off
		var note string
		var err error
		if !clearMode && mode == "" && id != "" {
			var listed *approvalsv1.ListResponse
			if listed, err = service.List(kit.Env.Ctx, &approvalsv1.ListRequest{Profile: name, Session: id}); err == nil {
				on = !listed.GetSkipped()
			}
		}
		if err == nil {
			var response *approvalsv1.SkipResponse
			response, err = service.Skip(kit.Env.Ctx, &approvalsv1.SkipRequest{Session: id, On: on, Profile: name, Mode: mode})
			note = response.GetNote()
		}
		return func() tea.Cmd { return say(note, err) }
	})
}

// page manages the Approvals settings page state for one profile.
type page struct {
	kit      *tui.Kit
	service  approvalsv1connect.ApprovalsServiceClient
	settings configv1connect.ConfigServiceClient
	// backends lists available execution environments for the command check form.
	backends terminalv1connect.BackendServiceClient
	// profile targets this page; empty uses the active profile.
	profile string
	// session identifies the session that opened the page, if any.
	session string
	hub     *cards.Hub
	root    *cards.List
	options *configapp.Rows
	views   cards.Watched
	listed  *approvalsv1.ListResponse
	loaded  bool
	err     error
	// asked tracks requests started, heard tracks the latest completed request, and told is the active hub request (0 when idle).
	asked, heard, told uint64
	// note holds the active busy status token until told completes.
	note int
}

// row represents one Approvals list entry (setting, session switch, allowlist item, action link, or advanced options).
type row struct {
	setting  *configv1.Setting
	skip     bool
	entry    *approvalsv1.Entry
	act      string
	advanced bool
	cells    []string
}

// open builds the main Approvals list view and opens any initial deep-link target once loaded.
func (p *page) open(target string) tea.Cmd {
	t := p.kit.Env.Theme
	var shown []row
	p.root = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Approvals",
		Glyph:   t.Glyphs.Settings,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: entryColumns,
		Rows: func() [][]string {
			shown = p.rows()
			cells := make([][]string, len(shown))
			for i, r := range shown {
				cells[i] = p.cells(r)
			}
			return cells
		},
		Group:  func(i int) string { return group(shown[i]) },
		Detail: func(i int) []string { return p.detail(shown[i]) },
		Facts:  func(i int) []render.Fact { return p.facts(shown[i]) },
		Empty:  func() string { return tui.Waiting(p.loaded, p.err, "") },
		Free:   map[string]bool{"hub.add": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return []wm.Hint{{Action: "hub.add", Label: "allow"}}
			}
			return p.hints(shown[i])
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd { return p.use(l, shown[i]) },
			"hub.add": func(*cards.List, int) tea.Cmd { return p.allowCommand() },
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				switch r := shown[i]; {
				case r.skip && p.sessionMode() != "" && !p.listed.GetLaunched():
					return p.setSessionMode("", false)
				case r.entry != nil:
					return p.disallow(l, r.entry)
				case r.setting != nil:
					return p.options.Reset(l, r.setting)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return p.again() },
		},
	})
	p.root.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.root)
	p.hub = hub
	p.options = configapp.NewRows(p.kit, hub, p.settings, p.profile)
	p.watch(p.root)
	return tea.Batch(cmd, p.load(func() tea.Cmd { return p.reach(target) }))
}

// rows returns the first view's rows.
func (p *page) rows() []row {
	if !p.loaded || p.err != nil {
		return nil
	}
	everyday, rare := p.options.Section(approvalsconfig.Key)
	var rows []row
	for _, setting := range everyday {
		if setting.GetKey() == approvalsconfig.Mode {
			rows = append(rows, row{setting: setting})
		}
	}
	if p.session != "" {
		rows = append(rows, row{skip: true})
	}
	for _, entry := range p.listed.GetEntries() {
		rows = append(rows, row{entry: entry})
	}
	rows = append(rows, row{act: actCommand}, row{act: actKind}, row{act: actSuggest})
	checked := false
	for _, setting := range everyday {
		switch setting.GetKey() {
		case approvalsconfig.Mode:
		case approvalsconfig.Deny:
			rows = append(rows, row{setting: setting}, row{act: actCheck})
			checked = true
		default:
			rows = append(rows, row{setting: setting})
		}
	}
	if !checked {
		rows = append(rows, row{act: actCheck})
	}
	if cells, _, apart := p.options.Advanced(approvalsconfig.Key); apart {
		return append(rows, row{advanced: true, cells: cells})
	}
	for _, setting := range rare {
		rows = append(rows, row{setting: setting})
	}
	return rows
}

// group returns the section heading for a row.
func group(r row) string {
	switch {
	case r.skip, r.setting.GetKey() == approvalsconfig.Mode:
		return ""
	case r.entry != nil, r.act == actCommand, r.act == actKind, r.act == actSuggest:
		return allowedHeading
	}
	return "Options"
}

func (p *page) cells(r row) []string {
	t := p.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch {
	case r.setting != nil:
		return p.options.Cells(r.setting)
	case r.skip:
		mode := p.sessionMode()
		if mode == "" {
			return []string{"This session", "", render.Dim("Same as profile", t)}
		}
		return []string{"This session", "", p.sessionModeTitle(mode)}
	case r.entry != nil:
		return []string{r.entry.GetTitle(), "", render.Dim(r.entry.GetThrough(), t)}
	case r.act == actCommand:
		return []string{"Command", opens, ""}
	case r.act == actKind:
		state := ""
		if len(p.kinds()) == 0 && len(p.listed.GetKinds()) > 0 {
			state = render.Dim("Every kind is allowed", t)
		}
		return []string{"Kind", opens, state}
	case r.act == actSuggest:
		return []string{"Suggest", opens, ""}
	case r.act == actCheck:
		return []string{"Check", opens, ""}
	}
	return r.cells
}

// detail returns the lines shown under the list for the selected row.
func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.setting != nil && r.setting.GetKey() == approvalsconfig.Mode:
		var overrides []string
		if p.listed.GetWinning() != "" {
			overrides = append(overrides, render.Warm(p.listed.GetWinning(), t))
		}
		if mode := p.sessionMode(); mode != "" && !p.listed.GetLaunched() {
			overrides = append(overrides, render.Warm("This session overrides Mode to "+p.sessionModeTitle(mode)+".", t))
		}
		return render.Blocks(p.options.Detail(r.setting), overrides)
	case r.setting != nil:
		return p.options.Detail(r.setting)
	case r.skip:
		var locked []string
		switch pin := p.listed.GetPinnedMode(); {
		case p.listed.GetLaunched():
			locked = []string{render.Warm("Locked by ICEBATH_YOLO_MODE.", t)}
		case pin != "" && pin != approvalsconfig.Off:
			locked = []string{render.Warm("Mode is pinned to "+p.sessionModeTitle(pin)+", so this session cannot ask less.", t)}
		}
		about := "Approval policy for commands in this session."
		switch p.sessionMode() {
		case approvalsconfig.Manual:
			about = "Ask before every risky command in this session, overriding the profile Mode."
		case approvalsconfig.Smart:
			about = "A helper model approves clearly safe commands in this session, overriding the profile Mode."
		case approvalsconfig.Off:
			about = "Run commands in this session without asking."
		}
		return render.Blocks([]string{about}, locked)
	case r.entry != nil:
		return p.entryDetail(r.entry)
	case r.act == actCommand:
		return []string{"Allow a specific command or pattern to run without approval."}
	case r.act == actKind:
		return []string{"Allow a risky action kind without approval."}
	case r.act == actSuggest:
		return []string{"Frequently approved commands you can allow without approval."}
	case r.act == actCheck:
		return []string{"Inspect how rules evaluate a command without running it."}
	}
	return nil
}

// facts returns the labeled values for the selected row: a setting's facts, or the session switch's slash command.
func (p *page) facts(r row) []render.Fact {
	if r.skip {
		return []render.Fact{{Label: "Command", Value: "/approvals [manual|smart|off|default] --session · /yolo"}}
	}
	return p.options.Facts(r.setting)
}

// entryDetail formats description lines and unset variable warnings for an allowlist entry without expanding variables.
func (p *page) entryDetail(entry *approvalsv1.Entry) []string {
	t := p.kit.Env.Theme
	value := entry.GetValue()
	var main, hint, extra []string
	switch referring := config.Referencing(value); {
	case entry.GetKind() == "kind" && referring:
		main = []string{"Allows the action kind from " + value + " without asking."}
	case entry.GetKind() == "kind":
		main = []string{"Allows " + value + " without asking."}
	case entry.GetKind() == "pattern" && referring:
		main = []string{"Allows commands matching " + value + " without asking."}
		hint = []string{render.Dim("* matches any text; ? matches one character.", t)}
	case entry.GetKind() == "pattern":
		main = []string{"Allows commands matching " + value + " without asking."}
		hint = []string{render.Dim("* matches any text; ? matches one character.", t)}
	case referring:
		main = []string{"Allows the command from " + value + " without asking."}
	default:
		main = []string{"Allows " + value + " without asking."}
	}
	switch about := entry.GetAbout(); {
	case about == "":
	case config.Referencing(value):
		extra = []string{render.Warm(about, t)}
	default:
		extra = []string{render.Dim(strings.TrimSuffix(about, ".")+".", t)}
	}
	return render.Blocks(main, hint, extra)
}

func (p *page) hints(r row) []wm.Hint {
	switch {
	case r.setting != nil:
		return p.options.Hints(r.setting)
	case r.skip && p.listed.GetLaunched():
		return []wm.Hint{{Label: "locked"}}
	case r.skip && p.sessionMode() != "":
		return []wm.Hint{{Action: "hub.use", Label: "change"}, {Action: "hub.remove", Label: "reset"}}
	case r.skip:
		return []wm.Hint{{Action: "hub.use", Label: "change"}}
	case r.entry != nil && r.entry.GetKind() == "kind":
		return []wm.Hint{{Action: "hub.use", Label: "remove"}, {Action: "hub.add", Label: "allow"}}
	case r.entry != nil:
		return []wm.Hint{{Action: "hub.use", Label: "change"}, {Action: "hub.remove", Label: "remove"}, {Action: "hub.add", Label: "allow"}}
	}
	return []wm.Hint{{Action: "hub.use", Label: "open"}}
}

// Handle Enter on the selected row.
func (p *page) use(l *cards.List, r row) tea.Cmd {
	switch {
	case r.setting != nil:
		return p.options.Change(r.setting)
	case r.skip:
		return p.pickSessionMode()
	case r.entry != nil && r.entry.GetKind() == "kind":
		return p.disallow(l, r.entry)
	case r.entry != nil:
		return p.change(r.entry)
	case r.act == actCommand:
		return p.allowCommand()
	case r.act == actKind:
		return p.allowKind()
	case r.act == actSuggest:
		return p.suggest()
	case r.act == actCheck:
		return p.check()
	}
	if _, open, ok := p.options.Advanced(approvalsconfig.Key); ok {
		return open()
	}
	return nil
}

// reach opens the page's target: allowing a command or an action kind, the suggestions, or the command check.
func (p *page) reach(target string) tea.Cmd {
	switch target {
	case actCommand:
		return p.allowCommand()
	case actKind:
		return p.allowKind()
	case actSuggest:
		return p.suggest()
	case actCheck:
		return p.check()
	}
	return nil
}

// load refreshes allowlist and option state, redraws all registered lists, and runs then once loaded, dropping stale responses.
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	p.asked++
	at := p.asked
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.List(p.kit.Env.Ctx, &approvalsv1.ListRequest{Profile: p.profile, Session: p.session})
		return func() tea.Cmd {
			return p.options.Load(func() tea.Cmd {
				// End only this refresh's busy indicator without clearing newer unrelated status notes.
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
				p.loaded, p.err = true, err
				if err == nil {
					p.listed = response
				}
				p.refresh()
				switch {
				case err != nil && p.options.Err() == nil:
					// Options rows already display their own load errors; show one toast for the allowlist failure.
					return p.hub.Fail(lang.Reason(err))
				case then == nil || err != nil:
					return nil
				}
				return then()
			})
		}
	})
}

// again reloads the page while showing a busy status message.
func (p *page) again() tea.Cmd {
	p.note = p.hub.Busy("Reloading approvals...")
	cmd := p.load(nil)
	p.told = p.asked
	return cmd
}

func (p *page) refresh() {
	p.views.Refresh()
}

// Register a list for updates across refreshes.
func (p *page) watch(view *cards.List) {
	p.views.Add(view)
	p.options.Watch(view)
}

// point moves the first view's cursor to the entry once the page has been reread.
func (p *page) point(value string) {
	for i, r := range p.rows() {
		if r.entry != nil && r.entry.GetValue() == value {
			p.root.Select(i)
		}
	}
}

// sessionMode returns the active per-session approval mode override, or "" when inheriting the profile mode.
func (p *page) sessionMode() string {
	if mode := strings.ToLower(strings.TrimSpace(p.listed.GetSessionMode())); mode != "" {
		return mode
	}
	if p.listed.GetSkipped() {
		return approvalsconfig.Off
	}
	return ""
}

// modeOptionsOf converts a Mode setting's options into config.Options, falling back to approvalsconfig.Modes.
func modeOptionsOf(setting *configv1.Setting) []config.Option {
	if setting != nil && len(setting.GetOptions()) > 0 {
		options := make([]config.Option, 0, len(setting.GetOptions()))
		for _, option := range setting.GetOptions() {
			options = append(options, config.Option{
				Value: option.GetValue(),
				Title: option.GetTitle(),
				About: option.GetDescription(),
			})
		}
		return options
	}
	return approvalsconfig.Modes()
}

// modeOptions returns the Mode setting's options from p.options when loaded, falling back to approvalsconfig.Modes.
func (p *page) modeOptions() []config.Option {
	if p.options != nil {
		return modeOptionsOf(p.options.Setting(approvalsconfig.Mode))
	}
	return approvalsconfig.Modes()
}

// sessionModeTitle returns the display label for a per-session approval mode from the Mode setting's options.
func (p *page) sessionModeTitle(mode string) string {
	for _, option := range p.modeOptions() {
		if option.Value == mode && option.Title != "" {
			return option.Title
		}
	}
	return strs.Capital(mode)
}

// sessionModeChoicesOf builds the per-session mode picker options from options, pruning any mode looser than pinned.
func sessionModeChoicesOf(options []config.Option, pinned string) []tui.Choice {
	choices := []tui.Choice{
		{ID: "", Title: "Same as profile", Detail: "Follow the profile Mode setting"},
	}
	for _, option := range options {
		detail := option.About
		switch option.Value {
		case approvalsconfig.Manual:
			detail = "Ask before every risky command in this session"
		case approvalsconfig.Smart:
			detail = "A helper model approves clearly safe commands in this session"
		case approvalsconfig.Off:
			detail = "Skip approval requests in this session"
		}
		choices = append(choices, tui.Choice{ID: option.Value, Title: cmp.Or(option.Title, strs.Capital(option.Value)), Detail: detail})
	}
	// Modes are ordered from strictest to loosest, so choices after a pinned mode ask less than it and cannot be selected.
	if at := slices.IndexFunc(choices, func(choice tui.Choice) bool { return choice.ID == pinned }); at > 0 {
		choices = choices[:at+1]
	}
	return choices
}

// sessionModeChoices builds the per-session mode picker options, pruning any mode looser than PinnedMode.
func (p *page) sessionModeChoices() []tui.Choice {
	return sessionModeChoicesOf(p.modeOptions(), p.listed.GetPinnedMode())
}

// pickSessionMode opens a picker for the focused session's approval policy override.
func (p *page) pickSessionMode() tea.Cmd {
	if p.listed.GetLaunched() {
		return p.hub.Fail(p.listed.GetWinning())
	}
	return p.kit.Pick(p.hub, "This session", "Save", p.sessionModeChoices(), p.sessionMode(), func(choice tui.Choice) tea.Cmd {
		return p.setSessionMode(choice.ID, choice.ID == approvalsconfig.Off)
	})
}

// setSessionMode updates or clears the per-session approval mode override and displays the confirmation note.
func (p *page) setSessionMode(mode string, on bool) tea.Cmd {
	if p.listed.GetLaunched() {
		return p.hub.Fail(p.listed.GetWinning())
	}
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*approvalsv1.SkipResponse, error) {
		return p.service.Skip(p.kit.Env.Ctx, &approvalsv1.SkipRequest{Session: p.session, On: on, Profile: p.profile, Mode: mode})
	}, func(response *approvalsv1.SkipResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(response.GetNote()), p.load(nil))
	})
}

// Prompt for a command or pattern to allow without approval.
func (p *page) allowCommand() tea.Cmd {
	field := cards.Field{Label: "Pattern", Help: patternHelp}
	return p.kit.Ask(p.hub, "Allow", field, "Allow", func(pattern string) tea.Cmd { return p.allow(pattern, pattern) })
}

// Add entry to the allowlist and show confirmation or an already-allowed notice.
func (p *page) allow(entry, title string) tea.Cmd {
	if entry = strings.TrimSpace(entry); entry == "" {
		return nil
	}
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*approvalsv1.AllowResponse, error) {
		return p.service.Allow(p.kit.Env.Ctx, &approvalsv1.AllowRequest{Profile: p.profile, Patterns: []string{entry}})
	}, func(response *approvalsv1.AllowResponse) tea.Cmd {
		if len(response.GetAdded()) == 0 {
			return p.hub.Say(title+" is already allowed.", cards.NoteInfo)
		}
		return tea.Batch(p.hub.Done(title+" now runs without asking."), p.load(func() tea.Cmd {
			p.point(entry)
			return nil
		}))
	})
}

// Prompt to replace an allowed command or pattern with a new entry.
func (p *page) change(entry *approvalsv1.Entry) tea.Cmd {
	old := entry.GetValue()
	field := cards.Field{Label: "Pattern", Value: old, Help: patternHelp, Select: true}
	return p.kit.Ask(p.hub, "Change "+old, field, "Save", func(typed string) tea.Cmd {
		if typed = strings.TrimSpace(typed); typed == "" || typed == old {
			return nil
		}
		p.hub.Busy("Saving...")
		return tui.Call(p.hub, func() (*approvalsv1.ChangeResponse, error) {
			return p.service.Change(p.kit.Env.Ctx, &approvalsv1.ChangeRequest{Profile: p.profile, Old: old, New: typed})
		}, func(*approvalsv1.ChangeResponse) tea.Cmd {
			return tea.Batch(p.hub.Done(typed+" now runs without asking instead of "+old+"."), p.load(func() tea.Cmd {
				p.point(typed)
				return nil
			}))
		})
	})
}

// Confirm removal of an allowlist entry so commands require approval again.
func (p *page) disallow(l *cards.List, entry *approvalsv1.Entry) tea.Cmd {
	name := entry.GetTitle()
	l.Confirm(cards.Question{Text: "Remove " + name + " from the allowlist? Future runs will require approval.", Verb: "Remove"},
		func() tea.Cmd {
			p.hub.Busy("Saving...")
			return tui.Call(p.hub, func() (*approvalsv1.DisallowResponse, error) {
				return p.service.Disallow(p.kit.Env.Ctx, &approvalsv1.DisallowRequest{Profile: p.profile, Patterns: []string{entry.GetValue()}})
			}, func(*approvalsv1.DisallowResponse) tea.Cmd {
				return tea.Batch(p.hub.Done("The agent asks again before "+name+"."), p.load(nil))
			})
		})
	return nil
}

// Filter action kinds not yet in the allowlist.
func (p *page) kinds() []*approvalsv1.Kind {
	return slices.DeleteFunc(slices.Clone(p.listed.GetKinds()), func(kind *approvalsv1.Kind) bool {
		return slices.Contains(p.listed.GetAllowed(), kind.GetValue())
	})
}

// allowKind displays a searchable list of risky action kinds not yet allowed, showing full descriptions below each row.
func (p *page) allowKind() tea.Cmd {
	kinds := p.kinds()
	if len(kinds) == 0 {
		return p.hub.Say("All risky action kinds are already allowed.", cards.NoteInfo)
	}
	t := p.kit.Env.Theme
	var list *cards.List
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Kinds",
		Glyph:   t.Glyphs.Settings,
		Key:     "approvals:kind",
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Columns: []render.Column{{Flex: 1}},
		Rows: func() [][]string {
			rows := make([][]string, len(kinds))
			for i, kind := range kinds {
				rows[i] = []string{strs.Capital(kind.GetValue())}
			}
			return rows
		},
		Words: func(i int) string { return kinds[i].GetAbout() },
		Detail: func(i int) []string {
			var lines []string
			if about := kinds[i].GetAbout(); about != "" {
				lines = append(lines, render.Dim(strings.TrimSuffix(about, ".")+".", p.kit.Env.Theme))
			}
			return lines
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: "allow"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				return tea.Batch(p.hub.Close(list), p.allow(kinds[i].GetValue(), strs.Capital(kinds[i].GetValue())))
			},
		},
	})
	list.ToggleDetail()
	return p.hub.Push(list)
}
