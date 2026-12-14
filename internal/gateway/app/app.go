package app

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	accessapp "github.com/nickheyer/icebath/v2/internal/gateway/access/app"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	gatewayv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/gateway/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/gateway/v1/gatewayv1connect"
	packagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1/packagesv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the ID for the chat apps screen.
const Screen = "chatapps"

const appsContext = "chatapps"

var appsKeys = []keys.Action{
	{ID: "chatapps.connect", Context: appsContext, Label: "connect", Doc: "Reconnect the selected chat app", Default: []string{"c"}},
	{ID: "chatapps.turn", Context: appsContext, Label: "toggle", Doc: "Enable or disable the selected chat app", Default: []string{"t"}},
	{ID: "chatapps.people", Context: appsContext, Label: "people", Doc: "Manage allowed users for your chat apps", Default: []string{"p"}},
}

// refresh is the polling interval while the chat apps list is visible.
const refresh = 3 * time.Second

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := gatewayv1connect.NewGatewayServiceClient(conn)
	packages := packagesv1connect.NewPackageServiceClient(conn)
	values := configv1connect.NewConfigServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupAutomation,
		Order:   51,
		Title:   "Chat apps",
		Short:   "Connect and manage chat apps",
		Slash:   []string{"chatapps"},
		Aliases: []string{"apps", "platforms"},
		Usage:   "[@profile]",
		Actions: appsKeys,
		Where:   map[string]string{appsContext: "chat apps"},
		Pickers: map[string]tui.Picker{gatewayconfig.PickChat: {
			Open: func(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
				return (&chats{kit: kit, hub: hub, service: service, ask: ask}).open()
			},
		}},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, _ := profile.Split(argument)
			return (&page{kit: kit, service: service, packages: packages, values: values, profile: name}).open()
		},
	}}
}

// typedChat is a sentinel choice ID for manually entering a chat ID.
const typedChat = "\x00typed"

// chats runs the chat picker for the app specified in ask.Of.
type chats struct {
	kit     *tui.Kit
	hub     *cards.Hub
	service gatewayv1connect.GatewayServiceClient
	ask     tui.Ask
}

// current returns the currently configured chat address.
func (c *chats) current() string {
	var value string
	yaml.Unmarshal([]byte(c.ask.Values[c.ask.Key]), &value)
	return value
}

func (c *chats) open() tea.Cmd {
	if c.ask.Of == "" {
		return c.typed(c.current())
	}
	// Show the picker over the requesting view unless the user navigated away while loading.
	asking := c.hub.Top()
	note := c.hub.Busy("Loading chats...")
	return tui.Call(c.hub, func() (*gatewayv1.ChatsResponse, error) {
		return c.service.Chats(c.kit.Env.Ctx, &gatewayv1.ChatsRequest{Profile: c.ask.Profile, App: c.ask.Of})
	}, func(listed *gatewayv1.ChatsResponse) tea.Cmd {
		c.hub.Over(note)
		if c.hub.Top() != asking {
			return nil
		}
		var choices []tui.Choice
		for _, chat := range listed.GetChats() {
			detail := chat.GetAddress()
			if chat.GetHome() {
				detail += " (current home chat)"
			}
			choices = append(choices, tui.Choice{ID: chat.GetAddress(), Title: cmp.Or(chat.GetTitle(), chat.GetAddress()), Detail: detail,
				Group: "Chats"})
		}
		choices = append(choices, tui.Choice{ID: typedChat, Title: "Other chat", Detail: "Enter a chat ID", Group: "Chats"})
		current := c.current()
		return c.kit.PickAsked(c.hub, c.ask, cmp.Or(c.ask.Title, "Chat"), c.ask.Intro, cmp.Or(c.ask.Verb, "Choose"), choices, current,
			func(choice tui.Choice) tea.Cmd {
				if choice.ID == typedChat {
					return c.typed(current)
				}
				return c.done(choice.ID)
			})
	})
}

// typed prompts the user to enter a chat ID, optionally with a thread suffix.
func (c *chats) typed(current string) tea.Cmd {
	field := cards.Field{ID: "chat", Label: "Chat", Value: current, Required: true,
		Help: "Enter a chat ID or chat:thread for a specific thread or topic."}
	return c.kit.Ask(c.hub, cmp.Or(c.ask.Title, "Chat"), field, cmp.Or(c.ask.Verb, "Choose"), func(text string) tea.Cmd {
		return c.done(strings.TrimSpace(text))
	})
}

func (c *chats) done(address string) tea.Cmd {
	value, _ := yaml.Marshal(address)
	return c.ask.Done(map[string]string{c.ask.Key: strings.TrimSpace(string(value))})
}

// page manages the chat apps screen for one profile.
type page struct {
	kit     *tui.Kit
	service gatewayv1connect.GatewayServiceClient
	// packages installs missing binaries required by a chat app.
	packages packagesv1connect.PackageServiceClient
	// values enables config switches suggested by a chat app remedy.
	values configv1connect.ConfigServiceClient
	// profile is the target profile, or the active profile when empty.
	profile string
	hub     *cards.Hub
	list    *cards.List
	apps    []*gatewayv1.App
	loaded  bool
	err     error
	// found tracks distinct list revisions; asked and taken order concurrent list loads.
	found        uint64
	asked, taken uint64
	// reading is the ID of the active busy notification.
	reading int
	// rows caches the sorted app list from the last table build.
	rows []*gatewayv1.App
	// drawn caches rendered cells and the state key used to build them.
	drawn struct {
		ok    bool
		found uint64
		look  theme.ID
		clock string
		cells [][]string
	}
	// watching tracks whether background polling is active; chains cancels stale polling loops.
	watching bool
	chains   uint64
}

// waits reports whether an app requires user action, failed, or is missing required settings.
func waits(a *gatewayv1.App) bool {
	switch a.GetState() {
	case gatewayv1.State_STATE_OFF:
		return false
	case gatewayv1.State_STATE_FAILED, gatewayv1.State_STATE_INCOMPLETE:
		return true
	}
	return a.GetNote() != ""
}

// heading returns the group heading for an app.
func heading(a *gatewayv1.App) string {
	switch {
	case waits(a):
		return "Needs attention"
	case a.GetState() == gatewayv1.State_STATE_OFF:
		return "Off"
	}
	return "On"
}

func (p *page) open() tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Chat apps",
		Glyph:   t.Glyphs.Send,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{appsContext},
		Primary: "hub.use",
		Status:  p.status,
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Rows:    p.table,
		Group:   func(i int) string { return heading(p.rows[i]) },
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
			return facts(p.rows[i])
		},
		Words: func(i int) string { return p.rows[i].GetName() + " " + p.rows[i].GetAbout() },
		Empty: func() string {
			if !p.loaded {
				// The bottom spinner indicates the initial load.
				return ""
			}
			return tui.Waiting(p.loaded, p.err, "No chat apps yet.")
		},
		OnFocus: func(*cards.List) tea.Cmd { return p.watch() },
		Free:    map[string]bool{"hub.refresh": true, "chatapps.people": true},
		Hints:   func(_ *cards.List, i int) []wm.Hint { return p.hints(i) },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": p.with(p.use),
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.reading = p.hub.Busy("Loading chat apps...")
				return p.load()
			},
			"chatapps.connect": p.with(p.connect),
			"chatapps.turn":    p.with(p.turn),
			"chatapps.people":  func(*cards.List, int) tea.Cmd { return p.people() },
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.hub.OnClose(p.unwatch)
	p.reading = p.hub.Busy("Loading chat apps...")
	return tea.Batch(cmd, p.load(), p.watch())
}

// status returns the summary displayed in the frame footer.
func (p *page) status() string {
	if !p.loaded || p.err != nil {
		return ""
	}
	on, connected := 0, 0
	for _, a := range p.apps {
		if a.GetState() != gatewayv1.State_STATE_OFF {
			on++
		}
		if a.GetState() == gatewayv1.State_STATE_CONNECTED {
			connected++
		}
	}
	if on == 0 {
		return "None enabled"
	}
	return strconv.Itoa(connected) + " connected · " + strconv.Itoa(on) + " enabled"
}

// load refreshes the chat app list and clears the busy indicator. Out-of-order and unchanged responses are ignored.
func (p *page) load() tea.Cmd {
	p.asked++
	asked, noted := p.asked, p.hub.Waiting()
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		listed, err := p.service.List(p.kit.Env.Ctx, &gatewayv1.ListRequest{Profile: p.profile})
		return func() tea.Cmd {
			p.hub.Over(p.reading)
			if asked < p.taken {
				return nil
			}
			p.taken = asked
			changed := p.take(listed.GetApps(), err)
			if changed {
				p.list.Refresh()
			}
			if err != nil && (changed || noted) {
				return p.hub.Fail(lang.Reason(err))
			}
			return nil
		}
	})
}

// take stores the latest app list and reports whether the state changed.
func (p *page) take(apps []*gatewayv1.App, err error) bool {
	same := p.loaded && (err == nil) == (p.err == nil)
	switch {
	case !same:
	case err != nil:
		same = lang.Reason(err) == lang.Reason(p.err)
	default:
		same = slices.EqualFunc(p.apps, apps, func(a, b *gatewayv1.App) bool { return proto.Equal(a, b) })
	}
	p.loaded, p.err = true, err
	if same {
		return false
	}
	if err == nil {
		p.apps = apps
	}
	p.found++
	return true
}

// table returns cached row cells unless the list revision, theme, or relative timestamps changed.
func (p *page) table() [][]string {
	look, clock := p.kit.Env.Theme.ID(), p.clock()
	d := &p.drawn
	if d.ok && d.found == p.found && d.look == look && d.clock == clock {
		return d.cells
	}
	p.rows = p.order()
	cells := make([][]string, len(p.rows))
	for i, a := range p.rows {
		cells[i] = p.cells(a)
	}
	d.ok, d.found, d.look, d.clock, d.cells = true, p.found, look, clock, cells
	return cells
}

// clock formats relative connection and retry timestamps for cache invalidation.
func (p *page) clock() string {
	var said strings.Builder
	for _, a := range p.apps {
		if since := a.GetSince(); since != nil {
			said.WriteString(strs.Relative(since.AsTime()))
		}
		said.WriteByte(0)
		if next := a.GetNext(); next != nil {
			if until := time.Until(next.AsTime()); until > 0 {
				said.WriteString(strs.About(until))
			}
		}
		said.WriteByte(0)
	}
	return said.String()
}

// watch starts a periodic refresh loop while the list is visible. Only one loop runs at a time.
func (p *page) watch() tea.Cmd {
	if p.watching {
		return nil
	}
	p.watching = true
	p.chains++
	return p.tick(p.chains)
}

// tick schedules the next poll in chain, stopping if superseded or hidden.
func (p *page) tick(chain uint64) tea.Cmd {
	return tui.After(p.kit.Env.Ctx, refresh, func() tea.Cmd {
		switch {
		case chain != p.chains:
			return nil
		case !p.hub.Shown():
			p.watching = false
			return nil
		case p.hub.Waiting():
			return p.tick(chain)
		}
		return tea.Batch(p.load(), p.tick(chain))
	})
}

// unwatch stops the background polling loop when the list is hidden.
func (p *page) unwatch() tea.Cmd {
	p.watching = false
	p.chains++
	return nil
}

// order returns apps sorted by status group: needs attention, enabled, then disabled.
func (p *page) order() []*gatewayv1.App {
	if !p.loaded || p.err != nil {
		return nil
	}
	rows := slices.Clone(p.apps)
	slices.SortStableFunc(rows, func(a, b *gatewayv1.App) int { return cmp.Compare(rank(a), rank(b)) })
	return rows
}

// rank returns the sort priority for an app group.
func rank(a *gatewayv1.App) int {
	switch {
	case waits(a):
		return 0
	case a.GetState() == gatewayv1.State_STATE_OFF:
		return 2
	}
	return 1
}

// standing returns a short status label for an app.
func (p *page) standing(a *gatewayv1.App) string {
	t := p.kit.Env.Theme
	if program := a.GetNeeds(); program != "" && a.GetState() != gatewayv1.State_STATE_OFF {
		return render.Warm("Needs "+program, t)
	}
	if remedy := a.GetRemedy(); remedy != nil && a.GetState() != gatewayv1.State_STATE_OFF {
		return render.Warm(remedy.GetState(), t)
	}
	switch a.GetState() {
	case gatewayv1.State_STATE_CONNECTED:
		if a.GetNote() != "" {
			return render.Warm("Action needed", t)
		}
		return render.Good("Connected", t)
	case gatewayv1.State_STATE_CONNECTING:
		if a.GetNote() != "" {
			return render.Warm("Action needed", t)
		}
		return render.Cool("Connecting", t)
	case gatewayv1.State_STATE_FAILED:
		return render.Warm("Not connected", t)
	case gatewayv1.State_STATE_INCOMPLETE:
		return render.Warm("Not set up", t)
	case gatewayv1.State_STATE_ELSEWHERE:
		return render.Dim("Running elsewhere", t)
	}
	return render.Dim("Off", t)
}

// cells returns the display columns for an app row.
func (p *page) cells(a *gatewayv1.App) []string {
	t := p.kit.Env.Theme
	more := a.GetAbout()
	switch a.GetState() {
	case gatewayv1.State_STATE_CONNECTED:
		if account := a.GetAccount(); account != "" {
			more = "Account: " + account
		}
	case gatewayv1.State_STATE_FAILED:
		more = strs.Line(a.GetProblem())
	}
	if note := a.GetNote(); note != "" && a.GetState() != gatewayv1.State_STATE_OFF {
		more = strs.Line(note)
	}
	return []string{a.GetTitle(), p.standing(a), render.Dim(more, t)}
}

// detail returns the description lines displayed below the list for the selected app.
func (p *page) detail(a *gatewayv1.App) []string {
	t := p.kit.Env.Theme
	title := a.GetTitle()
	var blocks [][]string
	if note := a.GetNote(); note != "" && a.GetState() != gatewayv1.State_STATE_OFF {
		blocks = append(blocks, []string{note})
	}
	switch a.GetState() {
	case gatewayv1.State_STATE_FAILED:
		lines := []string{strs.Full(cmp.Or(a.GetProblem(), "Last connection attempt failed"))}
		if next := a.GetNext(); next != nil {
			if until := time.Until(next.AsTime()); until > 0 {
				lines = append(lines, render.Dim("Retrying in "+strs.About(until)+".", t))
			}
		}
		blocks = append(blocks, lines)
	case gatewayv1.State_STATE_INCOMPLETE:
		blocks = append(blocks, []string{title + " needs more settings to connect."})
	case gatewayv1.State_STATE_ELSEWHERE:
		blocks = append(blocks, []string{title + " is connected in another icebath process."})
	default:
		if about := strs.Full(a.GetAbout()); about != "" {
			blocks = append(blocks, []string{about})
		} else if len(blocks) == 0 {
			blocks = append(blocks, []string{title})
		}
	}
	return render.Blocks(blocks...)
}

// facts returns metadata fields for a connected app.
func facts(a *gatewayv1.App) []render.Fact {
	if a.GetState() != gatewayv1.State_STATE_CONNECTED {
		return nil
	}
	since := ""
	if at := a.GetSince(); at != nil {
		since = strs.Relative(at.AsTime())
	}
	out := []render.Fact{{Label: "Account", Value: a.GetAccount()}, {Label: "Since", Value: since}}
	// The address to enter in the app's console, for an app that receives webhooks.
	if webhook := a.GetWebhook(); webhook != "" {
		out = append(out, render.Fact{Label: "Webhook address", Value: webhook})
	}
	return out
}

// hints returns the footer action hints for the selected app.
func (p *page) hints(i int) []wm.Hint {
	people := wm.Hint{Action: "chatapps.people"}
	if i < 0 || i >= len(p.rows) {
		return []wm.Hint{people}
	}
	if p.rows[i].GetNeeds() != "" {
		return []wm.Hint{{Action: "hub.use", Label: "install"}, {Action: "chatapps.turn", Label: "disable"}, people}
	}
	if p.rows[i].GetRemedy() != nil {
		return []wm.Hint{{Action: "hub.use", Label: "fix"}, {Action: "chatapps.turn", Label: "disable"}, people}
	}
	switch p.rows[i].GetState() {
	case gatewayv1.State_STATE_OFF:
		return []wm.Hint{{Action: "hub.use", Label: "set up"}, {Action: "chatapps.turn", Label: "enable"}, people}
	case gatewayv1.State_STATE_INCOMPLETE:
		return []wm.Hint{{Action: "hub.use", Label: "set up"}, {Action: "chatapps.turn", Label: "disable"}, people}
	case gatewayv1.State_STATE_ELSEWHERE:
		return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "chatapps.turn", Label: "disable"}, people}
	}
	return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "chatapps.connect", Label: "reconnect"}, {Action: "chatapps.turn", Label: "disable"}, people}
}

// with wraps a row action handler to ignore invalid row indices.
func (p *page) with(do func(a *gatewayv1.App) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if i < 0 || i >= len(p.rows) {
			return nil
		}
		return do(p.rows[i])
	}
}

// settings opens the configuration screen for an app.
func (p *page) settings(a *gatewayv1.App) tea.Cmd {
	return tea.Batch(p.hub.Leave(), p.kit.Open(configapp.Settings, profile.Join(p.profile, a.GetSection())))
}

// people opens the People access screen.
func (p *page) people() tea.Cmd {
	return tea.Batch(p.hub.Leave(), p.kit.Open(accessapp.Screen, profile.Join(p.profile, "")))
}

// use handles activating an app row.
func (p *page) use(a *gatewayv1.App) tea.Cmd {
	switch a.GetState() {
	case gatewayv1.State_STATE_OFF, gatewayv1.State_STATE_INCOMPLETE:
		return p.settings(a)
	}
	// Prompt to install a missing prerequisite binary.
	if program := a.GetNeeds(); program != "" {
		p.list.Confirm(cards.Question{Text: "Install " + program + "? " + a.GetTitle() + " will connect after installation.", Verb: "Install"},
			func() tea.Cmd { return p.install(a) })
		return p.hub.PopTo(p.list)
	}
	// Prompt to enable a suggested config switch.
	if remedy := a.GetRemedy(); remedy != nil {
		p.list.Confirm(cards.Question{Text: remedy.GetAsk(), Verb: "Enable"}, func() tea.Cmd { return p.remedy(a) })
		return p.hub.PopTo(p.list)
	}
	choices := []tui.Choice{{ID: "settings", Title: "Settings", Detail: "Connection settings and access rules for " + a.GetTitle()}}
	if a.GetState() != gatewayv1.State_STATE_ELSEWHERE {
		choices = append(choices, tui.Choice{ID: "connect", Title: "Reconnect", Detail: "Reconnect to the chat app"})
	}
	choices = append(choices, tui.Choice{ID: "people", Title: "People", Detail: "Manage allowed users for your chat apps"},
		tui.Choice{ID: "off", Title: "Disable", Detail: "Disconnect while keeping the configuration"})
	return p.kit.PickFrom(p.hub, a.GetTitle(), p.detail(a)[:1], "Open", choices, "", func(choice tui.Choice) tea.Cmd {
		switch choice.ID {
		case "settings":
			return p.settings(a)
		case "connect":
			return p.connect(a)
		case "people":
			return p.people()
		}
		return p.turn(a)
	})
}

// act runs an app mutation, shows a completion toast, and reloads the list.
func act[R any](p *page, busy string, call func() (R, error), said string) tea.Cmd {
	p.hub.Busy(busy)
	return tui.Call(p.hub, call, func(R) tea.Cmd {
		return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(said), p.load())
	})
}

// connect triggers an immediate reconnect for an enabled, configured app.
func (p *page) connect(a *gatewayv1.App) tea.Cmd {
	switch a.GetState() {
	case gatewayv1.State_STATE_OFF:
		return p.hub.Fail(a.GetTitle() + " is disabled. Enable it first.")
	case gatewayv1.State_STATE_INCOMPLETE:
		return p.hub.Fail(a.GetTitle() + " is missing required settings. Open its settings to configure them.")
	}
	return act(p, "Connecting "+a.GetTitle()+"...", func() (*gatewayv1.ReconnectResponse, error) {
		return p.service.Reconnect(p.kit.Env.Ctx, &gatewayv1.ReconnectRequest{Profile: p.profile, App: a.GetName()})
	}, a.GetTitle()+" is reconnecting.")
}

// remedy enables the app's suggested config switch and reconnects.
func (p *page) remedy(a *gatewayv1.App) tea.Cmd {
	key := a.GetRemedy().GetKey()
	if key == "" {
		return nil
	}
	p.hub.Busy("Enabling...")
	return tui.Call(p.hub, func() (*configv1.SetResponse, error) {
		return p.values.Set(p.kit.Env.Ctx, &configv1.SetRequest{Profile: p.profile, Key: key, Value: "true"})
	}, func(*configv1.SetResponse) tea.Cmd { return p.connect(a) })
}

// install installs the app's missing dependency and reconnects on success.
func (p *page) install(a *gatewayv1.App) tea.Cmd {
	program := a.GetNeeds()
	if program == "" {
		return nil
	}
	terminal := packagesapp.Terminal(p.kit)
	worked := false
	return p.kit.Job(p.hub, "Installing "+program, func(out tui.Output) tui.Outcome {
		stream, err := p.packages.Install(p.kit.Env.Ctx, &packagesv1.InstallRequest{Profile: p.profile, Terminal: terminal,
			Names: []string{program}})
		if err != nil {
			return tui.Outcome{Err: err}
		}
		outcome := packagesapp.Follow(out, stream)
		worked = outcome.Err == nil && !outcome.Problems
		return outcome
	}, func() tea.Cmd {
		if !worked {
			return p.load()
		}
		return p.connect(a)
	})
}

// turn enables a configured app immediately, opens settings when credentials are missing, or prompts before disabling it.
func (p *page) turn(a *gatewayv1.App) tea.Cmd {
	set := func(on bool, busy, said string) tea.Cmd {
		return act(p, busy, func() (*gatewayv1.TurnResponse, error) {
			return p.service.Turn(p.kit.Env.Ctx, &gatewayv1.TurnRequest{Profile: p.profile, App: a.GetName(), On: on})
		}, said)
	}
	if a.GetState() == gatewayv1.State_STATE_OFF {
		p.hub.Busy("Enabling " + a.GetTitle() + "...")
		return tui.Async(func() func() tea.Cmd {
			ctx := p.kit.Env.Ctx
			// Default-enabled platforms without credentials report STATE_OFF while their enabled toggle is already true.
			if got, err := p.values.Get(ctx, &configv1.GetRequest{Profile: p.profile, Key: gatewayconfig.Enabled(a.GetName())}); err == nil &&
				strings.TrimSpace(got.GetSetting().GetValue()) == "true" {
				return func() tea.Cmd {
					p.hub.Quiet()
					return p.settings(a)
				}
			}
			_, err := p.service.Turn(ctx, &gatewayv1.TurnRequest{Profile: p.profile, App: a.GetName(), On: true})
			return func() tea.Cmd {
				if connect.CodeOf(err) == connect.CodeFailedPrecondition {
					p.hub.Quiet()
					return p.settings(a)
				}
				if err != nil {
					return p.hub.Fail(lang.Reason(err))
				}
				return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(a.GetTitle()+" enabled."), p.load())
			}
		})
	}
	p.list.Confirm(cards.Question{Text: "Disable " + a.GetTitle() + "? The agent will stop replying there, but existing settings are preserved.", Verb: "Disable"},
		func() tea.Cmd { return set(false, "Disabling "+a.GetTitle()+"...", a.GetTitle()+" disabled.") })
	return p.hub.PopTo(p.list)
}
