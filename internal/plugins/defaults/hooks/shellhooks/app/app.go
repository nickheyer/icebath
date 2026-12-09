// The Hooks page lists every hook under the event it runs on and shows whether it may run, lists every webhook and shows whether its posts
// are signed, adds either in a flow, opens a page for each, checks every hook, tests an event, and shows the options for the area
package app

import (
	"context"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	hooksconfig "github.com/nickheyer/icebath/v2/internal/hooks/config"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	hooksv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/hooks/v1/hooksv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen ID for the Hooks page
const Screen = "hooks"

// Keymap context for the hook rows
const hooksContext = "hooks"

var actions = []keys.Action{
	{ID: "hooks.allow", Context: hooksContext, Label: "allow", Doc: "Allow or revoke the selected hook", Default: []string{"t"}},
	{ID: "hooks.test", Context: hooksContext, Label: "test", Doc: "Test the selected hook with a sample event", Default: []string{"r"}},
	{ID: "hooks.check", Context: hooksContext, Label: "check", Doc: "Check the selected hook's permissions, integrity and response",
		Default: []string{"c"}},
}

// Page headings besides the events: the webhooks, then the options
const (
	webhooksGroup = "Webhooks"
	optionsGroup  = "Options"
)

// Screen argument words that open a view over the page: a hook, a webhook or an options section by prefix, or a job by name
const (
	hookOf        = "hook:"
	webhookOf     = "webhook:"
	sectionOf     = "section:"
	argAdd        = "add"
	argAddWebhook = "add-webhook"
	argTest       = "test"
	argCheck      = "check"
)

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := hooksv1connect.NewHooksServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	picker := &tools{service: toolsv1connect.NewToolServiceClient(conn)}
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupAbilities,
		Order:   100,
		Title:   "Hooks",
		Short:   "Run custom commands on agent events",
		Slash:   []string{"hooks"},
		Usage:   "[@profile] [add|add-webhook|test|check]",
		Area:    hooksconfig.Key,
		Actions: actions,
		Where:   map[string]string{hooksContext: "hooks page"},
		Pages:   func(kit *tui.Kit, name string) []tui.Page { return hookPages(kit, service, name) },
		Pickers: map[string]tui.Picker{shellconfig.PickTools: {Open: picker.open, Shown: picker.shown}},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			return (&page{kit: kit, service: service, settings: settings, tools: picker, profile: name}).open(rest)
		},
	}}
}

// The Hooks page for one profile, and the views it opened over itself
type page struct {
	kit      *tui.Kit
	service  hooksv1connect.HooksServiceClient
	settings configv1connect.ConfigServiceClient
	tools    *tools
	// Profile shown on the page, or the profile in use when empty
	profile string
	hub     *cards.Hub
	list    *cards.List
	options *configapp.Rows
	listing *hooksv1.ListResponse
	loaded  bool
	err     error
	// Rows as last listed
	rows []row
	// Lists of the pages opened over the page, read again with it
	views cards.Watched
	// Row to select once the hooks are read again: a hook by its event and command, a folder by its name, a webhook by its key
	focus string
}

// Page row: a hook, a hook folder, a webhook, a row that adds a hook or a webhook, something done to every hook, an option, an options
// section or the advanced options row
type row struct {
	hook       *hooksv1.Hook
	folder     *hooksv1.Folder
	webhook    *hooksv1.Webhook
	addHook    bool
	addWebhook bool
	act        *act
	setting    *configv1.Setting
	section    string
	advanced   bool
}

// act is something a row does: its name, what it does, the word on its button, and whether it opens its own view. state is the row's
// value cell, and lines are the detail lines above about, such as the hook's state that allowing it changes. Both are empty for most acts.
type act struct {
	title, about, verb string
	opens              bool
	run                func(l *cards.List) tea.Cmd
	state              string
	lines              []string
}

// Shows the page, then reads the hooks, the tools they may name and the options. An argument opens what it names over the page
func (p *page) open(argument string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Hooks",
		Glyph:   t.Glyphs.Terminal,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{hooksContext},
		Primary: "hub.use",
		Columns: configapp.Columns,
		Rows: func() [][]string {
			p.rows = p.order()
			cells := make([][]string, len(p.rows))
			for i, r := range p.rows {
				cells[i] = p.cells(r)
			}
			return cells
		},
		Group: func(i int) string { return p.group(p.rows[i]) },
		Detail: func(i int) []string {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			return p.detail(p.rows[i])
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			switch r := p.rows[i]; {
			case r.folder != nil && r.folder.GetProblem() == "":
				return []render.Fact{{Label: "Command", Value: r.folder.GetCommand()}, {Label: "Events", Value: strs.And(r.folder.GetEvents())},
					{Label: "Source", Value: fromWords(r.folder)}}
			case r.webhook != nil && r.webhook.GetUnsigned() == "":
				address := ""
				if r.webhook.GetName() != "" {
					address = r.webhook.GetUrl()
				}
				return []render.Fact{{Label: "Address", Value: address}, {Label: "Events", Value: eventWords(r.webhook.GetEvents())}}
			}
			return p.options.Facts(p.rows[i].setting)
		},
		Empty:   func() string { return tui.Waiting(p.loaded, p.err, "") },
		OnFocus: func(*cards.List) tea.Cmd { return p.load() },
		Free:    map[string]bool{"hub.add": true, "hub.refresh": true},
		Hints:   func(_ *cards.List, i int) []wm.Hint { return p.hints(i) },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use":    func(l *cards.List, i int) tea.Cmd { return p.use(l, p.rows[i]) },
			"hub.remove": func(l *cards.List, i int) tea.Cmd { return p.remove(l, p.rows[i]) },
			"hub.add":    func(*cards.List, int) tea.Cmd { return p.addHook() },
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.hub.Busy("Reading the hooks...")
				return tea.Batch(p.read(func() tea.Cmd {
					p.hub.Quiet()
					return nil
				}), p.options.Load(nil))
			},
			"hooks.allow": p.withHook(func(l *cards.List, hook *hooksv1.Hook) tea.Cmd { return p.toggle(l, hook) },
				func(l *cards.List, f *hooksv1.Folder) tea.Cmd { return p.toggleFolder(l, f) }),
			"hooks.test": p.withHook(func(_ *cards.List, hook *hooksv1.Hook) tea.Cmd { return p.test(hook) },
				func(_ *cards.List, f *hooksv1.Folder) tea.Cmd { return p.testFolder(f) }),
			"hooks.check": p.withHook(func(_ *cards.List, hook *hooksv1.Hook) tea.Cmd { return p.check(hook) }, nil),
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.options = configapp.NewRows(p.kit, hub, p.settings, p.profile)
	p.options.Watch(p.list)
	// The argument may open an options section, so the options are read first
	// The tool list only gives titles to the tools hooks run for, so a failed read leaves each name as written
	titles := p.tools.load(p.kit, p.profile, func(error) tea.Cmd {
		p.refresh()
		return nil
	})
	return tea.Batch(cmd, titles, p.options.Load(func() tea.Cmd {
		return p.read(func() tea.Cmd { return p.reach(strings.TrimSpace(argument)) })
	}))
}

// Opens what the argument names over the page
func (p *page) reach(argument string) tea.Cmd {
	switch {
	case argument == "":
		return nil
	case argument == argAdd:
		return p.addHook()
	case argument == argAddWebhook:
		return p.addWebhook()
	case argument == argTest:
		return p.testEvent()
	case argument == argCheck:
		return p.checkAll()
	case strings.HasPrefix(argument, hookOf):
		event, command, _ := strings.Cut(strings.TrimPrefix(argument, hookOf), " ")
		if p.hook(event, command) != nil {
			return p.hookPage(event, command)
		}
		return p.hub.Fail("Hook not found for " + shellconfig.PointOf(event).Title + ": " + command)
	case strings.HasPrefix(argument, folderOf):
		name := strings.TrimPrefix(argument, folderOf)
		if p.folder(name) != nil {
			return p.folderPage(name)
		}
		return p.hub.Fail("Hook folder not found: " + name)
	case strings.HasPrefix(argument, webhookOf):
		key := strings.TrimPrefix(argument, webhookOf)
		if p.webhook(key) != nil {
			return p.webhookPage(key)
		}
		return p.hub.Fail("Webhook not found.")
	case strings.HasPrefix(argument, sectionOf):
		return p.sectionPage(strings.TrimPrefix(argument, sectionOf))
	}
	return p.hub.Fail("The Hooks page has nothing called " + argument + ".")
}

// Reads the hooks again
func (p *page) load() tea.Cmd { return p.read(nil) }

// read reads the hooks again, then runs then. A failed read raises its reason as a toast when the read before it went well, and on every
// read with a then, such as a refresh the user asked for, so the reads on focus do not repeat it.
func (p *page) read(then func() tea.Cmd) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		listing, err := p.service.List(p.kit.Env.Ctx, &hooksv1.ListRequest{Profile: p.profile})
		return func() tea.Cmd {
			told := err != nil && (p.err == nil || then != nil)
			p.err, p.loaded = err, true
			if err == nil {
				p.listing = listing
			}
			p.refresh()
			var cmds []tea.Cmd
			if told {
				cmds = append(cmds, p.hub.Fail(lang.Reason(err)))
			}
			if then != nil {
				cmds = append(cmds, then())
			}
			return tea.Batch(cmds...)
		}
	})
}

// Shows the hooks as last read on the page and on every page opened over it, then selects the row waiting for focus
func (p *page) refresh() {
	p.list.Refresh()
	p.views.Refresh()
	if p.focus == "" {
		return
	}
	for i, r := range p.rows {
		if p.focusOf(r) == p.focus && p.list.Select(i) {
			p.focus = ""
			return
		}
	}
}

// focusOf returns the key that selects a row after a reload: event and command for a hook, name for a folder, key for a webhook
func (p *page) focusOf(r row) string {
	switch {
	case r.hook != nil:
		return hookOf + r.hook.GetEvent() + " " + r.hook.GetCommand()
	case r.folder != nil:
		return folderOf + r.folder.GetName()
	case r.webhook != nil:
		return webhookOf + r.webhook.GetKey()
	}
	return ""
}

// hook returns the hook with the event and command as last read, or nil
func (p *page) hook(event, command string) *hooksv1.Hook {
	for _, hook := range p.listing.GetHooks() {
		if hook.GetEvent() == event && hook.GetCommand() == command {
			return hook
		}
	}
	return nil
}

// webhook returns the webhook with the key as last read, or nil
func (p *page) webhook(key string) *hooksv1.Webhook {
	for _, webhook := range p.listing.GetWebhooks() {
		if webhook.GetKey() == key {
			return webhook
		}
	}
	return nil
}

// Hooks under their events in the order the events are listed
func (p *page) sorted() []*hooksv1.Hook {
	shell := slices.Clone(p.listing.GetHooks())
	slices.SortStableFunc(shell, func(a, b *hooksv1.Hook) int { return shellconfig.Place(a.GetEvent()) - shellconfig.Place(b.GetEvent()) })
	return shell
}

// order returns the page's rows after the hooks are read: the hooks by event, the add-hook row, the bulk actions while any hooks exist, the
// hook folders, the webhooks and the add-webhook row, then the options, the long output section and the advanced options row
func (p *page) order() []row {
	if !p.loaded || p.err != nil {
		return nil
	}
	var rows []row
	shell := p.sorted()
	for _, hook := range shell {
		rows = append(rows, row{hook: hook})
	}
	rows = append(rows, row{addHook: true})
	if len(shell) > 0 {
		for _, a := range p.acts(shell) {
			rows = append(rows, row{act: a})
		}
	}
	for _, f := range p.listing.GetFolders() {
		rows = append(rows, row{folder: f})
	}
	for _, webhook := range p.listing.GetWebhooks() {
		rows = append(rows, row{webhook: webhook})
	}
	rows = append(rows, row{addWebhook: true})
	everyday, _ := p.options.Section(hooksconfig.Key)
	for _, setting := range everyday {
		rows = append(rows, row{setting: setting})
	}
	if p.options.Info(hooksconfig.SpillKey) != nil {
		rows = append(rows, row{section: hooksconfig.SpillKey})
	}
	if _, _, ok := p.options.Advanced(hooksconfig.Key); ok {
		rows = append(rows, row{advanced: true})
	}
	return rows
}

// acts returns the bulk actions on every hook: allowing those that wait for it when more than one waits, checking them all, and testing an
// event
func (p *page) acts(shell []*hooksv1.Hook) []*act {
	var out []*act
	waiting := 0
	for _, hook := range shell {
		if !hook.GetAllowed() && !hook.GetUnasked() {
			waiting++
		}
	}
	for _, f := range p.listing.GetFolders() {
		if f.GetProblem() == "" && !f.GetAllowed() && !f.GetUnasked() {
			waiting++
		}
	}
	if waiting > 1 {
		out = append(out, &act{title: "Accept", about: "Lets each hook that is not allowed run, with your full rights.", verb: "allow",
			run: func(l *cards.List) tea.Cmd {
				l.Confirm(cards.Question{Text: "Allow " + strs.Count(waiting, "hook") + " to run? Each runs with your full rights when its event happens.",
					Verb: "Allow"}, p.acceptAll)
				return nil
			}})
	}
	return append(out,
		&act{title: "Check", about: "Checks that each hook can run, is allowed, is unchanged and answers well.", verb: "check",
			run: func(*cards.List) tea.Cmd { return p.checkAll() }},
		&act{title: "Test", about: "Runs every hook for an event once, on a sample event.", verb: "test", opens: true,
			run: func(*cards.List) tea.Cmd { return p.testEvent() }})
}

// Heading a row is listed under: a hook the title of its event, the rows after the hooks none so they sit with them, the webhooks theirs,
// and the options theirs
func (p *page) group(r row) string {
	switch {
	case r.hook != nil:
		return shellconfig.PointOf(r.hook.GetEvent()).Title
	case r.folder != nil:
		return foldersGroup
	case r.webhook != nil, r.addWebhook:
		return webhooksGroup
	case r.setting != nil, r.section != "", r.advanced:
		return optionsGroup
	}
	return ""
}

// cells returns a row's cells: its name, a mark on a changed value or on a row that opens, and its state or value
func (p *page) cells(r row) []string {
	t := p.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch {
	case r.hook != nil:
		return []string{r.hook.GetCommand(), "", hookState(r.hook.GetState(), t)}
	case r.folder != nil:
		return []string{r.folder.GetTitle(), "", folderState(r.folder, t)}
	case r.webhook != nil:
		return []string{r.webhook.GetLabel(), "", webhookState(r.webhook, t)}
	case r.addHook:
		return []string{"Add a hook", opens, ""}
	case r.addWebhook:
		return []string{"Add a webhook", opens, ""}
	case r.act != nil && r.act.opens:
		return []string{r.act.title, opens, ""}
	case r.act != nil:
		return []string{r.act.title, "", ""}
	case r.setting != nil:
		return p.options.Cells(r.setting)
	case r.section != "":
		return []string{p.options.Info(r.section).GetTitle(), opens, render.Dim(p.inside(r.section), t)}
	}
	cells, _, _ := p.options.Advanced(hooksconfig.Key)
	return cells
}

// hookState colours a hook state by meaning: good when allowed, warm when not allowed, bad otherwise
func hookState(state string, t theme.Theme) string {
	switch state {
	case "Allowed":
		return render.Good(state, t)
	case "Not allowed":
		return render.Warm(state, t)
	}
	return render.Bad(state, t)
}

// State of a webhook in its words, dim while its posts are not signed
func webhookState(webhook *hooksv1.Webhook, t theme.Theme) string {
	if webhook.GetSigned() {
		return webhook.GetState()
	}
	return render.Dim(webhook.GetState(), t)
}

// inside counts the settings in a section and how many were changed, for the row that opens it
func (p *page) inside(key string) string {
	everyday, advanced := p.options.Own(key)
	all := append(everyday, advanced...)
	changed := 0
	for _, setting := range all {
		if setting.GetSource() == configv1.Source_SOURCE_FILE {
			changed++
		}
	}
	said := strs.Count(len(all), "setting")
	if changed > 0 {
		said += ", " + strconv.Itoa(changed) + " changed"
	}
	return said
}

// detail returns the lines under the list about the selected row, never repeating what the row or the first line says
func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.hook != nil:
		return p.hookFacts(r.hook)
	case r.folder != nil:
		return p.folderFacts(r.folder)
	case r.webhook != nil:
		return p.webhookFacts(r.webhook)
	case r.addHook:
		lines := []string{"Your own command that runs when the agent acts, such as a check before each tool call."}
		if roots := p.listing.GetRoots(); p.listing.GetFoldersOn() && len(roots) > 0 {
			lines = append(lines, render.Dim("A folder with a HOOK.yaml dropped in "+roots[0]+" adds a hook too, once you allow it.", t))
		}
		return lines
	case r.addWebhook:
		return []string{"Send agent events to a URL, such as a webhook for your team's bot."}
	case r.act != nil:
		return []string{r.act.about}
	case r.setting != nil:
		return p.options.Detail(r.setting)
	case r.section != "":
		return []string{strs.Full(p.options.Info(r.section).GetDescription())}
	}
	return nil
}

// hookFacts returns the lines under the list about a hook: what its event is, and what its state means for it
func (p *page) hookFacts(hook *hooksv1.Hook) []string {
	t := p.kit.Env.Theme
	lines := []string{strs.Full(shellconfig.PointOf(hook.GetEvent()).About)}
	switch {
	case hook.GetChanged():
		changed := strs.Line("Its script changed " + strs.On(hook.GetChangedNow().AsTime()))
		lines = append(lines, render.Warm(changed+", after you allowed it. It still runs.", t))
	case hook.GetUnasked():
		lines = append(lines, "It runs because Run without asking is on.")
	case !hook.GetAllowed():
		lines = append(lines, "It doesn't run until you allow it.")
	}
	if hook.GetUnfired() {
		lines = append(lines, render.Warm(neverFired, t))
	}
	return append(lines, p.lastLines(hook.GetLast())...)
}

// webhookFacts returns the lines under the list about a webhook: why it posts nothing, and the events nothing fires. Its address and events
// follow as facts.
func (p *page) webhookFacts(webhook *hooksv1.Webhook) []string {
	var lines []string
	if why := webhook.GetUnsigned(); why != "" {
		lines = []string{render.Warm("It posts nothing, because "+why+". Set it in the profile's .env.", p.kit.Env.Theme)}
	}
	return append(lines, p.unfiredLines(webhook.GetUnfired())...)
}

// hints returns the buttons for the selected row: what enter does, the hook keys on a hook, remove where a row can be removed, then add
func (p *page) hints(i int) []wm.Hint {
	add := wm.Hint{Action: "hub.add", Label: "add"}
	if i < 0 || i >= len(p.rows) {
		return []wm.Hint{add}
	}
	switch r := p.rows[i]; {
	case r.hook != nil:
		allow := "allow"
		if r.hook.GetState() == "Allowed" && !r.hook.GetUnasked() {
			allow = "stop allowing"
		}
		return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "hooks.allow", Label: allow}, {Action: "hooks.test", Label: "test"},
			{Action: "hooks.check", Label: "check"}, {Action: "hub.remove", Label: "remove"}, add}
	case r.folder != nil:
		return p.folderHints(r.folder)
	case r.webhook != nil:
		return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "hub.remove", Label: "remove"}, add}
	case r.addHook, r.addWebhook:
		return []wm.Hint{{Action: "hub.use", Label: "add"}}
	case r.act != nil:
		return []wm.Hint{{Action: "hub.use", Label: r.act.verb}, add}
	case r.setting != nil:
		return append(p.options.Hints(r.setting), add)
	}
	return []wm.Hint{{Action: "hub.use", Label: "open"}, add}
}

// What enter does on a row
func (p *page) use(l *cards.List, r row) tea.Cmd {
	switch {
	case r.hook != nil:
		return p.hookPage(r.hook.GetEvent(), r.hook.GetCommand())
	case r.folder != nil:
		return p.folderPage(r.folder.GetName())
	case r.webhook != nil:
		return p.webhookPage(r.webhook.GetKey())
	case r.addHook:
		return p.addHook()
	case r.addWebhook:
		return p.addWebhook()
	case r.act != nil:
		return r.act.run(l)
	case r.setting != nil:
		return p.options.Change(r.setting)
	case r.section != "":
		return p.sectionPage(r.section)
	}
	_, open, _ := p.options.Advanced(hooksconfig.Key)
	return open()
}

// What ctrl+d does on a row: removes a hook or a webhook after a question, or puts a changed option back to its default
func (p *page) remove(l *cards.List, r row) tea.Cmd {
	switch {
	case r.hook != nil:
		return p.removeHook(l, r.hook)
	case r.webhook != nil:
		return p.removeWebhook(l, r.webhook)
	case r.setting != nil:
		return p.options.Reset(l, r.setting)
	}
	return nil
}

// withHook runs an action on the hook or hook folder in the selected row, and does nothing on any other row or on a folder when the action
// has no folder handler
func (p *page) withHook(do func(l *cards.List, hook *hooksv1.Hook) tea.Cmd, folder func(l *cards.List, f *hooksv1.Folder) tea.Cmd) func(*cards.List,
	int) tea.Cmd {
	return func(l *cards.List, i int) tea.Cmd {
		switch {
		case i < 0 || i >= len(p.rows):
			return nil
		case p.rows[i].hook != nil:
			return do(l, p.rows[i].hook)
		case p.rows[i].folder != nil && folder != nil:
			return folder(l, p.rows[i].folder)
		}
		return nil
	}
}

// Sends one hook change, shows the hooks in the answer and says what was done. Then runs once the change is saved
func (p *page) change(send func(ctx context.Context) (*hooksv1.ChangeResponse, error), then func(response *hooksv1.ChangeResponse) tea.Cmd) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*hooksv1.ChangeResponse, error) {
		return send(p.kit.Env.Ctx)
	}, func(response *hooksv1.ChangeResponse) tea.Cmd {
		p.listing = response.GetHooks()
		p.refresh()
		cmds := []tea.Cmd{p.hub.Done(response.GetSaid())}
		if then != nil {
			cmds = append(cmds, then(response))
		}
		return tea.Batch(cmds...)
	})
}

// Lets a hook run after the question, or stops an allowed one at once
func (p *page) toggle(l *cards.List, hook *hooksv1.Hook) tea.Cmd {
	if hook.GetState() == "Allowed" && !hook.GetUnasked() {
		return p.change(func(ctx context.Context) (*hooksv1.ChangeResponse, error) {
			return p.service.Revoke(ctx, &hooksv1.RevokeRequest{Profile: p.profile, Event: hook.GetEvent(), Command: hook.GetCommand()})
		}, nil)
	}
	l.Confirm(cards.Question{Text: "Allow " + hook.GetCommand() + " to run on " + shellconfig.PointOf(hook.GetEvent()).Title + "? It runs with your full " +
		"rights each time.", Verb: "Allow"}, func() tea.Cmd {
		return p.change(func(ctx context.Context) (*hooksv1.ChangeResponse, error) {
			return p.service.Allow(ctx, &hooksv1.AllowRequest{Profile: p.profile, Event: hook.GetEvent(), Command: hook.GetCommand()})
		}, nil)
	})
	return nil
}

// Takes a hook out after the question, back on the page
func (p *page) removeHook(l *cards.List, hook *hooksv1.Hook) tea.Cmd {
	l.Confirm(cards.Question{Text: "Remove " + hook.GetCommand() + " from " + shellconfig.PointOf(hook.GetEvent()).Title + "? It no longer runs, and " +
		"its script stays on this computer.", Verb: "Remove", Deletes: true}, func() tea.Cmd {
		return p.change(func(ctx context.Context) (*hooksv1.ChangeResponse, error) {
			return p.service.Remove(ctx, &hooksv1.RemoveRequest{Profile: p.profile, Event: hook.GetEvent(), Command: hook.GetCommand()})
		}, func(*hooksv1.ChangeResponse) tea.Cmd {
			return p.hub.PopTo(p.list)
		})
	})
	return nil
}

// Takes a webhook out after the question, back on the page
func (p *page) removeWebhook(l *cards.List, webhook *hooksv1.Webhook) tea.Cmd {
	l.Confirm(cards.Question{Text: "Remove the webhook to " + webhook.GetUrl() + "? The address is no longer told what the agent does.",
		Verb: "Remove", Deletes: true}, func() tea.Cmd {
		p.hub.Busy("Saving...")
		return tui.Call(p.hub, func() (*hooksv1.ChangeResponse, error) {
			return p.service.RemoveWebhook(p.kit.Env.Ctx, &hooksv1.RemoveWebhookRequest{Profile: p.profile, Key: webhook.GetKey()})
		}, func(response *hooksv1.ChangeResponse) tea.Cmd {
			p.listing = response.GetHooks()
			p.refresh()
			return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(response.GetSaid()), p.options.Load(nil))
		})
	})
	return nil
}

// Lets every hook that waits for it run, after the question
func (p *page) acceptAll() tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*hooksv1.AcceptResponse, error) {
		return p.service.Accept(p.kit.Env.Ctx, &hooksv1.AcceptRequest{Profile: p.profile})
	}, func(response *hooksv1.AcceptResponse) tea.Cmd {
		return tea.Batch(p.load(), p.hub.Done("Allowed "+strs.Count(int(response.GetAllowed()), "hook")+"."))
	})
}

// eventWords joins the event titles for a sentence
func eventWords(events []string) string {
	titles := make([]string, len(events))
	for i, event := range events {
		titles[i] = shellconfig.PointOf(event).Title
	}
	return strs.And(titles)
}
