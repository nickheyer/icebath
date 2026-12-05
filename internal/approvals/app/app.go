// Package app is the Approvals settings page and the /approvals shortcut. The page covers when the agent asks, skipping approvals for the
// focused session, the allowlist, blocked commands, the command check, and the remaining options.
package app

import (
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	approvalsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/approvals/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/approvals/v1/approvalsv1connect"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the Approvals screen name.
const Screen = "approvals"

// patternHelp is the help text under the allowed-command field.
const patternHelp = "An exact command, or a pattern where * stands for anything.\nA command chained with && or a semicolon never matches."

// Action rows: allow a command, allow an action kind, suggest commands, check a command.
const (
	actCommand = "command"
	actKind    = "kind"
	actSuggest = "suggest"
	actCheck   = "check"
)

// allowedHeading is the heading over the allowlist.
const allowedHeading = "Allowed"

// entryColumns are the first view's columns: an option row's columns, an allowed command or kind in the first column.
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
				allowed := ""
				if listed, err := service.List(kit.Env.Ctx, &approvalsv1.ListRequest{Profile: name}); err == nil {
					allowed = strings.Join(listed.GetAllowed(), " ")
				}
				return []tui.Page{
					{Title: allowedHeading, About: "Commands and kinds of action that run without asking", Words: "allowlist allowed commands " + allowed},
					{Title: "Command", About: "Let a command or a pattern run without asking", Argument: actCommand},
					{Title: "Kind", About: "Let a whole kind of risky action run without asking", Argument: actKind},
					{Title: "Suggest", About: "Commands you approved often, which could run without asking", Argument: actSuggest},
					{Title: "Check", About: "See what the rules do with a command, without running it", Argument: actCheck},
				}
			},
		},
		{
			ID:    Screen + ".command",
			Short: "Configure approval for risky commands",
			Slash: []string{"approvals"},
			Usage: "[manual|smart|off] [--session]",
			Open:  func(kit *tui.Kit, argument string) tea.Cmd { return command(kit, service, argument) },
		},
	}
}

// session returns the focused session, or "" when the focused window has no session.
func session(kit *tui.Kit) string {
	if shown, ok := kit.Focused().(tui.Sessioned); ok {
		return shown.Session()
	}
	return ""
}

// command handles /approvals. With no argument it opens the page. A mode sets the Mode setting. --session toggles skipping approvals for
// the focused session. Each form replies with its control's note.
func command(kit *tui.Kit, service approvalsv1connect.ApprovalsServiceClient, argument string) tea.Cmd {
	name, rest := profile.Split(argument)
	mode, chat := "", false
	for _, word := range strings.Fields(strings.ToLower(rest)) {
		switch word {
		case "--session":
			chat = true
		case approvalsconfig.Manual, approvalsconfig.Smart, approvalsconfig.Off:
			mode = word
		default:
			return kit.WM.Toast(word+" is not an approval mode. Give manual, smart or off, and --session to change only this session.", wm.Warn,
				wm.DefaultToastTTL)
		}
	}
	say := func(note string, err error) tea.Cmd {
		if err != nil {
			return kit.WM.Toast(tui.Reason(err), wm.Error, wm.DefaultToastTTL)
		}
		return kit.WM.Toast(note, wm.Success, wm.DefaultToastTTL)
	}
	switch {
	case !chat && mode == "":
		return kit.Open(Screen, profile.Join(name, ""))
	case !chat:
		return tui.Async(func() func() tea.Cmd {
			response, err := service.Mode(kit.Env.Ctx, &approvalsv1.ModeRequest{Profile: name, Mode: mode})
			return func() tea.Cmd { return say(response.GetNote(), err) }
		})
	}
	id := session(kit)
	return tui.Async(func() func() tea.Cmd {
		on := mode == approvalsconfig.Off
		var note string
		var err error
		if mode == "" && id != "" {
			var listed *approvalsv1.ListResponse
			if listed, err = service.List(kit.Env.Ctx, &approvalsv1.ListRequest{Profile: name, Session: id}); err == nil {
				on = !listed.GetSkipped()
			}
		}
		if err == nil {
			var response *approvalsv1.SkipResponse
			response, err = service.Skip(kit.Env.Ctx, &approvalsv1.SkipRequest{Session: id, On: on, Profile: name})
			note = response.GetNote()
		}
		return func() tea.Cmd { return say(note, err) }
	})
}

// page is the Approvals page for one profile.
type page struct {
	kit      *tui.Kit
	service  approvalsv1connect.ApprovalsServiceClient
	settings configv1connect.ConfigServiceClient
	// backends lists the places where commands run, for the command check's Where field.
	backends terminalv1connect.BackendServiceClient
	// profile is the page's profile. Empty means the active profile.
	profile string
	// session is the session that opened the page, if any.
	session string
	hub     *cards.Hub
	root    *cards.List
	options *configapp.Rows
	views   cards.Watched
	listed  *approvalsv1.ListResponse
	loaded  bool
	err     error
	// asked counts page reads requested, heard is the last read answered, and told is the read the hub is waiting on (0 when idle).
	asked, heard, told uint64
	// note is the number of the busy note that a reread shows until told answers.
	note int
}

// row is one page row: an option, the focused session's switch, an allowlist entry, an action row, or the advanced-options row with its
// cells.
type row struct {
	setting  *configv1.Setting
	skip     bool
	entry    *approvalsv1.Entry
	act      string
	advanced bool
	cells    []string
}

// open builds the first view: the page's purpose and what overrides it, Mode and the session switch, the allowlist with its add rows, then
// blocked commands, the command check and the other options. With an action row as target, that row's view opens once the page has loaded.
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

// group returns a row's heading: none for Mode and the session switch, Allowed for the allowlist and its add rows, Options for everything
// else.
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
		return []string{approvalsconfig.SkipTitle, "", strs.OnOff(p.listed.GetSkipped())}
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
	case r.setting != nil && r.setting.GetKey() == approvalsconfig.Mode && p.listed.GetWinning() != "":
		// The setting that overrides Mode shows with the Mode row's own lines
		return append(slices.Clone(p.options.Detail(r.setting)), render.Warm(p.listed.GetWinning(), t))
	case r.setting != nil:
		return p.options.Detail(r.setting)
	case r.skip:
		lines := []string{"Run every command in this session without asking until you turn this off."}
		if p.listed.GetLaunched() {
			lines = append(lines, render.Warm("Locked. icebath started with ICEBATH_YOLO_MODE set.", t))
		}
		return lines
	case r.entry != nil:
		return p.entryDetail(r.entry)
	case r.act == actCommand:
		return []string{"Let one command, or every command that matches a pattern, run without asking."}
	case r.act == actKind:
		return []string{"Allow one kind of risky action without asking."}
	case r.act == actSuggest:
		return []string{"Commands you approved often, which you can let run without asking."}
	case r.act == actCheck:
		return []string{"See what the rules do with a command, without running it."}
	}
	return nil
}

// facts returns the labeled values for the selected row: a setting's facts, or the session switch's slash command.
func (p *page) facts(r row) []render.Fact {
	if r.skip {
		return []render.Fact{{Label: "Command", Value: "/yolo"}}
	}
	return p.options.Facts(r.setting)
}

// entryDetail describes what an entry allows and what still asks. An entry that references a variable is shown as written, never expanded,
// along with any of its variables that are unset.
func (p *page) entryDetail(entry *approvalsv1.Entry) []string {
	t := p.kit.Env.Theme
	value := entry.GetValue()
	var lines []string
	switch referring := config.Referencing(value); {
	case entry.GetKind() == "kind" && referring:
		lines = []string{"The agent can do the kind of action that " + value + " expands to without asking."}
	case entry.GetKind() == "kind":
		lines = []string{"The agent can " + value + " without asking."}
	case entry.GetKind() == "pattern" && referring:
		lines = []string{"The agent runs every command matching the expanded pattern " + value + " without asking.",
			render.Dim("* stands for anything, ? for one character.", t)}
	case entry.GetKind() == "pattern":
		lines = []string{"The agent runs every command that matches " + value + " without asking.",
			render.Dim("* stands for anything, ? for one character.", t)}
	case referring:
		lines = []string{"The agent runs the command that " + value + " expands to without asking."}
	default:
		lines = []string{"The agent runs " + value + " without asking, exactly as written."}
	}
	switch about := entry.GetAbout(); {
	case about == "":
	case config.Referencing(value):
		lines = append(lines, render.Warm(about, t))
	default:
		lines = append(lines, render.Dim(strings.TrimSuffix(about, ".")+".", t))
	}
	return lines
}

func (p *page) hints(r row) []wm.Hint {
	switch {
	case r.setting != nil:
		return p.options.Hints(r.setting)
	case r.skip && p.listed.GetLaunched():
		return []wm.Hint{{Label: "locked"}}
	case r.skip && p.listed.GetSkipped():
		return []wm.Hint{{Action: "hub.use", Label: "disable"}}
	case r.skip:
		return []wm.Hint{{Action: "hub.use", Label: "enable"}}
	case r.entry != nil && r.entry.GetKind() == "kind":
		return []wm.Hint{{Action: "hub.use", Label: "remove"}, {Action: "hub.add", Label: "allow"}}
	case r.entry != nil:
		return []wm.Hint{{Action: "hub.use", Label: "change"}, {Action: "hub.remove", Label: "remove"}, {Action: "hub.add", Label: "allow"}}
	}
	return []wm.Hint{{Action: "hub.use", Label: "open"}}
}

// What enter does on a row
func (p *page) use(l *cards.List, r row) tea.Cmd {
	switch {
	case r.setting != nil:
		return p.options.Change(r.setting)
	case r.skip:
		return p.skip(!p.listed.GetSkipped())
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

// load reads the allowlist and the option rows, redraws every list, then runs then. A stale answer that arrives after a newer one is
// dropped, but then still runs once the page is known.
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	p.asked++
	at := p.asked
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.List(p.kit.Env.Ctx, &approvalsv1.ListRequest{Profile: p.profile, Session: p.session})
		return func() tea.Cmd {
			return p.options.Load(func() tea.Cmd {
				// A reread's busy note ends when this read answers, and a note from other work in the meantime stays.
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
					// One toast says why the read failed, and the failed option rows already raised it when they failed too
					return p.hub.Fail(tui.Reason(err))
				case then == nil || err != nil:
					return nil
				}
				return then()
			})
		}
	})
}

// again rereads the page on request. The hub shows a busy note until the answer arrives.
func (p *page) again() tea.Cmd {
	p.note = p.hub.Busy("Reading the approvals again...")
	cmd := p.load(nil)
	p.told = p.asked
	return cmd
}

func (p *page) refresh() {
	p.views.Refresh()
}

// Keeps a list among those drawn again on every read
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

// skip turns skipping approvals for the focused session on or off and shows the switch's note.
func (p *page) skip(on bool) tea.Cmd {
	if p.listed.GetLaunched() {
		return p.hub.Fail(p.listed.GetWinning())
	}
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*approvalsv1.SkipResponse, error) {
		return p.service.Skip(p.kit.Env.Ctx, &approvalsv1.SkipRequest{Session: p.session, On: on, Profile: p.profile})
	}, func(response *approvalsv1.SkipResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(response.GetNote()), p.load(nil))
	})
}

// Asks for a command or a pattern and lets it run without asking
func (p *page) allowCommand() tea.Cmd {
	field := cards.Field{Label: "Pattern", Help: patternHelp}
	return p.kit.Ask(p.hub, "Allow", field, "Allow", func(pattern string) tea.Cmd { return p.allow(pattern, pattern) })
}

// Lets the entry run without asking, saying so, or that it did already
func (p *page) allow(entry, title string) tea.Cmd {
	if entry = strings.TrimSpace(entry); entry == "" {
		return nil
	}
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*approvalsv1.AllowResponse, error) {
		return p.service.Allow(p.kit.Env.Ctx, &approvalsv1.AllowRequest{Profile: p.profile, Patterns: []string{entry}})
	}, func(response *approvalsv1.AllowResponse) tea.Cmd {
		if len(response.GetAdded()) == 0 {
			return p.hub.Say(title+" is allowed already.", cards.NoteInfo)
		}
		return tea.Batch(p.hub.Done(title+" now runs without asking."), p.load(func() tea.Cmd {
			p.point(entry)
			return nil
		}))
	})
}

// Changes an allowed command or pattern into another in one write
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
			return tea.Batch(p.hub.Done(typed+" now runs without asking, in place of "+old+"."), p.load(func() tea.Cmd {
				p.point(typed)
				return nil
			}))
		})
	})
}

// Asks before an entry stops running without asking
func (p *page) disallow(l *cards.List, entry *approvalsv1.Entry) tea.Cmd {
	name := entry.GetTitle()
	l.Confirm(cards.Question{Text: "Remove " + name + " from what runs without asking? The agent then asks before it each time.", Verb: "Remove"},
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

// Kinds of risky action not allowed yet
func (p *page) kinds() []*approvalsv1.Kind {
	return slices.DeleteFunc(slices.Clone(p.listed.GetKinds()), func(kind *approvalsv1.Kind) bool {
		return slices.Contains(p.listed.GetAllowed(), kind.GetValue())
	})
}

// allowKind picks a risky action kind to allow without asking. The list is searchable, and a name too long for the row is shown in full
// below it.
func (p *page) allowKind() tea.Cmd {
	kinds := p.kinds()
	if len(kinds) == 0 {
		return p.hub.Say("Every kind of risky action runs without asking already.", cards.NoteInfo)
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
		Intro:   func() []string { return []string{"The kind of risky action that runs without asking."} },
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
				lines = append(lines, render.Dim(strings.TrimSuffix(about, ".")+".", t))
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
