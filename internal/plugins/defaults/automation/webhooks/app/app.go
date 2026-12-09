// The Webhooks screen: the profile's webhooks and whether each takes events, the state of this computer's single listener, adding and
// changing webhooks with the secret shown once, sending a test event, and the events each webhook received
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

// Screen is the webhooks screen ID
const Screen = "webhooks"

const hooksContext = "webhooks"

var hookKeys = []keys.Action{
	{ID: "webhooks.test", Context: hooksContext, Label: "test", Doc: "Send the selected webhook a test event", Default: []string{"t"}},
	{ID: "webhooks.events", Context: hooksContext, Label: "events", Doc: "Show the events the selected webhook received", Default: []string{"e"}},
}

// Arguments that start adding a webhook or open the events from every webhook over the list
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

// The webhooks list for one profile
type page struct {
	kit     *tui.Kit
	service webhooksv1connect.WebhooksServiceClient
	runners runnerv1connect.RunnerServiceClient
	// skills and tools read what a webhook's lists pick from
	skills skillsv1connect.SkillsServiceClient
	tools  toolsv1connect.ToolServiceClient
	// Name of the profile to read webhooks from, or empty to use the active profile
	profile  string
	hub      *cards.Hub
	list     *cards.List
	hooks    []*webhooksv1.Hook
	listener *webhooksv1.Listener
	// The profile's scheduled jobs that a webhook's form offers to run, the kinds of webhook, and the signature schemes a webhook can take
	jobs    []*webhooksv1.Job
	kinds   []*webhooksv1.Kind
	schemes []*webhooksv1.Scheme
	loaded  bool
	err     error
	// The list rows once the webhooks are read, the count of the times they changed, and the cells last made from them
	rows  []row
	gen   int
	table table
	// Count of the reads asked, and the newest one shown, so a read that answers after a later one is dropped
	asked, heard int
	// The note along the bottom says the webhooks are being read, which it stops saying once they are
	reading bool
	// Places the webhooks deliver to, which say their addresses in words, read with the first list
	places runnerapp.Places
}

// The list rows as last made, with the generation and the look they were made from. Rows that tell how long ago something was are made
// again once a second. When rows made again read the same as the rows before, the rows before are given back, so the list finds nothing
// changed, until the minute turns, when the new rows are given back so the lines under the list that tell the time are asked for again
type table struct {
	ok   bool
	gen  int
	look theme.ID
	at   time.Time
	rows [][]string
}

// The rows, made by build only once the generation or the look changed since they were last made or, for rows that follow the clock, a
// second went by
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

// send runs the call for a form and blocks a second send until the answer comes. A failure shows along the bottom and keeps the typed
// values in the form, and a success runs then with the result. A change sent without a form passes a nil form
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

// row is one list row: a webhook, or a row that adds a webhook, shows every event or opens the settings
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
		// The rows are made again only once the webhooks or the look changed, and once a second. While they read the same, the rows made
		// before are given back, except when the minute turns, so the line under the list that says when a webhook was made is asked for again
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
				// The hub's foot shows the first read's spinner.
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
				p.hub.Busy("Reading the webhooks...")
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
	p.hub.Busy("Reading the webhooks...")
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

// status returns the frame's trailer: the listener's address while an icebath on this computer listens for the profile's webhooks.
func (p *page) status() string {
	l := p.listener
	switch {
	case l == nil || !l.GetEnabled() || !l.GetListening():
		return ""
	case l.GetHere():
		return "Listening at " + l.GetAddress()
	}
	return "Another icebath listens at " + l.GetAddress()
}

// load reads the webhooks again, then runs then. A read that answers after a later read was asked is dropped, and a failed read raises its
// reason once as a toast.
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	read := p.places == nil
	p.asked++
	at := p.asked
	return tui.Async(func() func() tea.Cmd {
		listed, err := p.service.List(p.kit.Env.Ctx, &webhooksv1.ListRequest{Profile: p.profile})
		var places runnerapp.Places
		if read && err == nil {
			// Places that could not be read leave the addresses unchanged, get read again with the next list, and never hide the webhooks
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

// order returns the rows after the webhooks load: each webhook, the Add a webhook row, then the Events and Settings rows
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

// cells returns a row's cells: its name, the events it takes and its state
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

// takes says in words which events a webhook takes, or which resources a Microsoft Graph webhook subscribes to
func takes(hook *webhooksv1.Hook) string {
	if len(hook.GetResources()) > 0 {
		return strs.And(hook.GetResources())
	}
	if len(hook.GetEvents()) == 0 {
		return "every event"
	}
	return strs.And(hook.GetEvents())
}

// state gives a webhook's state in a colour that fits it. A declared route that cannot be read shows Unreadable before anything else, and a
// route the settings declare shows Declared
func state(hook *webhooksv1.Hook, t theme.Theme) string {
	switch {
	case hook.GetProblem() != "":
		return render.Bad("Unreadable", t)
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

// does says in words what a webhook does with each event
func (p *page) does(hook *webhooksv1.Hook) string {
	switch {
	case hook.GetCronJob() != "":
		return "Runs the job " + cmp.Or(hook.GetCronTitle(), hook.GetCronJob())
	case hook.GetDeliverOnly():
		return "Delivers its message to " + p.places.Said(hook.GetDeliver())
	}
	return "Runs the agent, delivering to " + p.places.Said(hook.GetDeliver())
}

// detail returns the lines under the list about the selected row
func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.hook != nil:
		facts := p.does(r.hook)
		if created := r.hook.GetCreated(); created != nil && !r.hook.GetDeclared() {
			facts += " · Made " + strs.Relative(created.AsTime())
		}
		lines := []string{r.hook.GetUrl(), render.Dim(facts, t)}
		if problem := r.hook.GetProblem(); problem != "" {
			lines = append(lines, render.Bad("It does not accept events until its settings are valid. "+problem, t))
		}
		if r.hook.GetDeclared() {
			lines = append(lines, render.Dim("Declared in the settings at "+r.hook.GetSetting()+", where it changes.", t))
		}
		if managed := r.hook.GetManaged(); managed != "" {
			lines = append(lines, render.Dim(managed, t))
		}
		if r.hook.GetDescription() != "" {
			lines = append(lines, r.hook.GetDescription())
		}
		if r.hook.GetCoalesceKey() != "" {
			lines = append(lines, render.Dim("Events with the same "+r.hook.GetCoalesceKey()+" run together after a quiet period.", t))
		}
		for _, detail := range r.hook.GetDetails() {
			lines = append(lines, render.Dim(detail, t))
		}
		if p.kind(r.hook.GetKind()).GetPosted() && !r.hook.GetUnsigned() {
			lines = append(lines, render.Dim("Signed as "+p.scheme(r.hook.GetScheme()).GetTitle()+".", t))
		}
		if until := r.hook.GetPreviousUntil(); until != nil {
			lines = append(lines, render.Warm("Its old secret is taken too until "+until.AsTime().Local().Format("Jan 2 15:04")+".", t))
		}
		return lines
	case r.add:
		lines := []string{"An address a service posts its events to."}
		if base := p.listener.GetBase(); base != "" {
			lines = append(lines, render.Dim("Its address starts with "+base+".", t))
		}
		for _, kind := range p.kinds {
			if !kind.GetPosted() {
				lines = append(lines, render.Dim("Or one of "+kind.GetTitle()+": "+kind.GetAbout()+".", t))
			}
		}
		lines = append(lines, render.Dim("Routes can be declared in the settings too, under Webhooks, Declared routes.", t))
		return lines
	case r.events:
		return []string{"Recent events, with each outcome and reason."}
	}
	return []string{"Whether icebath takes events, where it listens, and how many events a webhook takes."}
}

// hints returns the buttons for the selected row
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

// withHook makes an action that runs on the selected row's webhook and does nothing on any other row
func (p *page) withHook(do func(hook *webhooksv1.Hook) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if i < 0 || i >= len(p.rows) || p.rows[i].hook == nil {
			return nil
		}
		return do(p.rows[i].hook)
	}
}

// What enter does on a row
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

// add adds a webhook, asking for its kind first when there are several
func (p *page) add() tea.Cmd {
	if len(p.kinds) < 2 {
		return p.edit(nil, "")
	}
	choices := make([]tui.Choice, 0, len(p.kinds))
	for _, kind := range p.kinds {
		choices = append(choices, tui.Choice{ID: kind.GetName(), Title: kind.GetTitle(), Detail: kind.GetAbout()})
	}
	return p.kit.PickFrom(p.hub, "New webhook", []string{"How its events reach it"}, "Pick", choices, "", func(choice tui.Choice) tea.Cmd {
		return p.edit(nil, choice.ID)
	})
}

// kind returns the listed kind with the given name, or the signed events kind when the name is blank or not listed
func (p *page) kind(name string) *webhooksv1.Kind {
	for _, kind := range p.kinds {
		if kind.GetName() == name {
			return kind
		}
	}
	return &webhooksv1.Kind{Name: name, Title: "Signed events", Posted: true}
}

// scheme returns the listed signature scheme with the given name, or the Any scheme when the name is blank or not listed
func (p *page) scheme(name string) *webhooksv1.Scheme {
	for _, scheme := range p.schemes {
		if scheme.GetName() == name {
			return scheme
		}
	}
	return &webhooksv1.Scheme{Name: "auto", Title: "Any", About: "Whatever scheme the event comes signed in"}
}

// schemeChoices returns the signature schemes a webhook's form offers, Any first, each labeled with its signature headers, or just Any when
// no scheme is listed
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

// sender opens a page with the steps a sender follows to sign its posts to the webhook in the scheme the webhook takes
func (p *page) sender(hook *webhooksv1.Hook) tea.Cmd {
	t := p.kit.Env.Theme
	blocks := [][]string{{"How a sender signs each event it posts to " + hook.GetName() + ", using " + p.scheme(hook.GetScheme()).GetTitle() + "."}}
	for _, line := range hook.GetSender() {
		blocks = append(blocks, []string{line})
	}
	lines := render.Blocks(append(blocks, []string{render.Dim("The secret is the one shown when the webhook was created or rotated. Rotate it "+
		"for a new one.", t)})...)
	return p.hub.Push(cards.NewPage(p.kit.Env, cards.PageSpec{Title: "Signing for " + hook.GetName(), Key: "webhooks.sender",
		Lines: func(int) []string { return lines }}))
}

// What can be done with a webhook, picked from a list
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
		// A route the settings declare changes there, and one an administrator declares not at all. Neither is removed or rotated here
		choices = choices[1:3]
		lines = append(lines, "Declared in the settings at "+hook.GetSetting()+".")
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

// edit opens a webhook's form, or a new one's for nil.
// The profile's skills and toolsets are read off the UI loop first.
func (p *page) edit(hook *webhooksv1.Hook, kindName string) tea.Cmd {
	p.hub.Busy("Reading the skills and toolsets...")
	return tui.Async(func() func() tea.Cmd {
		skills := known.Skills(p.kit.Env.Ctx, p.skills, p.profile)
		toolsets := known.Toolsets(p.kit.Env.Ctx, p.tools, p.profile)
		return func() tea.Cmd {
			p.hub.Quiet()
			return p.form(hook, kindName, skills, toolsets)
		}
	})
}

// noToolsets is the choice that holds a webhook's runs to no toolset at all.
var noToolsets = cards.Choice{Value: "none", Label: "None", Meaning: "Runs can't use any tools."}

// graphChanges lists the change types Microsoft Graph reports.
var graphChanges = []cards.Choice{{Value: "created", Label: "Created"}, {Value: "updated", Label: "Updated"},
	{Value: "deleted", Label: "Deleted"}}

// form is a webhook's form, or a new one's for nil, with lists that pick from the given sets.
// It has every webhook's fields and the fields its kind asks for.
// Only kinds that services post to get the secret and the unsigned switch.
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
			Adding: "Add a folder", Help: "Folders runs may write to."},
		{ID: "deliver_only", Label: "Relay", Kind: cards.FieldBool, Value: strconv.FormatBool(hook.GetDeliverOnly()), More: true,
			Help: "Deliver the prompt directly, without running the agent."},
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
		fields = append(fields, cards.Field{ID: "scheme", Label: "Signature", Kind: cards.FieldChoice, Value: cmp.Or(hook.GetScheme(), "auto"),
			Choices: p.schemeChoices(), More: true,
			Help: "How the service signs each event. Any accepts every scheme, and a specific scheme accepts only that scheme. " +
				"For your own sender, use Generic. How to sign shows its headers."},
			cards.Field{ID: "unsigned", Label: "Unsigned", Kind: cards.FieldBool,
				Value: strconv.FormatBool(hook.GetUnsigned()), More: true,
				Help: "Accept unsigned events. This requires a listener that accepts only local connections."})
	}
	if creating && posted {
		fields = append(fields, cards.Field{ID: "secret", Label: "Secret", Kind: cards.FieldSecret, More: true,
			Help: "The secret the service signs with."})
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
			return p.save(f, changed, hook.GetName(), strings.TrimSpace(values["secret"]))
		},
	})
	return p.hub.Push(form)
}

// The jobs a webhook may run, and the job it runs now kept when it is no longer among them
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

// made builds the webhook that the form's values describe for the given kind, or returns the problem with a value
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
	window, problem := seconds("coalesce_window", "Quiet")
	if problem != "" {
		return nil, problem
	}
	longest, problem := seconds("coalesce_max_wait", "Longest")
	if problem != "" {
		return nil, problem
	}
	hook := &webhooksv1.Hook{Name: value("name"), Description: value("description"), Events: cards.ItemsOf(value("events")),
		Prompt: value("prompt"), Deliver: value("deliver"), Enabled: value("enabled") == "true", Skills: cards.ItemsOf(value("skills")),
		DeliverOnly: value("deliver_only") == "true", CronJob: value("cron_job"), Script: value("script"), Filters: value("filters"),
		CoalesceKey: value("coalesce_key"), CoalesceWindow: window, CoalesceMaxWait: longest, Unsigned: value("unsigned") == "true",
		Kind: kind, Resources: cards.ItemsOf(value("resources")), Changes: cards.ItemsOf(value("changes")),
		ResourceData: value("resource_data") == "true", Scheme: value("scheme"), Writable: cards.ItemsOf(value("writable"))}
	if hook.Unsigned {
		hook.Scheme = ""
	}
	// Toolsets picked hold the runs to them, and None holds them to no tool at all
	if names := cards.ItemsOf(value("toolsets")); len(names) > 0 {
		hook.Restricted = true
		if !slices.Contains(names, noToolsets.Value) {
			hook.Toolsets = names
		}
	}
	return hook, ""
}

// save saves the webhook and shows its secret when it was given one. The form that sent it, or nil without a form, blocks a second send
// meanwhile
func (p *page) save(form *cards.Form, hook *webhooksv1.Hook, original, secret string) tea.Cmd {
	p.hub.Busy("Saving...")
	return send(p.hub, form, func() (*webhooksv1.SaveResponse, error) {
		return p.service.Save(p.kit.Env.Ctx, &webhooksv1.SaveRequest{Profile: p.profile, Original: original, Hook: hook, Secret: secret})
	}, func(saved *webhooksv1.SaveResponse) tea.Cmd {
		cmds := []tea.Cmd{p.hub.PopTo(p.list), p.load(nil)}
		if saved.GetSecret() != "" {
			p.hub.Quiet()
			return tea.Batch(append(cmds, p.secret(saved.GetHook(), saved.GetSecret()))...)
		}
		return tea.Batch(append(cmds, p.hub.Done("Saved "+saved.GetHook().GetName()+"."))...)
	})
}

// secret shows a webhook's address and its secret, which is shown only this once
func (p *page) secret(hook *webhooksv1.Hook, secret string) tea.Cmd {
	var old []string
	if until := hook.GetPreviousUntil(); until != nil {
		old = []string{render.Warm("The old secret is accepted too until "+until.AsTime().Local().Format("Jan 2 15:04")+
			", so the service can move over before it is refused.", p.kit.Env.Theme)}
	}
	signing := "Signing, " + p.scheme(hook.GetScheme()).GetTitle()
	return p.hub.Push(cards.NewPage(p.kit.Env, cards.PageSpec{Title: hook.GetName() + " secret", Key: "webhooks.secret",
		Lines: func(w int) []string {
			t := p.kit.Env.Theme
			return render.Blocks([]string{"Give these to the service that posts to the webhook. The secret is shown only this once, and you can " +
				"create a new one later."}, render.Facts([]render.Fact{{Label: "Address", Value: hook.GetUrl()}, {Label: "Secret", Value: secret}}, w, t),
				old, render.Section(signing, hook.GetSender(), t))
		}}))
}

// Gives the webhook a new secret after the question, shown once
func (p *page) rotate(hook *webhooksv1.Hook) tea.Cmd {
	p.list.Confirm(cards.Question{Text: "Give " + hook.GetName() + " a new secret? Events signed with the old one are taken for as long as " +
		"Old secret kept under Webhooks says, then refused.", Verb: "Change"}, func() tea.Cmd {
		p.hub.Busy("Making a new secret...")
		return tui.Call(p.hub, func() (*webhooksv1.SaveResponse, error) {
			return p.service.Rotate(p.kit.Env.Ctx, &webhooksv1.NameRequest{Profile: p.profile, Name: hook.GetName()})
		}, func(saved *webhooksv1.SaveResponse) tea.Cmd {
			p.hub.Quiet()
			return tea.Batch(p.load(nil), p.secret(saved.GetHook(), saved.GetSecret()))
		})
	})
	return p.hub.PopTo(p.list)
}

// renew asks the server to renew what the webhook's kind keeps up, such as its Microsoft Graph subscriptions, and says what was done
func (p *page) renew(hook *webhooksv1.Hook) tea.Cmd {
	p.hub.Busy("Renewing...")
	return tui.Call(p.hub, func() (*webhooksv1.RenewResponse, error) {
		return p.service.Renew(p.kit.Env.Ctx, &webhooksv1.NameRequest{Profile: p.profile, Name: hook.GetName()})
	}, func(renewed *webhooksv1.RenewResponse) tea.Cmd {
		return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(renewed.GetSaid()), p.load(nil))
	})
}

// Removes the webhook after the question
func (p *page) remove(hook *webhooksv1.Hook) tea.Cmd {
	p.list.Confirm(cards.Question{Text: "Remove " + hook.GetName() + "? Its address stops accepting events, and its received events are deleted.",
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

// test sends the webhook a test event after asking for its JSON and its type
func (p *page) test(hook *webhooksv1.Hook) tea.Cmd {
	kind := "test"
	if events := hook.GetEvents(); len(events) > 0 {
		kind = events[0]
	}
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title: "Test " + hook.GetName(),
		Fields: []cards.Field{
			{ID: "payload", Label: "Payload", Help: "The event's JSON."},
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
				said := fmt.Sprintf("It answered %d. %s %s", tested.GetStatus(), tested.GetAnswer(), tested.GetNote())
				if tested.GetStatus() >= 400 {
					return tea.Batch(p.hub.PopTo(p.list), p.hub.Fail(said))
				}
				return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(said))
			})
		},
	})
	return p.hub.Push(form)
}

// events lists the events received lately, from one webhook when a name is given or from every webhook
func (p *page) events(name string) tea.Cmd {
	t := p.kit.Env.Theme
	var received []*webhooksv1.Delivery
	loaded := false
	var failed error
	var list *cards.List
	// Count of the reads asked and the newest one shown, the count of the times the events read changed, and the rows last made from them
	asked, heard, gen := 0, 0, 0
	var rows table
	title := "Events"
	if name != "" {
		title = name + " events"
	}
	// read reads the events again, with a spinner in the hub's foot until they arrive. A read that answers after a later read was asked is
	// dropped, and a failed read raises its reason once as a toast.
	read := func() tea.Cmd {
		asked++
		at := asked
		p.hub.Busy("Reading the events...")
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
					// The events read before stay, and the list shows the static failed text only when it has no rows.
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
		// The rows are made again only once the events or the look changed, and once a second for how long ago each came. While they read
		// the same, the rows made before are given back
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
			lines := []string{render.Dim(fmt.Sprintf("Answered %d.", r.GetCode()), look)}
			if r.GetReason() != "" {
				lines = append(lines, strs.Full(r.GetReason()))
			}
			if r.GetScheme() != "" {
				signed := "Signed as " + p.scheme(r.GetScheme()).GetTitle()
				if r.GetPrevious() {
					signed += ", with the secret before the last rotation"
				}
				lines = append(lines, render.Dim(signed+".", look))
			}
			if r.GetRun() != "" {
				lines = append(lines, render.Dim("Its run is in Runs.", look))
			}
			return lines
		},
		Empty: func() string {
			if !loaded {
				// The hub's foot shows the first read's spinner.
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

// outcome gives an event's status in a colour that fits it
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
