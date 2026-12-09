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

// Screen is the ID for the chat apps screen
const Screen = "chatapps"

const appsContext = "chatapps"

var appsKeys = []keys.Action{
	{ID: "chatapps.connect", Context: appsContext, Label: "connect", Doc: "Connect the selected chat app again", Default: []string{"c"}},
	{ID: "chatapps.turn", Context: appsContext, Label: "toggle", Doc: "Enable or disable the selected chat app", Default: []string{"t"}},
	{ID: "chatapps.people", Context: appsContext, Label: "people", Doc: "See who may write to your chat apps", Default: []string{"p"}},
}

// How often the list is read again while it is visible, because connections come and go on their own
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

// typedChat is the choice ID for a chat that the user types by ID, and no real chat address matches it
const typedChat = "\x00typed"

// chats is the chat picker for one app, which the asking setting sets in its Of field. It lists the chats that the host knows for that
// app, and a choice to type a chat ID.
type chats struct {
	kit     *tui.Kit
	hub     *cards.Hub
	service gatewayv1connect.GatewayServiceClient
	ask     tui.Ask
}

// current returns the chat in the current setting value
func (c *chats) current() string {
	var value string
	yaml.Unmarshal([]byte(c.ask.Values[c.ask.Key]), &value)
	return value
}

func (c *chats) open() tea.Cmd {
	if c.ask.Of == "" {
		return c.typed(c.current())
	}
	// The chats come as a list over the view that asked for them, unless the user left that view while they were read
	asking := c.hub.Top()
	note := c.hub.Busy("Reading the chats...")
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
				detail += ", the home chat now"
			}
			choices = append(choices, tui.Choice{ID: chat.GetAddress(), Title: cmp.Or(chat.GetTitle(), chat.GetAddress()), Detail: detail,
				Group: "Chats"})
		}
		choices = append(choices, tui.Choice{ID: typedChat, Title: "Other chat", Detail: "Type a chat id", Group: "Chats"})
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

// typed asks the user to type the chat ID, with an optional thread after a colon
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

// page is the chat app list for one profile
type page struct {
	kit     *tui.Kit
	service gatewayv1connect.GatewayServiceClient
	// packages installs the program an app needs (install)
	packages packagesv1connect.PackageServiceClient
	// values turns on the switch an app's remedy names (remedy)
	values configv1connect.ConfigServiceClient
	// The profile for the list, or the active profile when empty
	profile string
	hub     *cards.Hub
	list    *cards.List
	apps    []*gatewayv1.App
	loaded  bool
	err     error
	// found counts the changes in the read results, asked counts the requested reads, and taken is the read with the last accepted answer
	found        uint64
	asked, taken uint64
	// reading is the number of the busy note that shows while the chat apps are read
	reading int
	// Apps in the order the rows list them, as last made
	rows []*gatewayv1.App
	// The row cells from the last build, with the change count, the style and the clock words at build time
	drawn struct {
		ok    bool
		found uint64
		look  theme.ID
		clock string
		cells [][]string
	}
	// watching reports whether a read chain runs while the list is visible. chains counts the started chains, and only the newest chain
	// continues.
	watching bool
	chains   uint64
}

// waits reports whether the app waits on the user: it has a note for the user, it failed, or it is on and lacks a setting it needs
func waits(a *gatewayv1.App) bool {
	switch a.GetState() {
	case gatewayv1.State_STATE_OFF:
		return false
	case gatewayv1.State_STATE_FAILED, gatewayv1.State_STATE_INCOMPLETE:
		return true
	}
	return a.GetNote() != ""
}

// heading returns the group heading for an app
func heading(a *gatewayv1.App) string {
	switch {
	case waits(a):
		return "Waiting for you"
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
				// The spinner along the bottom shows the first read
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
				p.reading = p.hub.Busy("Reading the chat apps...")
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
	p.reading = p.hub.Busy("Reading the chat apps...")
	return tea.Batch(cmd, p.load(), p.watch())
}

// status returns the frame's trailer: how many apps are connected and how many are turned on, which changes without moving a row.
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
		return "None turned on"
	}
	return strconv.Itoa(connected) + " connected · " + strconv.Itoa(on) + " turned on"
}

// load reads the chat apps again and ends the reading's busy note. An answer that comes after a later read's answer is dropped, and an
// answer that finds what the reads found before changes nothing, so a read every little while draws nothing again while the apps stay the
// same. A failed read raises a toast with the reason when the failure is new or the user asked for the read.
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

// Keeps what a read found, reporting whether it differs from what the reads found before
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

// table returns the row cells. It builds them again only when the read results, the style or the app clock words change. Otherwise it
// returns the earlier cells unchanged, and the list treats them as unchanged rows.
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

// clock returns the clock words in the app details: how long each app has been connected and when each failed app is retried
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

// watch reads the chat apps again every few seconds while the list is visible. Only one read chain runs at a time. The chain ends once the
// list leaves the screen, and the list starts another chain when it comes back into view.
func (p *page) watch() tea.Cmd {
	if p.watching {
		return nil
	}
	p.watching = true
	p.chains++
	return p.tick(p.chains)
}

// tick schedules the next read in a chain. It ends the chain once a newer chain replaces it or the list leaves the screen.
func (p *page) tick(chain uint64) tea.Cmd {
	return tui.Behind(func() func() tea.Cmd {
		time.Sleep(refresh)
		return func() tea.Cmd {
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
		}
	})
}

// unwatch ends the read chain when the list leaves the screen. A pending read in that chain ends on its own, and the list starts a new
// chain at once when it comes back into view.
func (p *page) unwatch() tea.Cmd {
	p.watching = false
	p.chains++
	return nil
}

// order returns the rows after the apps are read: apps waiting on the user, enabled apps, then disabled apps, each group in app order
func (p *page) order() []*gatewayv1.App {
	if !p.loaded || p.err != nil {
		return nil
	}
	rows := slices.Clone(p.apps)
	slices.SortStableFunc(rows, func(a, b *gatewayv1.App) int { return cmp.Compare(rank(a), rank(b)) })
	return rows
}

// rank returns the heading position for an app: waiting for you, then on, then off
func rank(a *gatewayv1.App) int {
	switch {
	case waits(a):
		return 0
	case a.GetState() == gatewayv1.State_STATE_OFF:
		return 2
	}
	return 1
}

// standing returns the app state in a word or two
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
			return render.Warm("Waits for you", t)
		}
		return render.Good("Connected", t)
	case gatewayv1.State_STATE_CONNECTING:
		if a.GetNote() != "" {
			return render.Warm("Waits for you", t)
		}
		return render.Cool("Connecting", t)
	case gatewayv1.State_STATE_FAILED:
		return render.Warm("Not connected", t)
	case gatewayv1.State_STATE_INCOMPLETE:
		return render.Warm("Not set up", t)
	case gatewayv1.State_STATE_ELSEWHERE:
		return render.Dim("Run elsewhere", t)
	}
	return render.Dim("Off", t)
}

// cells returns the cells for a row: the app, its state, and the key fact about that state
func (p *page) cells(a *gatewayv1.App) []string {
	t := p.kit.Env.Theme
	more := a.GetAbout()
	switch a.GetState() {
	case gatewayv1.State_STATE_CONNECTED:
		if account := a.GetAccount(); account != "" {
			more = "As " + account
		}
	case gatewayv1.State_STATE_FAILED:
		more = strs.Line(a.GetProblem())
	}
	if note := a.GetNote(); note != "" && a.GetState() != gatewayv1.State_STATE_OFF {
		more = strs.Line(note)
	}
	return []string{a.GetTitle(), p.standing(a), render.Dim(more, t)}
}

// detail returns the lines under the list about the selected app, cleanly separated by block.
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

// facts returns the labeled values about a connected app: its account and how long it has been connected.
func facts(a *gatewayv1.App) []render.Fact {
	if a.GetState() != gatewayv1.State_STATE_CONNECTED {
		return nil
	}
	since := ""
	if at := a.GetSince(); at != nil {
		since = strs.Relative(at.AsTime())
	}
	return []render.Fact{{Label: "Account", Value: a.GetAccount()}, {Label: "Since", Value: since}}
}

// hints returns the buttons for the current app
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

// with runs do on the current app, and does nothing when no app is current
func (p *page) with(do func(a *gatewayv1.App) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if i < 0 || i >= len(p.rows) {
			return nil
		}
		return do(p.rows[i])
	}
}

// settings opens the app settings, where the user sets the connection details for the app
func (p *page) settings(a *gatewayv1.App) tea.Cmd {
	return tea.Batch(p.hub.Leave(), p.kit.Open(configapp.Settings, profile.Join(p.profile, a.GetSection())))
}

// people opens the chat app people screen
func (p *page) people() tea.Cmd {
	return tea.Batch(p.hub.Leave(), p.kit.Open(accessapp.Screen, profile.Join(p.profile, "")))
}

// use handles enter on an app: an app that is off or incomplete opens its settings, and any other app offers its actions
func (p *page) use(a *gatewayv1.App) tea.Cmd {
	switch a.GetState() {
	case gatewayv1.State_STATE_OFF, gatewayv1.State_STATE_INCOMPLETE:
		return p.settings(a)
	}
	// An app that needs a program installs it, once the user agrees
	if program := a.GetNeeds(); program != "" {
		p.list.Confirm(cards.Question{Text: "Install " + program + "? " + a.GetTitle() + " connects once it is installed.", Verb: "Install"},
			func() tea.Cmd { return p.install(a) })
		return p.hub.PopTo(p.list)
	}
	// An app that lacks a switch turns it on, once the user agrees
	if remedy := a.GetRemedy(); remedy != nil {
		p.list.Confirm(cards.Question{Text: remedy.GetAsk(), Verb: "Enable"}, func() tea.Cmd { return p.remedy(a) })
		return p.hub.PopTo(p.list)
	}
	choices := []tui.Choice{{ID: "settings", Title: "Settings", Detail: "What " + a.GetTitle() + " connects with, and who may write there"}}
	if a.GetState() != gatewayv1.State_STATE_ELSEWHERE {
		choices = append(choices, tui.Choice{ID: "connect", Title: "Connect again", Detail: "Reconnect to the chat app"})
	}
	choices = append(choices, tui.Choice{ID: "people", Title: "People", Detail: "Who may write to your chat apps"},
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

// act runs a change to an app. When the change succeeds, the list is read again and shows the result
func act[R any](p *page, busy string, call func() (R, error), said string) tea.Cmd {
	p.hub.Busy(busy)
	return tui.Call(p.hub, call, func(R) tea.Cmd {
		return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(said), p.load())
	})
}

// connect reconnects the app now
func (p *page) connect(a *gatewayv1.App) tea.Cmd {
	switch a.GetState() {
	case gatewayv1.State_STATE_OFF:
		return p.hub.Fail(a.GetTitle() + " is turned off. Turn it on first.")
	case gatewayv1.State_STATE_INCOMPLETE:
		return p.hub.Fail(a.GetTitle() + " lacks something it needs to connect. Open its settings to fill it in.")
	}
	return act(p, "Connecting "+a.GetTitle()+"...", func() (*gatewayv1.ReconnectResponse, error) {
		return p.service.Reconnect(p.kit.Env.Ctx, &gatewayv1.ReconnectRequest{Profile: p.profile, App: a.GetName()})
	}, a.GetTitle()+" is being connected again.")
}

// remedy turns on the switch the app's row offers, then connects the app again.
func (p *page) remedy(a *gatewayv1.App) tea.Cmd {
	key := a.GetRemedy().GetKey()
	if key == "" {
		return nil
	}
	p.hub.Busy("Turning it on...")
	return tui.Call(p.hub, func() (*configv1.SetResponse, error) {
		return p.values.Set(p.kit.Env.Ctx, &configv1.SetRequest{Profile: p.profile, Key: key, Value: "true"})
	}, func(*configv1.SetResponse) tea.Cmd { return p.connect(a) })
}

// install installs the program the app needs on a job page, then connects the app again once it worked.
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

// Turns the app on, or off after the question
func (p *page) turn(a *gatewayv1.App) tea.Cmd {
	set := func(on bool, busy, said string) tea.Cmd {
		return act(p, busy, func() (*gatewayv1.TurnResponse, error) {
			return p.service.Turn(p.kit.Env.Ctx, &gatewayv1.TurnRequest{Profile: p.profile, App: a.GetName(), On: on})
		}, said)
	}
	if a.GetState() == gatewayv1.State_STATE_OFF {
		return set(true, "Turning "+a.GetTitle()+" on...", a.GetTitle()+" is turned on.")
	}
	p.list.Confirm(cards.Question{Text: "Turn " + a.GetTitle() + " off? Your agent stops answering there. What you set up is kept.", Verb: "Disable"},
		func() tea.Cmd { return set(false, "Turning "+a.GetTitle()+" off...", a.GetTitle()+" is turned off.") })
	return p.hub.PopTo(p.list)
}
