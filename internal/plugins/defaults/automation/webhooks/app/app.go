// The screen of Webhooks: every webhook of the profile with whether it takes events, how the one listener of this computer stands, adding
// and changing webhooks with their secret shown once, testing one, and the events each received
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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the webhooks
const Screen = "webhooks"

const hooksContext = "webhooks"

var hookKeys = []keys.Action{
	{ID: "webhooks.test", Context: hooksContext, Label: "test", Doc: "Send the webhook in hand a test event", Default: []string{"t"}},
	{ID: "webhooks.events", Context: hooksContext, Label: "events", Doc: "Show the events the webhook in hand received", Default: []string{"e"}},
}

// What the argument of the screen opens over the list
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
		Short:   "Addresses other services post events to, each one a run of the agent",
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

// The list of webhooks of one profile
type page struct {
	kit     *tui.Kit
	service webhooksv1connect.WebhooksServiceClient
	runners runnerv1connect.RunnerServiceClient
	// skills and tools read what a webhook's lists pick from
	skills skillsv1connect.SkillsServiceClient
	tools  toolsv1connect.ToolServiceClient
	// Profile the list was opened on, the one in use when empty
	profile  string
	hub      *cards.Hub
	list     *cards.List
	hooks    []*webhooksv1.Hook
	listener *webhooksv1.Listener
	// Scheduled jobs of the profile, which the form of a webhook offers to run, the kinds a webhook may be of and the schemes of signature
	// it may take
	jobs    []*webhooksv1.Job
	kinds   []*webhooksv1.Kind
	schemes []*webhooksv1.Scheme
	loaded  bool
	err     error
	// Rows of the list once the webhooks are read, the count of the times they changed, and the cells as last made of them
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

// Rows of a list as last made and what they were made from: the generation of what they show and the look. Rows that tell how long ago
// something was are made again once a second; rows made again that read as before are handed back as the rows made before, so the list
// finds nothing changed, until the minute turns, when they go anew so the lines under the list that tell the time are asked for again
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

// Sends what a form asks through the call, the form taking no second send until the answer comes: a failure is said along the bottom with
// the form kept as it was typed, else then runs with the answer. A change sent from no form passes nil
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
				return hub.Fail(tui.Reason(err))
			}
			return then(result)
		}
	})
}

// Row of the list: a webhook, or one that adds a webhook, shows every event or opens the settings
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
		Intro:   p.intro,
		Columns: []render.Column{{}, {}, {}},
		// The rows are made again only once the webhooks or the look changed, and handed back as the very rows while they read the same; a
		// minute turning makes them anew, so the line under the list that says when a webhook was made is asked for again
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
				// The spinner along the bottom tells of the first read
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

// Lines above the rows: how the listener stands, and whether an icebath runs the events of the profile
func (p *page) intro() []string {
	t := p.kit.Env.Theme
	l := p.listener
	if l == nil {
		return nil
	}
	var lines []string
	switch {
	case !l.GetEnabled():
		lines = append(lines, render.Dim("Webhooks are off. Turn on Receive in Settings to take events.", t))
	case l.GetListening() && l.GetHere():
		lines = append(lines, render.Good("Listening at "+l.GetAddress()+".", t))
	case l.GetListening():
		lines = append(lines, "Another icebath of this computer listens at "+l.GetAddress()+" and hands events on.")
	case l.GetProblem() != "":
		lines = append(lines, render.Warm(strs.Full(l.GetProblem()), t))
	default:
		lines = append(lines, render.Warm("No icebath listens yet. It starts in a few seconds.", t))
	}
	if l.GetEnabled() && !l.GetServed() {
		lines = append(lines, render.Warm("No icebath runs this profile now, so its events wait to be sent again.", t))
	}
	return lines
}

// Reads the webhooks again, then runs then. A read that answers after one asked later is dropped
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	read := p.places == nil
	p.asked++
	at := p.asked
	return tui.Async(func() func() tea.Cmd {
		listed, err := p.service.List(p.kit.Env.Ctx, &webhooksv1.ListRequest{Profile: p.profile})
		var places runnerapp.Places
		if read && err == nil {
			// Places that could not be read leave the addresses as they are, read again with the next list, and never hide the webhooks
			places, _ = runnerapp.ReadPlaces(p.kit.Env.Ctx, p.runners, p.profile)
		}
		return func() tea.Cmd {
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
			}
			if then != nil {
				return then()
			}
			return nil
		}
	})
}

// Rows once the webhooks are read: each webhook, the row that adds one, then every event and the settings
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

// Cells of a row: its name, what it takes and how it stands
func (p *page) cells(r row) []string {
	t := p.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch {
	case r.hook != nil:
		return []string{r.hook.GetName(), render.Dim(takes(r.hook), t), state(r.hook, t)}
	case r.add:
		return []string{"Add a webhook", opens, ""}
	case r.events:
		return []string{"Events", opens, render.Dim("What every webhook received", t)}
	}
	return []string{"Settings", opens, render.Dim("The listener and the limits of events", t)}
}

// The events a webhook takes, in words: what it subscribes to for a webhook of Microsoft Graph
func takes(hook *webhooksv1.Hook) string {
	if len(hook.GetResources()) > 0 {
		return strs.And(hook.GetResources())
	}
	if len(hook.GetEvents()) == 0 {
		return "every event"
	}
	return strs.And(hook.GetEvents())
}

// How a webhook stands, in the colour of what it means: a declared route that does not read first, and one the settings declare said so
func state(hook *webhooksv1.Hook, t theme.Theme) string {
	switch {
	case hook.GetProblem() != "":
		return render.Bad("Does not read", t)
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

// What a webhook does with each event, in words
func (p *page) does(hook *webhooksv1.Hook) string {
	switch {
	case hook.GetCronJob() != "":
		return "Runs the job " + cmp.Or(hook.GetCronTitle(), hook.GetCronJob())
	case hook.GetDeliverOnly():
		return "Delivers its message to " + p.places.Said(hook.GetDeliver())
	}
	return "Runs the agent, delivering to " + p.places.Said(hook.GetDeliver())
}

// Lines under the list about the row in hand
func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.hook != nil:
		facts := p.does(r.hook)
		if created := r.hook.GetCreated(); created != nil && !r.hook.GetDeclared() {
			facts += " · Made " + render.Relative(created.AsTime())
		}
		lines := []string{r.hook.GetUrl(), render.Dim(facts, t)}
		if problem := r.hook.GetProblem(); problem != "" {
			lines = append(lines, render.Bad("It takes no event until its settings read. "+problem, t))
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
			lines = append(lines, render.Dim("Events of one "+r.hook.GetCoalesceKey()+" run once they went quiet.", t))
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
		return []string{"Each event received lately, what became of it and why."}
	}
	return []string{"Whether icebath takes events, where it listens, and how many events a webhook takes."}
}

// Buttons for the row in hand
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

// Action on the webhook of the row in hand, nothing on any other row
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

// Adds a webhook, its kind picked first when there are several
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

// The kind of the name as the list has it, the signed events for none or one the list does not name
func (p *page) kind(name string) *webhooksv1.Kind {
	for _, kind := range p.kinds {
		if kind.GetName() == name {
			return kind
		}
	}
	return &webhooksv1.Kind{Name: name, Title: "Signed events", Posted: true}
}

// The scheme of signature of the name as the list has it, any scheme for none or one the list does not name
func (p *page) scheme(name string) *webhooksv1.Scheme {
	for _, scheme := range p.schemes {
		if scheme.GetName() == name {
			return scheme
		}
	}
	return &webhooksv1.Scheme{Name: "auto", Title: "Any of them", About: "Whatever scheme the event comes signed in"}
}

// The schemes a webhook's form offers, any first, each with what signs that way
func (p *page) schemeChoices() []cards.Choice {
	var choices []cards.Choice
	for _, scheme := range p.schemes {
		choices = append(choices, cards.Choice{Value: scheme.GetName(), Label: scheme.GetTitle() + " · " + scheme.GetAbout()})
	}
	if len(choices) == 0 {
		choices = []cards.Choice{{Value: "auto", Label: "Any of them"}}
	}
	return choices
}

// The lines a sender follows to post to the webhook signed as it takes, with its address
func (p *page) sender(hook *webhooksv1.Hook) tea.Cmd {
	t := p.kit.Env.Theme
	lines := []string{"How a sender signs each event it posts to " + hook.GetName() + ", as " + p.scheme(hook.GetScheme()).GetTitle() + ".", ""}
	for _, line := range hook.GetSender() {
		lines = append(lines, line, "")
	}
	lines = append(lines, render.Dim("The secret is the one shown when the webhook was made or rotated. Rotate it for a new one.", t))
	return p.hub.Push(cards.NewPage(p.kit.Env, cards.PageSpec{Title: "Signing for " + hook.GetName(), Key: "webhooks.sender",
		Lines: func(w int) []string {
			var out []string
			for _, line := range lines {
				out = append(out, strings.Split(render.Wrap(line, max(w, 20)), "\n")...)
			}
			return out
		}}))
}

// What can be done with a webhook, picked from a list
func (p *page) menu(hook *webhooksv1.Hook) tea.Cmd {
	toggle := tui.Choice{ID: "toggle", Title: "Disable", Detail: "Refuse its events until it is enabled"}
	if !hook.GetEnabled() {
		toggle = tui.Choice{ID: "toggle", Title: "Enable", Detail: "Take its events again"}
	}
	choices := []tui.Choice{
		{ID: "edit", Title: "Edit", Detail: "What it takes, what it does and where it delivers"},
		{ID: "test", Title: "Test", Detail: "Send it a signed test event, as a service would"},
		{ID: "events", Title: "Events", Detail: "What it received lately and what became of each"},
		toggle,
	}
	lines := []string{hook.GetUrl()}
	if hook.GetDeclared() {
		// A route the settings declare changes there, and one an administrator declares not at all; neither is removed or rotated here
		choices = choices[1:3]
		lines = append(lines, "Declared in the settings at "+hook.GetSetting()+".")
		if hook.GetManaged() == "" {
			choices = append([]tui.Choice{{ID: "settings", Title: "Edit in Settings", Detail: "Its fields, whether it is on, its secret"}},
				choices...)
		} else {
			lines = append(lines, hook.GetManaged())
		}
	}
	switch {
	case !p.kind(hook.GetKind()).GetPosted():
		choices = append(choices, tui.Choice{ID: "renew", Title: "Renew", Detail: "Make and renew what it subscribes to now"})
	case !hook.GetUnsigned() && hook.GetDeclared():
		choices = append(choices, tui.Choice{ID: "sender", Title: "How to sign", Detail: "The headers a sender sets, for a sender you write"})
	case !hook.GetUnsigned():
		choices = append(choices, tui.Choice{ID: "sender", Title: "How to sign", Detail: "The headers a sender sets, for a sender you write"},
			tui.Choice{ID: "rotate", Title: "Rotate", Detail: "Give it a new secret, shown once, the old one taken for a while"})
	}
	if !hook.GetDeclared() {
		choices = append(choices, tui.Choice{ID: "remove", Title: "Remove", Detail: "The webhook and the events it received", Group: "Danger"})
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
var noToolsets = cards.Choice{Value: "none", Label: "None", Meaning: "Runs use no tool at all."}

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
			Help: "Lower case letters, digits, hyphens and underscores. It is the end of the webhook's address."},
		{ID: "description", Label: "About", Value: hook.GetDescription()},
		{ID: "events", Label: "Events", Kind: cards.FieldList, Value: cards.ItemsValue(hook.GetEvents()), Adding: "Add an event type",
			Help: "Event types it takes, as the sender names them. Every one when none is listed."},
	}
	if !posted {
		fields[0].Help = "Lower case letters, digits, hyphens and underscores, which the webhook is known by."
		fields = append(fields,
			cards.Field{ID: "resources", Label: "Resources", Kind: cards.FieldList, Value: cards.ItemsValue(hook.GetResources()), Required: true,
				Adding: "Add a resource", Help: "What it subscribes to in Microsoft Graph, named as Graph names them."},
			cards.Field{ID: "changes", Label: "Changes", Kind: cards.FieldList, Value: cards.ItemsValue(hook.GetChanges()), Choices: graphChanges,
				Help: "Every kind of change when none is picked."},
			cards.Field{ID: "resource_data", Label: "Content", Kind: cards.FieldBool, Value: strconv.FormatBool(hook.GetResourceData()),
				More: true, Help: "Each notification brings what changed, encrypted for this computer, where Graph allows it."})
	}
	fields = append(fields, []cards.Field{
		{ID: "prompt", Label: "Prompt", Value: hook.GetPrompt(), Help: "What the agent is sent, with {fields} of the event filled in."},
		{ID: "deliver", Label: "Deliver", Kind: cards.FieldChoice, Value: hook.GetDeliver(), Picked: true, Says: said},
		{ID: "enabled", Label: "On", Kind: cards.FieldBool, Value: strconv.FormatBool(hook.GetEnabled())},
		{ID: "skills", Label: "Skills", Kind: cards.FieldList, Value: cards.ItemsValue(hook.GetSkills()), Choices: skills, More: true,
			Adding: "Add a skill"},
		{ID: "writable", Label: "Writable folders", Kind: cards.FieldList, Value: cards.ItemsValue(hook.GetWritable()), Path: cards.PathFolder,
			Adding: "Add a folder", Help: "Folders runs may write to."},
		{ID: "deliver_only", Label: "Relay", Kind: cards.FieldBool, Value: strconv.FormatBool(hook.GetDeliverOnly()), More: true,
			Help: "The prompt is delivered as it is, with no agent."},
		{ID: "cron_job", Label: "Job", Kind: cards.FieldChoice, Value: hook.GetCronJob(), Choices: p.jobChoices(hook.GetCronJob()), Unset: true,
			More: true,
			Help: "A scheduled job each event runs instead of a run of its own, the event told to that run alone."},
		{ID: "script", Label: "Script", Value: hook.GetScript(), More: true,
			Help: "A script of the profile's scripts folder that reads each event and drops it, or writes the event to use instead."},
		{ID: "filters", Label: "Filters", Value: hook.GetFilters(), More: true, Help: "JSON each event must pass."},
		{ID: "coalesce_key", Label: "Group", Value: hook.GetCoalesceKey(), More: true,
			Help: "A field naming the thing events are of. A burst of events of one thing runs once."},
		{ID: "coalesce_window", Label: "Quiet", Kind: cards.FieldNumber, Value: number(cmp.Or(hook.GetCoalesceWindow(), webhooksconfig.CoalesceWindow)),
			Unit: "seconds", More: true, Help: "Quiet after the last event of a group before it runs."},
		{ID: "coalesce_max_wait", Label: "Longest", Kind: cards.FieldNumber,
			Value: number(cmp.Or(hook.GetCoalesceMaxWait(), webhooksconfig.CoalesceMaxWait)), Unit: "seconds",
			More: true, Help: "Longest the first event of a group waits."},
		{ID: "toolsets", Label: "Toolsets", Kind: cards.FieldList, Value: held, Choices: append([]cards.Choice{noToolsets}, toolsets...),
			More: true, Adding: "Add a toolset", Help: "The only toolsets runs may use."},
	}...)
	if posted {
		fields = append(fields, cards.Field{ID: "scheme", Label: "Signature", Kind: cards.FieldChoice, Value: cmp.Or(hook.GetScheme(), "auto"),
			Choices: p.schemeChoices(), More: true,
			Help: "How the service signs each event. Any takes every scheme; one named takes that one alone. A sender you write uses the " +
				"generic one, whose headers How to sign shows."},
			cards.Field{ID: "unsigned", Label: "Unsigned", Kind: cards.FieldBool,
				Value: strconv.FormatBool(hook.GetUnsigned()), More: true,
				Help: "It takes events with no signature, which only a listener of this computer alone may."})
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
		title = "New webhook of " + kind.GetTitle()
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

// The webhook of the kind the form's values make, or what is wrong with one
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

// Saves the webhook, showing its secret when it was given one; the form it was sent from, nil for none, takes no second send meanwhile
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

// Shows the address and the secret of a webhook, the secret this once
func (p *page) secret(hook *webhooksv1.Hook, secret string) tea.Cmd {
	t := p.kit.Env.Theme
	lines := []string{"Give these to the service that posts to the webhook. The secret is shown this once, and a new one can be made later.",
		"", render.Dim("Address", t), hook.GetUrl(), "", render.Dim("Secret", t), secret}
	if until := hook.GetPreviousUntil(); until != nil {
		lines = append(lines, "", render.Warm("The old secret is taken too until "+until.AsTime().Local().Format("Jan 2 15:04")+
			", so the service can move over before it is refused.", t))
	}
	if sender := hook.GetSender(); len(sender) > 0 {
		lines = append(lines, "", render.Dim("How a sender signs, as "+p.scheme(hook.GetScheme()).GetTitle(), t))
		lines = append(lines, sender...)
	}
	return p.hub.Push(cards.NewPage(p.kit.Env, cards.PageSpec{Title: "Secret of " + hook.GetName(), Key: "webhooks.secret",
		Lines: func(w int) []string {
			var out []string
			for _, line := range lines {
				out = append(out, strings.Split(render.Wrap(line, max(w, 20)), "\n")...)
			}
			return out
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

// Has what the kind of the webhook keeps put right now, such as its subscriptions of Microsoft Graph, saying what was done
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
	p.list.Confirm(cards.Question{Text: "Remove " + hook.GetName() + "? Its address refuses events from then on, and the events it received go.",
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

// Sends the webhook a test event, the JSON of it and its type asked first
func (p *page) test(hook *webhooksv1.Hook) tea.Cmd {
	kind := "test"
	if events := hook.GetEvents(); len(events) > 0 {
		kind = events[0]
	}
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title: "Test " + hook.GetName(),
		Fields: []cards.Field{
			{ID: "payload", Label: "Payload", Help: "JSON of the event."},
			{ID: "event", Label: "Type", Value: kind, Help: "The webhook takes only the types it names."},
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

// The events received lately, of one webhook when named
func (p *page) events(name string) tea.Cmd {
	t := p.kit.Env.Theme
	var received []*webhooksv1.Delivery
	loaded := false
	var failed error
	var list *cards.List
	// Count of the reads asked and the newest one shown, the count of the times the events read changed, and the rows as last made of them
	asked, heard, gen := 0, 0, 0
	var rows table
	title := "Events"
	if name != "" {
		title = "Events of " + name
	}
	// Reads the events again, beside a spinner along the bottom until they come; a read that answers after one asked later is dropped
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
				case err != nil && len(received) > 0:
					// The events read before stay, and why they could not be read again is said along the bottom
					return p.hub.Fail(tui.Reason(err))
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
		// The rows are made again only once the events or the look changed, and once a second for how long ago each came, the very rows
		// handed back while they read the same
		Rows: func() [][]string {
			return rows.of(gen, p.kit.Env.Theme.ID(), true, func() [][]string {
				t := p.kit.Env.Theme
				out := make([][]string, len(received))
				for i, r := range received {
					out[i] = []string{render.Relative(r.GetAt().AsTime()), render.Dim(r.GetHook()+" · "+r.GetEvent(), t), outcome(r.GetStatus(), t)}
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
				// The spinner along the bottom tells of the first read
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

// What became of an event, in the colour of what it means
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
