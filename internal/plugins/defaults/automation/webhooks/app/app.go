// Package app implements the Webhooks TUI screen for managing endpoints, test events, and delivery history.
package app

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/app/known"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	webhooksconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	runnerapp "github.com/nickheyer/icebath/v2/internal/runner/app"
	runnerconfig "github.com/nickheyer/icebath/v2/internal/runner/config"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1/skillsv1connect"
	webhooksv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1/webhooksv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/runner/v1/runnerv1connect"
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

// Screen is the webhooks screen ID.
const Screen = "webhooks"

const hooksContext = "webhooks"

var hookKeys = []keys.Action{
	{ID: "webhooks.test", Context: hooksContext, Label: "test", Doc: "Send a test event to the selected webhook", Default: []string{"t"}},
	{ID: "webhooks.events", Context: hooksContext, Label: "events", Doc: "Show events received by the selected webhook", Default: []string{"e"}},
}

// Screen navigation arguments for opening the add form or events list directly.
const (
	argAdd    = "add"
	argEvents = "events"
)

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service, runners := webhooksv1connect.NewWebhooksServiceClient(conn), runnerv1connect.NewRunnerServiceClient(conn)
	skills, tools := skillsv1connect.NewSkillsServiceClient(conn), toolsv1connect.NewToolServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupAutomation,
		Order:   57,
		Title:   "Webhooks",
		Short:   "Run the agent when a webhook receives an event",
		Slash:   []string{"webhooks"},
		Usage:   "[@profile] [add|events]",
		Actions: hookKeys,
		Where:   map[string]string{hooksContext: "webhooks"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			return (&page{kit: kit, service: service, runners: runners, skills: skills, tools: tools, profile: name}).open(rest)
		},
	}}
}

// page manages the webhooks list screen for one profile.
type page struct {
	kit     *tui.Kit
	service webhooksv1connect.WebhooksServiceClient
	runners runnerv1connect.RunnerServiceClient
	// Used to populate skill and toolset pickers in the webhook form.
	skills skillsv1connect.SkillsServiceClient
	tools  toolsv1connect.ToolServiceClient
	// Target profile name, or empty to use the active profile.
	profile  string
	hub      *cards.Hub
	list     *cards.List
	hooks    []*webhooksv1.Hook
	listener *webhooksv1.Listener
	// Picker options loaded from the server for scheduled jobs, webhook kinds, and signature schemes.
	jobs    []*webhooksv1.Job
	kinds   []*webhooksv1.Kind
	schemes []*webhooksv1.Scheme
	loaded  bool
	err     error
	// Cached list rows and generation counter for table memoization.
	rows  []row
	gen   int
	table table
	// Request sequence numbers used to discard stale async responses.
	asked, heard int
	// True while a load is showing the busy indicator.
	reading bool
	// Human-readable delivery destination labels, fetched on first load.
	places runnerapp.Places
}

// table memoizes formatted list rows across renders.
// Clock-relative cells refresh each second; if text is unchanged within the same minute,
// the previous slice is reused to preserve selection and avoid unnecessary redraws.
type table struct {
	ok   bool
	gen  int
	look theme.ID
	at   time.Time
	rows [][]string
}

// of returns cached rows if gen, theme, and clock interval match, or rebuilds them via build.
func (t *table) of(gen int, look theme.ID, clocked bool, build func() [][]string) [][]string {
	now := time.Now()
	same := t.ok && t.gen == gen && t.look == look
	if same && (!clocked || now.Sub(t.at) < time.Second) {
		return t.rows
	}
	rows := build()
	if same && now.Truncate(time.Minute).Equal(t.at.Truncate(time.Minute)) &&
		slices.EqualFunc(rows, t.rows, func(a, b []string) bool { return slices.Equal(a, b) }) {
		t.at = now
		return t.rows
	}
	t.ok, t.gen, t.look, t.at, t.rows = true, gen, look, now, rows
	return rows
}

// send executes an async RPC call while disabling form submission until it completes.
// Errors display a toast without clearing the form; pass a nil form when not submitting from one.
func send[R any](hub *cards.Hub, form *cards.Form, call func() (R, error), then func(result R) tea.Cmd) tea.Cmd {
	if form != nil {
		form.SetBusy(true)
	}
	return tui.Async(func() func() tea.Cmd {
		result, err := call()
		return func() tea.Cmd {
			if form != nil {
				form.SetBusy(false)
			}
			if err != nil {
				return hub.Fail(lang.Reason(err))
			}
			return then(result)
		}
	})
}

// row represents an entry in the webhooks list screen.
type row struct {
	hook     *webhooksv1.Hook
	add      bool
	events   bool
	settings bool
}

func (p *page) open(argument string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Webhooks",
		Glyph:   t.Glyphs.Hook,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{hooksContext},
		Primary: "hub.use",
		Status:  p.status,
		Columns: []render.Column{{}, {}, {}},
		// Rebuild rows when data/theme change or once per second for relative timestamps.
		Rows: func() [][]string {
			return p.table.of(p.gen, p.kit.Env.Theme.ID(), true, func() [][]string {
				cells := make([][]string, len(p.rows))
				for i, r := range p.rows {
					cells[i] = p.cells(r)
				}
				return cells
			})
		},
		Group: func(i int) string {
			if p.rows[i].hook != nil || p.rows[i].add {
				return "Webhooks"
			}
			return "More"
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			return p.detail(p.rows[i])
		},
		Empty: func() string {
			if !p.loaded {
				// The hub footer displays the initial loading spinner.
				return ""
			}
			return tui.Waiting(p.loaded, p.err, "")
		},
		Free:  map[string]bool{"hub.add": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint { return p.hints(i) },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use":    func(_ *cards.List, i int) tea.Cmd { return p.use(p.rows[i]) },
			"hub.add":    func(*cards.List, int) tea.Cmd { return p.add() },
			"hub.edit":   p.withHook(func(hook *webhooksv1.Hook) tea.Cmd { return p.edit(hook, hook.GetKind()) }),
			"hub.remove": p.withHook(p.remove),
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.hub.Busy("Loading webhooks...")
				p.reading = true
				return p.load(nil)
			},
			"webhooks.test":   p.withHook(p.test),
			"webhooks.events": p.withHook(func(hook *webhooksv1.Hook) tea.Cmd { return p.events(hook.GetName()) }),
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.hub.Busy("Loading webhooks...")
	p.reading = true
	var then func() tea.Cmd
	switch strings.TrimSpace(argument) {
	case argAdd:
		then = func() tea.Cmd { return p.add() }
	case argEvents:
		then = func() tea.Cmd { return p.events("") }
	}
	return tea.Batch(cmd, p.load(then))
}

// status returns the footer listener status string for the current host.
func (p *page) status() string {
	l := p.listener
	switch {
	case l == nil || !l.GetEnabled() || !l.GetListening():
		return ""
	case l.GetHere():
		return "Listening at " + l.GetAddress()
	}
	return "Another icebath instance is listening at " + l.GetAddress()
}

// load fetches webhooks and listener state, discarding out-of-order responses, then runs then.
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	read := p.places == nil
	p.asked++
	at := p.asked
	return tui.Async(func() func() tea.Cmd {
		listed, err := p.service.List(p.kit.Env.Ctx, &webhooksv1.ListRequest{Profile: p.profile})
		var places runnerapp.Places
		if read && err == nil {
			// Ignore place lookup failures so they never hide loaded webhooks; retry on next load.
			places, _ = runnerapp.ReadPlaces(p.kit.Env.Ctx, p.runners, p.profile)
		}
		return func() tea.Cmd {
			var cmds []tea.Cmd
			if at > p.heard {
				p.heard = at
				if p.reading {
					p.reading = false
					p.hub.Quiet()
				}
				if places != nil {
					p.places = places
				}
				p.loaded, p.err = true, err
				if err == nil {
					p.hooks, p.listener, p.jobs, p.kinds = listed.GetHooks(), listed.GetListener(), listed.GetJobs(), listed.GetKinds()
					p.schemes = listed.GetSchemes()
				}
				p.rows = p.order()
				p.gen++
				p.list.Refresh()
				if err != nil {
					cmds = append(cmds, p.hub.Fail(lang.Reason(err)))
				}
			}
			if then != nil {
				cmds = append(cmds, then())
			}
			return tea.Batch(cmds...)
		}
	})
}

// order builds the ordered row list after webhooks finish loading.
func (p *page) order() []row {
	if !p.loaded || p.err != nil {
		return nil
	}
	rows := make([]row, 0, len(p.hooks)+3)
	for _, hook := range p.hooks {
		rows = append(rows, row{hook: hook})
	}
	return append(rows, row{add: true}, row{events: true}, row{settings: true})
}

// cells formats the columns for row r.
func (p *page) cells(r row) []string {
	t := p.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch {
	case r.hook != nil:
		return []string{r.hook.GetName(), render.Dim(takes(r.hook), t), state(r.hook, t)}
	case r.add:
		return []string{"Add a webhook", opens, ""}
	case r.events:
		return []string{"Events", opens, render.Dim("All webhooks", t)}
	}
	return []string{"Settings", opens, render.Dim("Listener and event limits", t)}
}

// takes formats the subscribed events or Graph resources for a webhook row.
func takes(hook *webhooksv1.Hook) string {
	if len(hook.GetResources()) > 0 {
		return strs.And(hook.GetResources())
	}
	if len(hook.GetEvents()) == 0 {
		return "every event"
	}
	return strs.And(hook.GetEvents())
}

// state returns the colored status badge for a webhook.
func state(hook *webhooksv1.Hook, t theme.Theme) string {
	switch {
	case hook.GetProblem() != "":
		return render.Bad("Invalid", t)
	case !hook.GetEnabled():
		return render.Dim("Off", t)
	case hook.GetUnsigned():
		return render.Warm("Unsigned", t)
	case hook.GetManaged() != "":
		return render.Good("Managed", t)
	case hook.GetDeclared():
		return render.Good("Declared", t)
	}
	return render.Good("On", t)
}

// does describes the action triggered when hook receives an event.
func (p *page) does(hook *webhooksv1.Hook) string {
	switch {
	case hook.GetCronJob() != "":
		return "Runs job " + cmp.Or(hook.GetCronTitle(), hook.GetCronJob())
	case hook.GetDeliverOnly():
		return "Relays message to " + p.places.Said(hook.GetDeliver())
	}
	return "Runs agent and delivers to " + p.places.Said(hook.GetDeliver())
}

// detail returns the detail lines displayed beneath the list for row r.
func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.hook != nil:
		facts := p.does(r.hook)
		if created := r.hook.GetCreated(); created != nil && !r.hook.GetDeclared() {
			facts += " · Created " + strs.Relative(created.AsTime())
		}
		lines := []string{r.hook.GetUrl(), render.Dim(facts, t)}
		if problem := r.hook.GetProblem(); problem != "" {
			lines = append(lines, render.Bad("Events are rejected until this is fixed: "+problem, t))
		}
		if r.hook.GetDeclared() {
			lines = append(lines, render.Dim("Declared in settings at "+r.hook.GetSetting()+".", t))
		}
		if managed := r.hook.GetManaged(); managed != "" {
			lines = append(lines, render.Dim(managed, t))
		}
		if agent := r.hook.GetAgent(); agent != "" {
			lines = append(lines, render.Warm("Made by the agent in session "+agent+". The agent may change, test, or remove it.", t))
		}
		if r.hook.GetDescription() != "" {
			lines = append(lines, r.hook.GetDescription())
		}
		if r.hook.GetCoalesceKey() != "" {
			lines = append(lines, render.Dim("Events with matching "+r.hook.GetCoalesceKey()+" are grouped after a quiet period.", t))
		}
		for _, detail := range r.hook.GetDetails() {
			lines = append(lines, render.Dim(detail, t))
		}
		if p.kind(r.hook.GetKind()).GetPosted() && !r.hook.GetUnsigned() {
			lines = append(lines, render.Dim("Signature: "+p.scheme(r.hook.GetScheme()).GetTitle()+".", t))
		}
		if until := r.hook.GetPreviousUntil(); until != nil {
			lines = append(lines, render.Warm("Previous secret accepted until "+until.AsTime().Local().Format("Jan 2 15:04")+".", t))
		}
		return lines
	case r.add:
		lines := []string{"Create a webhook URL for external services to post events."}
		if base := p.listener.GetBase(); base != "" {
			lines = append(lines, render.Dim("URL prefix: "+base+".", t))
		}
		for _, kind := range p.kinds {
			if !kind.GetPosted() {
				lines = append(lines, render.Dim("Or use "+kind.GetTitle()+": "+kind.GetAbout()+".", t))
			}
		}
		lines = append(lines, render.Dim("Routes can also be declared in Settings under Webhooks -> Declared routes.", t))
		return lines
	case r.events:
		return []string{"Recent events with their status and outcome."}
	}
	return []string{"Configure listener binding, public URL, and event limits."}
}

// hints returns the action hints for the selected row.
func (p *page) hints(i int) []wm.Hint {
	add := wm.Hint{Action: "hub.add", Label: "add"}
	if i < 0 || i >= len(p.rows) {
		return []wm.Hint{add}
	}
	if p.rows[i].hook != nil {
		return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "webhooks.test"}, {Action: "webhooks.events"},
			{Action: "hub.edit", Label: "edit"}, {Action: "hub.remove", Label: "remove"}, add}
	}
	return []wm.Hint{{Action: "hub.use", Label: "open"}, add}
}

// withHook wraps an action callback to invoke do only when a webhook row is selected.
func (p *page) withHook(do func(hook *webhooksv1.Hook) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if i < 0 || i >= len(p.rows) || p.rows[i].hook == nil {
			return nil
		}
		return do(p.rows[i].hook)
	}
}

// use handles Enter on the selected row.
func (p *page) use(r row) tea.Cmd {
	switch {
	case r.hook != nil:
		return p.menu(r.hook)
	case r.add:
		return p.add()
	case r.events:
		return p.events("")
	}
	return tea.Batch(p.hub.Leave(), p.kit.Open(configapp.Settings, profile.Join(p.profile, webhooksconfig.Key)))
}

// add starts creating a webhook, prompting for the webhook kind if multiple are registered.
func (p *page) add() tea.Cmd {
	if len(p.kinds) < 2 {
		return p.edit(nil, "")
	}
	choices := make([]tui.Choice, 0, len(p.kinds))
	for _, kind := range p.kinds {
		choices = append(choices, tui.Choice{ID: kind.GetName(), Title: kind.GetTitle(), Detail: kind.GetAbout()})
	}
	return p.kit.PickFrom(p.hub, "New webhook", []string{"Choose how this webhook receives events"}, "Pick", choices, "", func(choice tui.Choice) tea.Cmd {
		return p.edit(nil, choice.ID)
	})
}

// kind returns the listed Kind for name, defaulting to signed events if missing.
func (p *page) kind(name string) *webhooksv1.Kind {
	for _, kind := range p.kinds {
		if kind.GetName() == name {
			return kind
		}
	}
	return &webhooksv1.Kind{Name: name, Title: "Signed events", Posted: true}
}

// scheme returns the listed signature Scheme for name, defaulting to "auto".
func (p *page) scheme(name string) *webhooksv1.Scheme {
	for _, scheme := range p.schemes {
		if scheme.GetName() == name {
			return scheme
		}
	}
	return &webhooksv1.Scheme{Name: "auto", Title: "Any", About: "Accept any supported signature scheme"}
}

// schemeChoices returns form choices for available signature schemes.
func (p *page) schemeChoices() []cards.Choice {
	var choices []cards.Choice
	for _, scheme := range p.schemes {
		choices = append(choices, cards.Choice{Value: scheme.GetName(), Label: scheme.GetTitle() + " · " + scheme.GetAbout()})
	}
	if len(choices) == 0 {
		choices = []cards.Choice{{Value: "auto", Label: "Any"}}
	}
	return choices
}

// sender opens a help page describing how external senders sign requests for hook.
func (p *page) sender(hook *webhooksv1.Hook) tea.Cmd {
	t := p.kit.Env.Theme
	blocks := [][]string{{"How senders sign events posted to " + hook.GetName() + " (" + p.scheme(hook.GetScheme()).GetTitle() + ")."}}
	for _, line := range hook.GetSender() {
		blocks = append(blocks, []string{line})
	}
	lines := render.Blocks(append(blocks, []string{render.Dim("Use the secret shown when the webhook was created or rotated. "+
		"Rotate the secret to generate a replacement.", t)})...)
	return p.hub.Push(cards.NewPage(p.kit.Env, cards.PageSpec{Title: "Signing for " + hook.GetName(), Key: "webhooks.sender",
		Lines: func(int) []string { return lines }}))
}

// menu opens the action menu for hook.
func (p *page) menu(hook *webhooksv1.Hook) tea.Cmd {
	toggle := tui.Choice{ID: "toggle", Title: "Disable", Detail: "Reject events until re-enabled"}
	if !hook.GetEnabled() {
		toggle = tui.Choice{ID: "toggle", Title: "Enable", Detail: "Accept events again"}
	}
	choices := []tui.Choice{
		{ID: "edit", Title: "Edit", Detail: "Change event filters, actions and delivery"},
		{ID: "test", Title: "Test", Detail: "Send a signed test event"},
		{ID: "events", Title: "Events", Detail: "View recent events and results"},
		toggle,
	}
	lines := []string{hook.GetUrl()}
	if hook.GetDeclared() {
		// Declared routes are edited in Settings; managed routes are read-only. Neither can be deleted or rotated here.
		choices = choices[1:3]
		lines = append(lines, "Declared in settings at "+hook.GetSetting()+".")
		if hook.GetManaged() == "" {
			choices = append([]tui.Choice{{ID: "settings", Title: "Edit in Settings", Detail: "View configuration, status and secret"}},
				choices...)
		} else {
			lines = append(lines, hook.GetManaged())
		}
	}
	switch {
	case !p.kind(hook.GetKind()).GetPosted():
		choices = append(choices, tui.Choice{ID: "renew", Title: "Renew", Detail: "Create or renew subscriptions"})
	case !hook.GetUnsigned() && hook.GetDeclared():
		choices = append(choices, tui.Choice{ID: "sender", Title: "How to sign", Detail: "Headers for custom senders"})
	case !hook.GetUnsigned():
		choices = append(choices, tui.Choice{ID: "sender", Title: "How to sign", Detail: "Headers for custom senders"},
			tui.Choice{ID: "rotate", Title: "Rotate", Detail: "Generate a secret shown once. The old secret remains valid temporarily"})
	}
	if !hook.GetDeclared() {
		choices = append(choices, tui.Choice{ID: "remove", Title: "Remove", Detail: "Delete the webhook and its event history", Group: "Danger"})
	}
	return p.kit.PickFrom(p.hub, hook.GetName(), lines, "Open", choices, "", func(choice tui.Choice) tea.Cmd {
		switch choice.ID {
		case "settings":
			return tea.Batch(p.hub.Leave(), p.kit.Open(configapp.Settings, profile.Join(p.profile, webhooksconfig.Routes)))
		case "edit":
			return p.edit(hook, hook.GetKind())
		case "renew":
			return p.renew(hook)
		case "test":
			return p.test(hook)
		case "events":
			return p.events(hook.GetName())
		case "toggle":
			changed := proto.Clone(hook).(*webhooksv1.Hook)
			changed.Enabled = !hook.GetEnabled()
			return p.save(nil, changed, hook.GetName(), "")
		case "rotate":
			return p.rotate(hook)
		case "sender":
			return p.sender(hook)
		case "remove":
			return p.remove(hook)
		}
		return nil
	})
}

func yamlOf(value string) string {
	out, _ := yaml.Marshal(value)
	return strings.TrimSpace(string(out))
}

func fromYAML(value string) string {
	var out string
	yaml.Unmarshal([]byte(value), &out)
	return out
}

// edit opens the webhook form (or a creation form when hook is nil) after loading skills and toolsets.
func (p *page) edit(hook *webhooksv1.Hook, kindName string) tea.Cmd {
	p.hub.Busy("Loading skills and toolsets...")
	return tui.Async(func() func() tea.Cmd {
		skills := known.Skills(p.kit.Env.Ctx, p.skills, p.profile)
		toolsets := known.Toolsets(p.kit.Env.Ctx, p.tools, p.profile)
		return func() tea.Cmd {
			p.hub.Quiet()
			return p.form(hook, kindName, skills, toolsets)
		}
	})
}

// noToolsets restricts webhook runs from using any tools.
var noToolsets = cards.Choice{Value: "none", Label: "None", Meaning: "Runs cannot use any tools."}

// graphChanges lists the change types supported by Microsoft Graph subscriptions.
var graphChanges = []cards.Choice{{Value: "created", Label: "Created"}, {Value: "updated", Label: "Updated"},
	{Value: "deleted", Label: "Deleted"}}

// form builds the edit/create form for hook, including kind-specific fields.
func (p *page) form(hook *webhooksv1.Hook, kindName string, skills, toolsets []cards.Choice) tea.Cmd {
	creating := hook == nil
	if creating {
		hook = &webhooksv1.Hook{Enabled: true, Deliver: "notice", Kind: kindName}
	}
	kind := p.kind(kindName)
	posted := kind.GetPosted()
	held := ""
	switch {
	case hook.GetRestricted() && len(hook.GetToolsets()) > 0:
		held = cards.ItemsValue(hook.GetToolsets())
	case hook.GetRestricted():
		held = cards.ItemsValue([]string{noToolsets.Value})
	}
	number := func(n int32) string {
		if n <= 0 {
			return ""
		}
		return strconv.Itoa(int(n))
	}
	said := func(value string) string { return p.places.Said(value) }
	fields := []cards.Field{
		{ID: "name", Label: "Name", Value: hook.GetName(), Required: true,
			Help: "This name is the last part of the webhook URL. Use lowercase letters, digits, hyphens or underscores."},
		{ID: "description", Label: "About", Value: hook.GetDescription()},
		{ID: "events", Label: "Events", Kind: cards.FieldList, Value: cards.ItemsValue(hook.GetEvents()), Adding: "Add an event type",
			Help: "Event types to accept, using the sender's names. Leave empty to accept all."},
	}
	if !posted {
		fields[0].Help = "Use lowercase letters, digits, hyphens or underscores."
		fields = append(fields,
			cards.Field{ID: "resources", Label: "Resources", Kind: cards.FieldList, Value: cards.ItemsValue(hook.GetResources()), Required: true,
				Adding: "Add a resource", Help: "Microsoft Graph resources to subscribe to, using Graph's resource paths."},
			cards.Field{ID: "changes", Label: "Changes", Kind: cards.FieldList, Value: cards.ItemsValue(hook.GetChanges()), Choices: graphChanges,
				Help: "Leave empty to receive all change types."},
			cards.Field{ID: "resource_data", Label: "Content", Kind: cards.FieldBool, Value: strconv.FormatBool(hook.GetResourceData()),
				More: true, Help: "Include the changed content in each notification, encrypted for this computer, where Graph allows it."})
	}
	fields = append(fields, []cards.Field{
		{ID: "prompt", Label: "Prompt", Value: hook.GetPrompt(), Help: "The agent's prompt. {fields} are filled in from the event."},
		{ID: "deliver", Label: "Deliver", Kind: cards.FieldChoice, Value: hook.GetDeliver(), Picked: true, Says: said},
		{ID: "enabled", Label: "On", Kind: cards.FieldBool, Value: strconv.FormatBool(hook.GetEnabled())},
		{ID: "skills", Label: "Skills", Kind: cards.FieldList, Value: cards.ItemsValue(hook.GetSkills()), Choices: skills, More: true,
			Adding: "Add a skill"},
		{ID: "writable", Label: "Writable folders", Kind: cards.FieldList, Value: cards.ItemsValue(hook.GetWritable()), Path: cards.PathFolder,
			Served: true, Adding: "Add a folder", Help: "Folders where runs may write."},
		{ID: "deliver_only", Label: "Relay", Kind: cards.FieldBool, Value: strconv.FormatBool(hook.GetDeliverOnly()), More: true,
			Help: "Deliver the prompt directly, without running the agent."},
		{ID: "mirror", Label: "Mirror to chat", Kind: cards.FieldBool, Value: strconv.FormatBool(hook.GetMirror()), More: true,
			Help: "Also add each delivered message to the receiving chat's history, so a reply there continues from it."},
		{ID: "cron_job", Label: "Job", Kind: cards.FieldChoice, Value: hook.GetCronJob(), Choices: p.jobChoices(hook.GetCronJob()), Unset: true,
			More: true,
			Help: "Pass each event to this scheduled job instead of starting a separate run."},
		{ID: "script", Label: "Script", Value: hook.GetScript(), More: true,
			Help: "A script from the profile's scripts folder that reads each event and can drop or rewrite it."},
		{ID: "filters", Label: "Filters", Value: hook.GetFilters(), More: true, Help: "JSON filters that each event must pass."},
		{ID: "coalesce_key", Label: "Group", Value: hook.GetCoalesceKey(), More: true,
			Help: "Choose an event field. Events that arrive close together with the same value trigger one run."},
		{ID: "coalesce_window", Label: "Quiet period", Kind: cards.FieldNumber, Value: number(cmp.Or(hook.GetCoalesceWindow(), webhooksconfig.CoalesceWindow)),
			Unit: "seconds", More: true, Help: "How long to wait after the most recent event in a group before starting the run."},
		{ID: "coalesce_max_wait", Label: "Maximum wait", Kind: cards.FieldNumber,
			Value: number(cmp.Or(hook.GetCoalesceMaxWait(), webhooksconfig.CoalesceMaxWait)), Unit: "seconds",
			More: true, Help: "How long to wait after the first event, even if more events keep arriving."},
		{ID: "toolsets", Label: "Toolsets", Kind: cards.FieldList, Value: held, Choices: append([]cards.Choice{noToolsets}, toolsets...),
			More: true, Adding: "Add a toolset", Help: "The only toolsets runs may use."},
	}...)
	if posted {
		// New webhooks default to timestamped generic signatures; an existing webhook keeps the scheme it has.
		scheme := cmp.Or(hook.GetScheme(), "auto")
		if creating {
			scheme = cmp.Or(hook.GetScheme(), "generic")
		}
		fields = append(fields, cards.Field{ID: "scheme", Label: "Signature", Kind: cards.FieldChoice, Value: scheme,
			Choices: p.schemeChoices(), More: true,
			Help: "How the sender signs each event. Any accepts all schemes; a specific scheme requires that scheme. " +
				"For custom senders, use Generic (see How to sign for header details)."},
			cards.Field{ID: "unsigned", Label: "Unsigned", Kind: cards.FieldBool,
				Value: strconv.FormatBool(hook.GetUnsigned()), More: true,
				Help: "Accept unsigned events. This requires a listener that accepts only local connections."})
	}
	if creating && posted {
		fields = append(fields, cards.Field{ID: "secret", Label: "Secret", Kind: cards.FieldSecret, More: true,
			Help: "Signing secret shared with the sender."})
	}
	title := "Edit " + hook.GetName()
	switch {
	case creating && posted:
		title = "New webhook"
	case creating:
		title = "New " + kind.GetTitle() + " webhook"
	}
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  title,
		Fields: fields,
		Submit: map[bool]string{true: "Add", false: "Save"}[creating],
		Pick: func(f *cards.Form, field cards.Field) tea.Cmd {
			ask := tui.Ask{Title: field.Label, Key: field.ID, Values: map[string]string{field.ID: yamlOf(f.Values()[field.ID])},
				Profile: p.profile, Done: func(values map[string]string) tea.Cmd { return f.Commit(field.ID, fromYAML(values[field.ID])) }}
			cmd, _ := p.kit.Choose(p.hub, runnerconfig.PickDeliver, ask)
			return cmd
		},
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			changed, problem := made(values, hook.GetKind())
			if problem != "" {
				return p.hub.Fail(problem)
			}
			// Carry the loaded revision so the save is refused if someone changed the webhook since it was opened.
			changed.Revision = hook.GetRevision()
			return p.save(f, changed, hook.GetName(), strings.TrimSpace(values["secret"]))
		},
	})
	return p.hub.Push(form)
}

// jobChoices returns scheduled job options, preserving current even if no longer listed.
func (p *page) jobChoices(current string) []cards.Choice {
	var choices []cards.Choice
	found := current == ""
	for _, job := range p.jobs {
		choices = append(choices, cards.Choice{Value: job.GetId(), Label: job.GetName() + " · " + job.GetSchedule()})
		found = found || job.GetId() == current
	}
	if !found {
		choices = append(choices, cards.Choice{Value: current, Label: current})
	}
	return choices
}

// made builds a Hook protobuf from form field values, returning a validation message on error.
func made(values map[string]string, kind string) (*webhooksv1.Hook, string) {
	value := func(id string) string { return strings.TrimSpace(values[id]) }
	seconds := func(id, what string) (int32, string) {
		if value(id) == "" {
			return 0, ""
		}
		n, err := strconv.Atoi(value(id))
		if err != nil || n < 0 {
			return 0, what + " must be a whole number of seconds."
		}
		return int32(n), ""
	}
	window, problem := seconds("coalesce_window", "Quiet period")
	if problem != "" {
		return nil, problem
	}
	longest, problem := seconds("coalesce_max_wait", "Maximum wait")
	if problem != "" {
		return nil, problem
	}
	hook := &webhooksv1.Hook{Name: value("name"), Description: value("description"), Events: cards.ItemsOf(value("events")),
		Prompt: value("prompt"), Deliver: value("deliver"), Enabled: value("enabled") == "true", Skills: cards.ItemsOf(value("skills")),
		DeliverOnly: value("deliver_only") == "true", Mirror: value("mirror") == "true", CronJob: value("cron_job"), Script: value("script"),
		Filters: value("filters"), CoalesceKey: value("coalesce_key"), CoalesceWindow: window, CoalesceMaxWait: longest,
		Unsigned: value("unsigned") == "true", Kind: kind, Resources: cards.ItemsOf(value("resources")), Changes: cards.ItemsOf(value("changes")),
		ResourceData: value("resource_data") == "true", Scheme: value("scheme"), Writable: cards.ItemsOf(value("writable"))}
	if hook.Unsigned {
		hook.Scheme = ""
	}
	// Restrict runs to selected toolsets, or disable all tools if "none" was chosen.
	if names := cards.ItemsOf(value("toolsets")); len(names) > 0 {
		hook.Restricted = true
		if !slices.Contains(names, noToolsets.Value) {
			hook.Toolsets = names
		}
	}
	return hook, ""
}

// save persists hook and displays the generated secret if returned.
func (p *page) save(form *cards.Form, hook *webhooksv1.Hook, original, secret string) tea.Cmd {
	p.hub.Busy("Saving...")
	return send(p.hub, form, func() (*webhooksv1.SaveResponse, error) {
		return p.service.Save(p.kit.Env.Ctx, &webhooksv1.SaveRequest{Profile: p.profile, Original: original, Hook: hook, Secret: secret,
			Revision: hook.GetRevision()})
	}, func(saved *webhooksv1.SaveResponse) tea.Cmd {
		cmds := []tea.Cmd{p.hub.PopTo(p.list), p.load(nil)}
		if saved.GetSecret() != "" {
			p.hub.Quiet()
			return tea.Batch(append(cmds, p.secret(saved.GetHook(), saved.GetSecret()))...)
		}
		return tea.Batch(append(cmds, p.hub.Done("Saved "+saved.GetHook().GetName()+"."))...)
	})
}

// secret displays the webhook URL and one-time secret page.
func (p *page) secret(hook *webhooksv1.Hook, secret string) tea.Cmd {
	var old []string
	if until := hook.GetPreviousUntil(); until != nil {
		old = []string{render.Warm("The previous secret remains valid until "+until.AsTime().Local().Format("Jan 2 15:04")+
			" so senders can migrate before it expires.", p.kit.Env.Theme)}
	}
	signing := "Signing (" + p.scheme(hook.GetScheme()).GetTitle() + ")"
	return p.hub.Push(cards.NewPage(p.kit.Env, cards.PageSpec{Title: hook.GetName() + " secret", Key: "webhooks.secret",
		Lines: func(w int) []string {
			t := p.kit.Env.Theme
			return render.Blocks([]string{"Configure the sender with this URL and secret. The secret is shown only once; rotate it later " +
				"to generate a replacement."}, render.Facts([]render.Fact{{Label: "Address", Value: hook.GetUrl()}, {Label: "Secret", Value: secret}}, w, t),
				old, render.Section(signing, hook.GetSender(), t))
		}}))
}

// rotate prompts for confirmation and generates a new signing secret for hook.
func (p *page) rotate(hook *webhooksv1.Hook) tea.Cmd {
	p.list.Confirm(cards.Question{Text: "Generate a new secret for " + hook.GetName() + "? The previous secret remains valid for the " +
		"configured Secret overlap window before expiring.", Verb: "Rotate"}, func() tea.Cmd {
		p.hub.Busy("Generating new secret...")
		return tui.Call(p.hub, func() (*webhooksv1.SaveResponse, error) {
			return p.service.Rotate(p.kit.Env.Ctx, &webhooksv1.NameRequest{Profile: p.profile, Name: hook.GetName()})
		}, func(saved *webhooksv1.SaveResponse) tea.Cmd {
			p.hub.Quiet()
			return tea.Batch(p.load(nil), p.secret(saved.GetHook(), saved.GetSecret()))
		})
	})
	return p.hub.PopTo(p.list)
}

// renew refreshes external subscriptions (e.g., Microsoft Graph) for hook.
func (p *page) renew(hook *webhooksv1.Hook) tea.Cmd {
	p.hub.Busy("Renewing...")
	return tui.Call(p.hub, func() (*webhooksv1.RenewResponse, error) {
		return p.service.Renew(p.kit.Env.Ctx, &webhooksv1.NameRequest{Profile: p.profile, Name: hook.GetName()})
	}, func(renewed *webhooksv1.RenewResponse) tea.Cmd {
		return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(renewed.GetSaid()), p.load(nil))
	})
}

// remove prompts for confirmation and deletes hook and its event history.
func (p *page) remove(hook *webhooksv1.Hook) tea.Cmd {
	p.list.Confirm(cards.Question{Text: "Remove " + hook.GetName() + "? Its URL will stop accepting events and event history will be deleted.",
		Verb: "Remove", Deletes: true}, func() tea.Cmd {
		p.hub.Busy("Removing...")
		return tui.Call(p.hub, func() (*webhooksv1.RemoveResponse, error) {
			return p.service.Remove(p.kit.Env.Ctx, &webhooksv1.NameRequest{Profile: p.profile, Name: hook.GetName()})
		}, func(*webhooksv1.RemoveResponse) tea.Cmd {
			return tea.Batch(p.hub.PopTo(p.list), p.hub.Done("Removed "+hook.GetName()+"."), p.load(nil))
		})
	})
	return p.hub.PopTo(p.list)
}

// test opens a form to send a test event to hook.
func (p *page) test(hook *webhooksv1.Hook) tea.Cmd {
	kind := "test"
	if events := hook.GetEvents(); len(events) > 0 {
		kind = events[0]
	}
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title: "Test " + hook.GetName(),
		Fields: []cards.Field{
			{ID: "payload", Label: "Payload", Help: "JSON event payload."},
			{ID: "event", Label: "Type", Value: kind, Help: "If the webhook lists event types, pick a type from that list."},
		},
		Submit: "Send",
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			request := &webhooksv1.TestRequest{Profile: p.profile, Name: hook.GetName(), Payload: strings.TrimSpace(values["payload"]),
				Event: strings.TrimSpace(values["event"])}
			p.hub.Busy("Sending...")
			return send(p.hub, f, func() (*webhooksv1.TestResponse, error) {
				return p.service.Test(p.kit.Env.Ctx, request)
			}, func(tested *webhooksv1.TestResponse) tea.Cmd {
				msg := fmt.Sprintf("HTTP %d. %s %s", tested.GetStatus(), tested.GetAnswer(), tested.GetNote())
				if tested.GetStatus() >= 400 {
					return tea.Batch(p.hub.PopTo(p.list), p.hub.Fail(msg))
				}
				return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(msg))
			})
		},
	})
	return p.hub.Push(form)
}

// events opens the recent delivery history screen for webhook name, or all webhooks if empty.
func (p *page) events(name string) tea.Cmd {
	t := p.kit.Env.Theme
	var received []*webhooksv1.Delivery
	loaded := false
	var failed error
	var list *cards.List
	// Request sequence numbers and table memoization state.
	asked, heard, gen := 0, 0, 0
	var rows table
	title := "Events"
	if name != "" {
		title = name + " events"
	}
	// read fetches recent deliveries, discarding out-of-order responses.
	read := func() tea.Cmd {
		asked++
		at := asked
		p.hub.Busy("Loading events...")
		return tui.Async(func() func() tea.Cmd {
			listed, err := p.service.Deliveries(p.kit.Env.Ctx, &webhooksv1.DeliveriesRequest{Profile: p.profile, Name: name})
			return func() tea.Cmd {
				if at <= heard {
					return nil
				}
				heard = at
				loaded, failed = true, err
				if err == nil {
					received = listed.GetDeliveries()
				}
				gen++
				list.Refresh()
				switch {
				case at != asked:
					return nil
				case err != nil:
					// Preserve previously loaded rows; static error text shows only when no rows exist.
					return p.hub.Fail(lang.Reason(err))
				}
				p.hub.Quiet()
				return nil
			}
		})
	}
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.Hook,
		Key:     "webhooks.events",
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{}, {}, {}},
		// Rebuild rows on data/theme change or once per second for relative timestamps.
		Rows: func() [][]string {
			return rows.of(gen, p.kit.Env.Theme.ID(), true, func() [][]string {
				t := p.kit.Env.Theme
				out := make([][]string, len(received))
				for i, r := range received {
					out[i] = []string{strs.Relative(r.GetAt().AsTime()), render.Dim(r.GetHook()+" · "+r.GetEvent(), t), outcome(r.GetStatus(), t)}
				}
				return out
			})
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(received) {
				return nil
			}
			r, look := received[i], p.kit.Env.Theme
			lines := []string{render.Dim(fmt.Sprintf("HTTP %d.", r.GetCode()), look)}
			if r.GetReason() != "" {
				lines = append(lines, strs.Full(r.GetReason()))
			}
			if r.GetScheme() != "" {
				signed := "Signed with " + p.scheme(r.GetScheme()).GetTitle()
				if r.GetPrevious() {
					signed += ", using the previous secret"
				}
				lines = append(lines, render.Dim(signed+".", look))
			}
			if r.GetRun() != "" {
				lines = append(lines, render.Dim("View the run under Runs.", look))
			}
			return lines
		},
		Empty: func() string {
			if !loaded {
				// The hub footer displays the initial loading spinner.
				return ""
			}
			return tui.Waiting(loaded, failed, "No events yet.")
		},
		Free: map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i >= 0 && i < len(received) && received[i].GetRun() != "" {
				return []wm.Hint{{Action: "hub.use", Label: "runs"}}
			}
			return nil
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i >= 0 && i < len(received) && received[i].GetRun() != "" {
					return tea.Batch(p.hub.Leave(), p.kit.Open(runnerapp.Screen, profile.Join(p.profile, "")))
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return read() },
		},
	})
	list.ToggleDetail()
	return tea.Batch(p.hub.Push(list), read())
}

// outcome formats an event status badge with theme colors.
func outcome(status string, t theme.Theme) string {
	switch status {
	case "accepted", "delivered":
		return render.Good(strs.Capital(status), t)
	case "refused", "failed":
		return render.Warm(strs.Capital(status), t)
	case "coalesced":
		return render.Cool("Grouped", t)
	case "received":
		return render.Cool("Received", t)
	}
	return render.Dim(strs.Capital(status), t)
}
