// Hooks screen for viewing, adding, approving, testing, and configuring hooks, folders, and webhooks.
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

// Screen is the ID for the Hooks screen.
const Screen = "hooks"

// hooksContext is the keymap context for hook rows.
const hooksContext = "hooks"

var actions = []keys.Action{
	{ID: "hooks.allow", Context: hooksContext, Label: "allow", Doc: "Allow or revoke the selected hook", Default: []string{"t"}},
	{ID: "hooks.test", Context: hooksContext, Label: "test", Doc: "Test the selected hook with a sample event", Default: []string{"r"}},
	{ID: "hooks.check", Context: hooksContext, Label: "check", Doc: "Check the selected hook's permissions, integrity and response",
		Default: []string{"c"}},
}

// List section headings for webhooks and options.
const (
	webhooksGroup = "Webhooks"
	optionsGroup  = "Options"
)

// Screen argument prefixes and action names.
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

// page manages the Hooks screen state and child views for one profile.
type page struct {
	kit      *tui.Kit
	service  hooksv1connect.HooksServiceClient
	settings configv1connect.ConfigServiceClient
	tools    *tools
	// Profile name shown, or empty to use the active profile.
	profile string
	hub     *cards.Hub
	list    *cards.List
	options *configapp.Rows
	listing *hooksv1.ListResponse
	loaded  bool
	err     error
	// Current list rows.
	rows []row
	// Open child views refreshed with the main list.
	views cards.Watched
	// Row key to focus after the next reload.
	focus string
	// Monotonic sequence counters discarding out-of-order read responses.
	asked, heard uint64
}

// row represents one entry in the Hooks list.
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

// act describes an actionable row or button on a Hooks or detail page.
type act struct {
	title, about, verb string
	opens              bool
	run                func(l *cards.List) tea.Cmd
	state              string
	lines              []string
}

// open initializes the Hooks list, loads tools and options, and opens any requested subview.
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
				p.hub.Busy("Loading hooks...")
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
	// Load options before handling the screen argument, which may open an options section.
	// Tool metadata is optional for displaying friendly titles, so continue on error.
	titles := p.tools.load(p.kit, p.profile, func(error) tea.Cmd {
		p.refresh()
		return nil
	})
	return tea.Batch(cmd, titles, p.options.Load(func() tea.Cmd {
		return p.read(func() tea.Cmd { return p.reach(strings.TrimSpace(argument)) })
	}))
}

// reach opens a subview or flow matching the screen argument.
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
	return p.hub.Fail("No item named " + argument + " on the Hooks page.")
}

// load refreshes the hooks list.
func (p *page) load() tea.Cmd { return p.read(nil) }

// apply stores a direct mutation response listing and advances sequence counters past older in-flight reads.
func (p *page) apply(listing *hooksv1.ListResponse) {
	p.asked++
	p.heard = p.asked
	p.err, p.loaded, p.listing = nil, true, listing
}

// read fetches hooks from the server, runs then, and displays new read errors as toasts.
func (p *page) read(then func() tea.Cmd) tea.Cmd {
	p.asked++
	at := p.asked
	return tui.Async(func() func() tea.Cmd {
		listing, err := p.service.List(p.kit.Env.Ctx, &hooksv1.ListRequest{Profile: p.profile})
		return func() tea.Cmd {
			if at <= p.heard {
				if then != nil && err == nil && p.loaded && p.err == nil {
					return then()
				}
				return nil
			}
			p.heard = at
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

// refresh updates the main list and child views and applies any pending row focus.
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

// focusOf returns the focus key for row r.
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

// hook returns the loaded hook matching event and command, or nil.
func (p *page) hook(event, command string) *hooksv1.Hook {
	for _, hook := range p.listing.GetHooks() {
		if hook.GetEvent() == event && hook.GetCommand() == command {
			return hook
		}
	}
	return nil
}

// webhook returns the loaded webhook matching key, or nil.
func (p *page) webhook(key string) *hooksv1.Webhook {
	for _, webhook := range p.listing.GetWebhooks() {
		if webhook.GetKey() == key {
			return webhook
		}
	}
	return nil
}

// sorted returns hooks ordered by event display position.
func (p *page) sorted() []*hooksv1.Hook {
	shell := slices.Clone(p.listing.GetHooks())
	slices.SortStableFunc(shell, func(a, b *hooksv1.Hook) int { return shellconfig.Place(a.GetEvent()) - shellconfig.Place(b.GetEvent()) })
	return shell
}

// order builds the flat list of rows for the Hooks page.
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

// acts builds bulk action rows for approving pending hooks, checking, and testing.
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
		out = append(out, &act{title: "Accept", about: "Approve all pending hooks to run with your user permissions.", verb: "allow",
			run: func(l *cards.List) tea.Cmd {
				l.Confirm(cards.Question{Text: "Approve " + strs.Count(waiting, "hook") + "? Each runs with your user permissions when its event fires.",
					Verb: "Allow"}, p.acceptAll)
				return nil
			}})
	}
	return append(out,
		&act{title: "Check", about: "Verify that every hook is runnable, approved, unchanged, and returns valid output.", verb: "check",
			run: func(*cards.List) tea.Cmd { return p.checkAll() }},
		&act{title: "Test", about: "Run all hooks for an event once using a sample payload.", verb: "test", opens: true,
			run: func(*cards.List) tea.Cmd { return p.testEvent() }})
}

// group returns the section heading for row r.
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

// cells formats display columns for row r.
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

// hookState colors a hook status label.
func hookState(state string, t theme.Theme) string {
	switch state {
	case "Allowed":
		return render.Good(state, t)
	case "Not allowed":
		return render.Warm(state, t)
	}
	return render.Bad(state, t)
}

// webhookState dims unsigned webhook status labels.
func webhookState(webhook *hooksv1.Webhook, t theme.Theme) string {
	if webhook.GetSigned() {
		return webhook.GetState()
	}
	return render.Dim(webhook.GetState(), t)
}

// inside summarizes setting counts and file overrides for a subsection.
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

// detail returns detail pane lines for row r.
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
		lines := []string{"Custom command run on agent events, such as a pre-tool check."}
		if roots := p.listing.GetRoots(); p.listing.GetFoldersOn() && len(roots) > 0 {
			lines = append(lines, render.Dim("Subfolders with a HOOK.yaml in "+roots[0]+" also register hooks once approved.", t))
		}
		return lines
	case r.addWebhook:
		return []string{"Send agent events to a URL, such as a team notification webhook."}
	case r.act != nil:
		return []string{r.act.about}
	case r.setting != nil:
		return p.options.Detail(r.setting)
	case r.section != "":
		return []string{strs.Full(p.options.Info(r.section).GetDescription())}
	}
	return nil
}

// hookFacts formats detail lines describing a hook's event, approval state, and last run.
func (p *page) hookFacts(hook *hooksv1.Hook) []string {
	t := p.kit.Env.Theme
	lines := []string{strs.Full(shellconfig.PointOf(hook.GetEvent()).About)}
	switch {
	case hook.GetChanged():
		changed := strs.Line("Script changed " + strs.On(hook.GetChangedNow().AsTime()))
		lines = append(lines, render.Warm(changed+" after approval. It still runs.", t))
	case hook.GetUnasked():
		lines = append(lines, "Runs automatically because Automatic approval is enabled.")
	case !hook.GetAllowed():
		lines = append(lines, "Disabled until approved.")
	}
	if hook.GetUnfired() {
		lines = append(lines, render.Warm(neverFired, t))
	}
	return append(lines, p.lastLines(hook.GetLast())...)
}

// webhookFacts formats detail lines for a webhook's signing status and unfired events.
func (p *page) webhookFacts(webhook *hooksv1.Webhook) []string {
	var lines []string
	if why := webhook.GetUnsigned(); why != "" {
		lines = []string{render.Warm("No events posted because "+why+". Set it in the profile .env.", p.kit.Env.Theme)}
	}
	return append(lines, p.unfiredLines(webhook.GetUnfired())...)
}

// hints returns key hints for the row at index i.
func (p *page) hints(i int) []wm.Hint {
	add := wm.Hint{Action: "hub.add", Label: "add"}
	if i < 0 || i >= len(p.rows) {
		return []wm.Hint{add}
	}
	switch r := p.rows[i]; {
	case r.hook != nil:
		allow := "allow"
		if r.hook.GetState() == "Allowed" && !r.hook.GetUnasked() {
			allow = "revoke"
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

// use handles the primary action on row r.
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

// remove handles deleting a hook or webhook or resetting a setting.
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

// withHook runs a hook or folder handler on the selected row.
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

// change executes a mutation RPC, updates the listing, and runs then.
func (p *page) change(send func(ctx context.Context) (*hooksv1.ChangeResponse, error), then func(response *hooksv1.ChangeResponse) tea.Cmd) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*hooksv1.ChangeResponse, error) {
		return send(p.kit.Env.Ctx)
	}, func(response *hooksv1.ChangeResponse) tea.Cmd {
		p.apply(response.GetHooks())
		p.refresh()
		cmds := []tea.Cmd{p.hub.Done(response.GetSaid())}
		if then != nil {
			cmds = append(cmds, then(response))
		}
		return tea.Batch(cmds...)
	})
}

// toggle approves or revokes a hook.
func (p *page) toggle(l *cards.List, hook *hooksv1.Hook) tea.Cmd {
	if hook.GetState() == "Allowed" && !hook.GetUnasked() {
		return p.change(func(ctx context.Context) (*hooksv1.ChangeResponse, error) {
			return p.service.Revoke(ctx, &hooksv1.RevokeRequest{Profile: p.profile, Event: hook.GetEvent(), Command: hook.GetCommand()})
		}, nil)
	}
	l.Confirm(cards.Question{Text: "Allow " + hook.GetCommand() + " to run on " + shellconfig.PointOf(hook.GetEvent()).Title + "? It runs with your user " +
		"permissions each time.", Verb: "Allow"}, func() tea.Cmd {
		return p.change(func(ctx context.Context) (*hooksv1.ChangeResponse, error) {
			return p.service.Allow(ctx, &hooksv1.AllowRequest{Profile: p.profile, Event: hook.GetEvent(), Command: hook.GetCommand()})
		}, nil)
	})
	return nil
}

// removeHook confirms and removes a hook from config.
func (p *page) removeHook(l *cards.List, hook *hooksv1.Hook) tea.Cmd {
	l.Confirm(cards.Question{Text: "Remove " + hook.GetCommand() + " from " + shellconfig.PointOf(hook.GetEvent()).Title + "? It will no longer run, " +
		"and its script remains on disk.", Verb: "Remove", Deletes: true}, func() tea.Cmd {
		return p.change(func(ctx context.Context) (*hooksv1.ChangeResponse, error) {
			return p.service.Remove(ctx, &hooksv1.RemoveRequest{Profile: p.profile, Event: hook.GetEvent(), Command: hook.GetCommand()})
		}, func(*hooksv1.ChangeResponse) tea.Cmd {
			return p.hub.PopTo(p.list)
		})
	})
	return nil
}

// removeWebhook confirms and removes a webhook from config.
func (p *page) removeWebhook(l *cards.List, webhook *hooksv1.Webhook) tea.Cmd {
	l.Confirm(cards.Question{Text: "Remove the webhook to " + webhook.GetUrl() + "? Events will no longer be posted to this URL.",
		Verb: "Remove", Deletes: true}, func() tea.Cmd {
		p.hub.Busy("Saving...")
		return tui.Call(p.hub, func() (*hooksv1.ChangeResponse, error) {
			return p.service.RemoveWebhook(p.kit.Env.Ctx, &hooksv1.RemoveWebhookRequest{Profile: p.profile, Key: webhook.GetKey()})
		}, func(response *hooksv1.ChangeResponse) tea.Cmd {
			p.apply(response.GetHooks())
			p.refresh()
			return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(response.GetSaid()), p.options.Load(nil))
		})
	})
	return nil
}

// acceptAll approves all pending hooks.
func (p *page) acceptAll() tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*hooksv1.AcceptResponse, error) {
		return p.service.Accept(p.kit.Env.Ctx, &hooksv1.AcceptRequest{Profile: p.profile})
	}, func(response *hooksv1.AcceptResponse) tea.Cmd {
		return tea.Batch(p.load(), p.hub.Done("Allowed "+strs.Count(int(response.GetAllowed()), "hook")+"."))
	})
}

// eventWords joins event titles into a readable list.
func eventWords(events []string) string {
	titles := make([]string, len(events))
	for i, event := range events {
		titles[i] = shellconfig.PointOf(event).Title
	}
	return strs.And(titles)
}
