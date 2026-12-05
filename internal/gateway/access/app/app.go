// The screen of the people of the chat apps: the strangers who were given a pairing code and wait, the people let in and those blocked on
// each app, and approving, denying, adding, revoking and blocking them
package app

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	accessv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/gateway/access/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/gateway/access/v1/accessv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the people of the chat apps
const Screen = "pairing"

const peopleContext = "pairing"

var peopleKeys = []keys.Action{
	{ID: "pairing.approve", Context: peopleContext, Label: "approve", Doc: "Approve the selected access request", Default: []string{"a"}},
	{ID: "pairing.block", Context: peopleContext, Label: "block", Doc: "Block the selected person", Default: []string{"b"}},
	{ID: "pairing.code", Context: peopleContext, Label: "code", Doc: "Type a pairing code someone gave you", Default: []string{"c"}},
}

// What the argument of the screen opens over the list, any other argument being a pairing code to approve
const argAdd = "add"

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := accessv1connect.NewAccessServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupSafety,
		Order:   52,
		Title:   "People",
		Short:   "Manage chat access and pending requests",
		Slash:   []string{"pairing"},
		Aliases: []string{"people"},
		Usage:   "[@profile] [add|<code>]",
		Actions: peopleKeys,
		Where:   map[string]string{peopleContext: "people"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			return (&page{kit: kit, service: service, profile: name}).open(rest)
		},
	}}
}

// The list of the people of one profile's chat apps
type page struct {
	kit     *tui.Kit
	service accessv1connect.AccessServiceClient
	// Profile the list was opened on, the one in use when empty
	profile string
	hub     *cards.Hub
	list    *cards.List
	listed  *accessv1.ListResponse
	loaded  bool
	err     error
	// Count of the changes to what the reads found, the count of the reads asked for, and the read whose answer was taken last
	found        uint64
	asked, taken uint64
	// reading is the number of the busy note that shows while the people are read
	reading int
	// Rows as last made, and the words a search reads of each besides its cells
	rows  []row
	words []string
	// Cells of the rows as last made, with the count of the changes, the style and the words of the clock they were made at
	drawn struct {
		ok    bool
		found uint64
		look  theme.ID
		clock string
		cells [][]string
	}
	// What the rows say of the clock as last worded, with the count of the changes and the time it was worded at
	ticked struct {
		at    time.Time
		found uint64
		said  string
	}
	// What each chat app is called by its name, and the list it was made from
	titles map[string]string
	titled *accessv1.ListResponse
}

// Row of the list: a stranger who waits, someone let in, someone blocked, or one that types a code, adds a person, lets the codes that
// wait go or opens the settings
type row struct {
	pairing  *accessv1.Pairing
	person   *accessv1.Person
	blocked  bool
	code     bool
	add      bool
	clear    bool
	settings bool
}

func (p *page) open(argument string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "People",
		Glyph:   t.Glyphs.Approval,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{peopleContext},
		Primary: "hub.use",
		// Who may write to each app shows under the settings row, so no row moves when the people are read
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
			if p.rows[i].settings {
				return p.access()
			}
			return facts(p.rows[i])
		},
		Words: func(i int) string { return p.words[i] },
		Empty: func() string {
			if !p.loaded {
				// The spinner along the bottom tells of the first read
				return ""
			}
			return tui.Waiting(p.loaded, p.err, "")
		},
		Free:  map[string]bool{"hub.add": true, "hub.refresh": true, "pairing.code": true},
		Hints: func(_ *cards.List, i int) []wm.Hint { return p.hints(i) },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use":    p.with(p.use),
			"hub.add":    func(*cards.List, int) tea.Cmd { return p.add() },
			"hub.remove": p.with(p.remove),
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.reading = p.hub.Busy("Reading the people...")
				return p.load(nil)
			},
			"pairing.approve": p.with(p.approve),
			"pairing.block":   p.with(p.block),
			"pairing.code":    func(*cards.List, int) tea.Cmd { return p.code() },
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.reading = p.hub.Busy("Reading the people...")
	var then func() tea.Cmd
	switch argument = strings.TrimSpace(argument); argument {
	case "":
	case argAdd:
		then = p.add
	default:
		then = func() tea.Cmd { return p.redeem(argument) }
	}
	return tea.Batch(cmd, p.load(then))
}

// access returns, for each chat app the profile connects, who may write to it, laid out under the settings row.
func (p *page) access() []render.Fact {
	var facts []render.Fact
	for _, app := range p.listed.GetApps() {
		if app.GetOn() {
			facts = append(facts, render.Fact{Label: app.GetTitle(), Value: app.GetSummary()})
		}
	}
	return facts
}

// load reads the people again, ends the reading's busy note, then runs then. An answer that comes after a later read's answer keeps what
// the later read found, and an answer that finds what the reads found before changes nothing. A failed read raises a toast with the reason
// when the failure is new or the user asked for the read.
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	p.asked++
	asked, noted := p.asked, p.hub.Waiting()
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		listed, err := p.service.List(p.kit.Env.Ctx, &accessv1.ListRequest{Profile: p.profile})
		return func() tea.Cmd {
			p.hub.Over(p.reading)
			var cmds []tea.Cmd
			if asked > p.taken {
				p.taken = asked
				changed := p.take(listed, err)
				if changed {
					p.list.Refresh()
				}
				if err != nil && (changed || noted) {
					cmds = append(cmds, p.hub.Fail(tui.Reason(err)))
				}
			}
			if then != nil {
				cmds = append(cmds, then())
			}
			return tea.Batch(cmds...)
		}
	})
}

// Keeps what a read found, reporting whether it differs from what the reads found before
func (p *page) take(listed *accessv1.ListResponse, err error) bool {
	same := p.loaded && (err == nil) == (p.err == nil)
	switch {
	case !same:
	case err != nil:
		same = tui.Reason(err) == tui.Reason(p.err)
	default:
		same = proto.Equal(p.listed, listed)
	}
	p.loaded, p.err = true, err
	if same {
		return false
	}
	if err == nil {
		p.listed = listed
	}
	p.found++
	return true
}

// Cells of the rows: made again only once what the reads found changed, the style changed or the clock moved on what a row says, otherwise
// the very cells made before, which the list takes as rows that did not change
func (p *page) table() [][]string {
	look, clock := p.kit.Env.Theme.ID(), p.clock()
	d := &p.drawn
	if d.ok && d.found == p.found && d.look == look && d.clock == clock {
		return d.cells
	}
	p.rows = p.order()
	cells := make([][]string, len(p.rows))
	words := make([]string, len(p.rows))
	for i, r := range p.rows {
		cells[i] = p.cells(r)
		words[i] = strings.Join(slices.Concat(r.pairing.GetAliases(), r.person.GetAliases(), []string{r.pairing.GetUser(), r.person.GetUser()}), " ")
	}
	p.words = words
	d.ok, d.found, d.look, d.clock, d.cells = true, p.found, look, clock, cells
	return cells
}

// What the rows say of the clock: when each stranger asked and how long their code still runs, and when each person was let in. Worded
// again at most twice a second, as the list reads its rows each time a card takes a message
func (p *page) clock() string {
	c := &p.ticked
	if c.found == p.found && time.Since(c.at) < time.Second/2 {
		return c.said
	}
	var said strings.Builder
	for _, pairing := range p.listed.GetPending() {
		said.WriteString(render.Relative(pairing.GetAsked().AsTime()))
		said.WriteByte(0)
		if until := time.Until(pairing.GetExpires().AsTime()); until > 0 {
			said.WriteString(strs.About(until))
		}
		said.WriteByte(0)
	}
	for _, person := range p.listed.GetApproved() {
		if at := person.GetAt(); at != nil {
			said.WriteString(render.Relative(at.AsTime()))
		}
		said.WriteByte(0)
	}
	c.at, c.found, c.said = time.Now(), p.found, said.String()
	return c.said
}

// Rows once the people are read: the strangers who wait, the people let in, those blocked, then what else can be done
func (p *page) order() []row {
	if !p.loaded || p.err != nil || p.listed == nil {
		return nil
	}
	var rows []row
	for _, pairing := range p.listed.GetPending() {
		rows = append(rows, row{pairing: pairing})
	}
	for _, person := range p.listed.GetApproved() {
		rows = append(rows, row{person: person})
	}
	for _, person := range p.listed.GetBlocked() {
		rows = append(rows, row{person: person, blocked: true})
	}
	rows = append(rows, row{code: true}, row{add: true})
	if len(p.listed.GetPending()) > 0 {
		rows = append(rows, row{clear: true})
	}
	return append(rows, row{settings: true})
}

// Heading a row is listed under
func heading(r row) string {
	switch {
	case r.pairing != nil:
		return "Waiting to be let in"
	case r.blocked:
		return "Blocked"
	case r.person != nil:
		return "Let in"
	}
	return "More"
}

// What a user calls the app of the name, looked up in the names of the apps as last read
func (p *page) title(name string) string {
	if p.titles == nil || p.titled != p.listed {
		p.titles, p.titled = map[string]string{}, p.listed
		for _, app := range p.listed.GetApps() {
			if _, known := p.titles[app.GetName()]; !known {
				p.titles[app.GetName()] = app.GetTitle()
			}
		}
	}
	if title, known := p.titles[name]; known {
		return title
	}
	return cmp.Or(strs.Capital(name), "Every chat app")
}

// Cells of a row: who it is, the app they are on and how they stand
func (p *page) cells(r row) []string {
	t := p.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch {
	case r.pairing != nil:
		return []string{cmp.Or(r.pairing.GetName(), r.pairing.GetUser()), render.Dim(p.title(r.pairing.GetPlatform()), t),
			render.Warm("Asked "+render.Relative(r.pairing.GetAsked().AsTime()), t)}
	case r.blocked:
		return []string{cmp.Or(r.person.GetName(), r.person.GetUser()), render.Dim(p.title(r.person.GetPlatform()), t), render.Dim("Blocked", t)}
	case r.person != nil:
		how := render.Good("Approved", t)
		if r.person.GetOrigin() != accessv1.Origin_ORIGIN_APPROVED {
			how = render.Cool("In Settings", t)
		}
		return []string{cmp.Or(r.person.GetName(), r.person.GetUser()), render.Dim(p.title(r.person.GetPlatform()), t), how}
	case r.code:
		return []string{"Type a code", opens, render.Dim("Approve the code someone was given", t)}
	case r.add:
		return []string{"Add a person", opens, render.Dim("Let someone in by their id on an app", t)}
	case r.clear:
		return []string{"Clear the codes", opens, render.Dim("Let every code that waits go", t)}
	}
	return []string{"Settings", opens, render.Dim("Who may write, and what strangers get", t)}
}

// Someone as a sentence names them: what they are called with their id, or the id alone
func who(name, user string) string {
	if name == "" || strings.EqualFold(name, user) {
		return user
	}
	return name + " with the id " + user
}

// facts returns the labeled values about a row: a stranger's pairing code expiry, when an approved user was let in, and their other app
// aliases.
func facts(r row) []render.Fact {
	switch {
	case r.pairing != nil:
		left := "Expired"
		if until := time.Until(r.pairing.GetExpires().AsTime()); until > 0 {
			left = "In " + strs.About(until)
		}
		return []render.Fact{{Label: "Code expires", Value: left}, {Label: "Also known as", Value: strs.And(r.pairing.GetAliases())}}
	case r.person != nil:
		let := ""
		if at := r.person.GetAt(); at != nil && !r.blocked && r.person.GetOrigin() == accessv1.Origin_ORIGIN_APPROVED {
			let = render.Relative(at.AsTime())
		}
		return []render.Fact{{Label: "Let in", Value: let}, {Label: "Also known as", Value: strs.And(r.person.GetAliases())}}
	}
	return nil
}

// detail returns the lines under the list about the selected row.
func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.pairing != nil:
		return []string{who(r.pairing.GetName(), r.pairing.GetUser()) + " wrote on " + p.title(r.pairing.GetPlatform()) +
			" and was given a pairing code.", render.Dim("Approve them only when you know who they are.", t)}
	case r.blocked:
		return []string{who(r.person.GetName(), r.person.GetUser()) + " is never answered on " + p.title(r.person.GetPlatform()) + "."}
	case r.person != nil:
		switch r.person.GetOrigin() {
		case accessv1.Origin_ORIGIN_LISTED:
			return []string{r.person.GetUser() + " is listed in the " + p.title(r.person.GetPlatform()) + " settings.",
				render.Dim("Revoking takes the entry out of those settings.", t)}
		case accessv1.Origin_ORIGIN_SHARED:
			return []string{r.person.GetUser() + " is listed for every chat app."}
		}
		return []string{who(r.person.GetName(), r.person.GetUser()) + " can write on " + p.title(r.person.GetPlatform()) + "."}
	case r.code:
		return []string{"A stranger who writes to a chat app gets a pairing code. Type the code they sent you to let them in."}
	case r.add:
		return []string{"Let someone in without a code, by the id the app knows them by."}
	case r.clear:
		return []string{"Every pairing code that waits stops working. A stranger who writes again gets a new one."}
	}
	return []string{"Who may write to every chat app, what strangers get, and how pairing codes are bounded."}
}

// Buttons for the row in hand
func (p *page) hints(i int) []wm.Hint {
	code, add := wm.Hint{Action: "pairing.code"}, wm.Hint{Action: "hub.add", Label: "add"}
	if i < 0 || i >= len(p.rows) {
		return []wm.Hint{code, add}
	}
	switch r := p.rows[i]; {
	case r.pairing != nil:
		return []wm.Hint{{Action: "pairing.approve"}, {Action: "hub.remove", Label: "deny"}, {Action: "pairing.block"}, code, add}
	case r.blocked:
		return []wm.Hint{{Action: "hub.remove", Label: "unblock"}, code, add}
	case r.person != nil && r.person.GetOrigin() == accessv1.Origin_ORIGIN_SHARED:
		return []wm.Hint{{Action: "hub.use", Label: "settings"}, code, add}
	case r.person != nil:
		return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "hub.remove", Label: "revoke"}, {Action: "pairing.block"}, code, add}
	}
	return []wm.Hint{{Action: "hub.use", Label: "open"}, code, add}
}

// Action on the row in hand, nothing when no row is
func (p *page) with(do func(r row) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if i < 0 || i >= len(p.rows) {
			return nil
		}
		return do(p.rows[i])
	}
}

// Opens the settings of the chat apps, where the lists of people and what strangers get are set
func (p *page) settings() tea.Cmd {
	return tea.Batch(p.hub.Leave(), p.kit.Open(configapp.Settings, profile.Join(p.profile, gatewayconfig.Key)))
}

// What enter does on a row
func (p *page) use(r row) tea.Cmd {
	switch {
	case r.pairing != nil:
		return p.kit.PickFrom(p.hub, cmp.Or(r.pairing.GetName(), r.pairing.GetUser()), p.detail(r)[:1], "Open", []tui.Choice{
			{ID: "approve", Title: "Approve", Detail: "Let them in on " + p.title(r.pairing.GetPlatform())},
			{ID: "deny", Title: "Deny", Detail: "Dismiss the request. They can ask again"},
			{ID: "block", Title: "Block", Detail: "Reject the request and block the sender", Group: "Danger"},
		}, "", func(choice tui.Choice) tea.Cmd {
			switch choice.ID {
			case "approve":
				return p.approve(r)
			case "deny":
				return p.remove(r)
			}
			return p.block(r)
		})
	case r.blocked:
		return p.remove(r)
	case r.person != nil && r.person.GetOrigin() == accessv1.Origin_ORIGIN_SHARED:
		return p.settings()
	case r.person != nil:
		return p.kit.PickFrom(p.hub, cmp.Or(r.person.GetName(), r.person.GetUser()), p.detail(r)[:1], "Open", []tui.Choice{
			{ID: "revoke", Title: "Revoke", Detail: "They are a stranger to " + p.title(r.person.GetPlatform()) + " again"},
			{ID: "block", Title: "Block", Detail: "Block the sender regardless of other access rules", Group: "Danger"},
		}, "", func(choice tui.Choice) tea.Cmd {
			if choice.ID == "revoke" {
				return p.remove(r)
			}
			return p.block(r)
		})
	case r.code:
		return p.code()
	case r.add:
		return p.add()
	case r.clear:
		return p.clear()
	}
	return p.settings()
}

// Runs a change of the people. Once it is done the list is read again and says what was done, as a warning when it did not do all that
// was asked. A change that failed says why and leaves the form it came from open
func act[R any](p *page, busy string, call func() (R, error), done func(result R) (said string, warn bool)) tea.Cmd {
	p.hub.Busy(busy)
	return tui.Call(p.hub, call, func(result R) tea.Cmd {
		said, warn := done(result)
		note := p.hub.Done
		if warn {
			note = p.hub.Fail
		}
		return tea.Batch(p.hub.PopTo(p.list), note(said), p.load(nil))
	})
}

// Lets the stranger of the row in
func (p *page) approve(r row) tea.Cmd {
	if r.pairing == nil {
		return nil
	}
	return act(p, "Approving...", func() (*accessv1.PersonResponse, error) {
		return p.service.Approve(p.kit.Env.Ctx, &accessv1.ApproveRequest{Profile: p.profile, Platform: r.pairing.GetPlatform(),
			Id: r.pairing.GetId()})
	}, p.approved)
}

// What is said once someone was let in
func (p *page) approved(response *accessv1.PersonResponse) (string, bool) {
	person := response.GetPerson()
	return fmt.Sprintf("%s may write on %s now.", cmp.Or(person.GetName(), person.GetUser()), p.title(person.GetPlatform())), false
}

// Approves the request a typed code proves
func (p *page) redeem(code string) tea.Cmd {
	return act(p, "Approving...", func() (*accessv1.PersonResponse, error) {
		return p.service.Approve(p.kit.Env.Ctx, &accessv1.ApproveRequest{Profile: p.profile, Code: code})
	}, p.approved)
}

// Asks for a pairing code and approves the request it proves
func (p *page) code() tea.Cmd {
	return p.hub.Push(cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  "Pairing code",
		Intro:  []string{"Type the code a stranger was given by a chat app and sent you."},
		Fields: []cards.Field{{ID: "code", Label: "Code", Required: true}},
		Submit: "Approve",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			return p.redeem(strings.TrimSpace(values["code"]))
		},
	}))
}

// The form that lets someone in by their id on an app
func (p *page) add() tea.Cmd {
	// Apps that could not be read are said as why, not as there being none
	if p.listed == nil && p.err != nil {
		return p.hub.Fail(tui.Reason(p.err))
	}
	var apps []cards.Choice
	first := ""
	for _, app := range p.listed.GetApps() {
		apps = append(apps, cards.Choice{Value: app.GetName(), Label: app.GetTitle(), Meaning: app.GetSummary()})
		if first == "" && app.GetOn() {
			first = app.GetName()
		}
	}
	if len(apps) == 0 {
		return p.hub.Fail("Set up a chat app in Settings, under Chat apps, before adding a person.")
	}
	return p.hub.Push(cards.NewForm(p.kit.Env, cards.FormSpec{
		Title: "Add a person",
		Fields: []cards.Field{
			{ID: "platform", Label: "App", Kind: cards.FieldChoice, Value: cmp.Or(first, apps[0].Value), Choices: apps,
				Help: "The chat app they write on."},
			{ID: "user", Label: "Id", Required: true, Help: "Their user id in the app."},
			{ID: "name", Label: "Name", Help: "What to call them in this list."},
		},
		Submit: "Add",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			request := &accessv1.PersonRequest{Profile: p.profile, Platform: values["platform"], User: strings.TrimSpace(values["user"]),
				Name: strings.TrimSpace(values["name"])}
			return act(p, "Adding...", func() (*accessv1.PersonResponse, error) { return p.service.Add(p.kit.Env.Ctx, request) }, p.approved)
		},
	}))
}

// What ctrl+d does on a row after the question: denies a stranger, revokes someone let in, unblocks someone blocked
func (p *page) remove(r row) tea.Cmd {
	switch {
	case r.pairing != nil:
		name := cmp.Or(r.pairing.GetName(), r.pairing.GetUser())
		p.list.Confirm(cards.Question{Text: "Deny " + name + "? The code stops working, and they may ask again later.", Verb: "Deny",
			Deletes: true}, func() tea.Cmd {
			return act(p, "Denying...", func() (*accessv1.DenyResponse, error) {
				return p.service.Deny(p.kit.Env.Ctx, &accessv1.DenyRequest{Profile: p.profile, Platform: r.pairing.GetPlatform(),
					Id: r.pairing.GetId()})
			}, func(*accessv1.DenyResponse) (string, bool) { return "Denied " + name + ".", false })
		})
	case r.blocked:
		name := cmp.Or(r.person.GetName(), r.person.GetUser())
		p.list.Confirm(cards.Question{Text: "Unblock " + name + "? They are a stranger to " + p.title(r.person.GetPlatform()) + " again.",
			Verb: "Unblock"}, func() tea.Cmd {
			return act(p, "Unblocking...", func() (*accessv1.PersonResponse, error) {
				return p.service.Unblock(p.kit.Env.Ctx, &accessv1.PersonRequest{Profile: p.profile, Platform: r.person.GetPlatform(),
					User: r.person.GetUser()})
			}, func(*accessv1.PersonResponse) (string, bool) { return "Unblocked " + name + ".", false })
		})
	case r.person != nil && r.person.GetOrigin() == accessv1.Origin_ORIGIN_SHARED:
		return p.hub.Fail(r.person.GetUser() + " is listed for every chat app. Take them out of that list in Settings.")
	case r.person != nil:
		name := cmp.Or(r.person.GetName(), r.person.GetUser())
		p.list.Confirm(cards.Question{Text: "Revoke " + name + "? " + p.title(r.person.GetPlatform()) + " stops answering them.", Verb: "Revoke",
			Deletes: true}, func() tea.Cmd {
			return act(p, "Revoking...", func() (*accessv1.RevokeResponse, error) {
				return p.service.Revoke(p.kit.Env.Ctx, &accessv1.PersonRequest{Profile: p.profile, Platform: r.person.GetPlatform(),
					User: r.person.GetUser()})
			}, func(revoked *accessv1.RevokeResponse) (string, bool) {
				if still := revoked.GetStill(); still != "" {
					return name + " is still let in. " + still, true
				}
				return "Revoked " + name + ".", false
			})
		})
	default:
		return nil
	}
	return p.hub.PopTo(p.list)
}

// Shuts the user of the row out for good after the question: a stranger with their request, or someone let in
func (p *page) block(r row) tea.Cmd {
	switch {
	case r.pairing != nil:
		name := cmp.Or(r.pairing.GetName(), r.pairing.GetUser())
		p.list.Confirm(cards.Question{Text: "Block " + name + "? " + p.title(r.pairing.GetPlatform()) + " never answers them again.",
			Verb: "Block", Deletes: true}, func() tea.Cmd {
			return act(p, "Blocking...", func() (*accessv1.DenyResponse, error) {
				return p.service.Deny(p.kit.Env.Ctx, &accessv1.DenyRequest{Profile: p.profile, Platform: r.pairing.GetPlatform(),
					Id: r.pairing.GetId(), Block: true})
			}, func(*accessv1.DenyResponse) (string, bool) { return "Blocked " + name + ".", false })
		})
	case r.person != nil && !r.blocked && r.person.GetPlatform() != "":
		name := cmp.Or(r.person.GetName(), r.person.GetUser())
		p.list.Confirm(cards.Question{Text: "Block " + name + "? " + p.title(r.person.GetPlatform()) + " never answers them again, whatever " +
			"lets them in.", Verb: "Block", Deletes: true}, func() tea.Cmd {
			return act(p, "Blocking...", func() (*accessv1.PersonResponse, error) {
				return p.service.Block(p.kit.Env.Ctx, &accessv1.PersonRequest{Profile: p.profile, Platform: r.person.GetPlatform(),
					User: r.person.GetUser(), Name: r.person.GetName()})
			}, func(*accessv1.PersonResponse) (string, bool) { return "Blocked " + name + ".", false })
		})
	default:
		return nil
	}
	return p.hub.PopTo(p.list)
}

// Lets every pairing code that waits go after the question
func (p *page) clear() tea.Cmd {
	p.list.Confirm(cards.Question{Text: "Clear every pairing code that waits? A stranger who writes again gets a new one.", Verb: "Clear",
		Deletes: true}, func() tea.Cmd {
		return act(p, "Clearing...", func() (*accessv1.ClearResponse, error) {
			return p.service.Clear(p.kit.Env.Ctx, &accessv1.ClearRequest{Profile: p.profile})
		}, func(cleared *accessv1.ClearResponse) (string, bool) {
			return "Cleared " + strs.Count(int(cleared.GetCleared()), "code") + ".", false
		})
	})
	return p.hub.PopTo(p.list)
}
