// Package app implements the People screen for viewing pending pairing requests,
// allowed users, and blocked users across chat apps.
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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the ID for the People screen.
const Screen = "pairing"

const peopleContext = "pairing"

var peopleKeys = []keys.Action{
	{ID: "pairing.approve", Context: peopleContext, Label: "approve", Doc: "Approve the selected access request", Default: []string{"a"}},
	{ID: "pairing.block", Context: peopleContext, Label: "block", Doc: "Block the selected user", Default: []string{"b"}},
	{ID: "pairing.code", Context: peopleContext, Label: "code", Doc: "Enter a pairing code provided by a user", Default: []string{"c"}},
}

// argAdd opens the add-user form; any other argument is treated as a pairing code to approve.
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

// page manages the People screen for one profile.
type page struct {
	kit     *tui.Kit
	service accessv1connect.AccessServiceClient
	// profile is the target profile, or the active profile when empty.
	profile string
	hub     *cards.Hub
	list    *cards.List
	listed  *accessv1.ListResponse
	loaded  bool
	err     error
	// found tracks distinct list revisions; asked and taken order concurrent list loads.
	found        uint64
	asked, taken uint64
	// reading is the ID of the active busy notification.
	reading int
	// Cached rows and extra search terms from the last table build.
	rows  []row
	words []string
	// Cached rendered cells and the state key used to build them.
	drawn struct {
		ok    bool
		found uint64
		look  theme.ID
		clock string
		cells [][]string
	}
	// Cached relative timestamps and the revision and time used to build them.
	ticked struct {
		at    time.Time
		found uint64
		said  string
	}
	// titles maps each chat app name to its display title from the last list response.
	titles map[string]string
	titled *accessv1.ListResponse
}

// row represents a list item: a pending pairing request, an allowed or blocked user, or an action row.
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
		// Access summaries appear under the settings row so existing rows do not shift after loading.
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
				// The bottom spinner indicates the initial load.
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
				p.reading = p.hub.Busy("Loading users...")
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
	p.reading = p.hub.Busy("Loading users...")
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

// access returns per-app access summaries for enabled chat apps.
func (p *page) access() []render.Fact {
	var facts []render.Fact
	for _, app := range p.listed.GetApps() {
		if app.GetOn() {
			facts = append(facts, render.Fact{Label: app.GetTitle(), Value: app.GetSummary()})
		}
	}
	return facts
}

// load refreshes the access list, clears the busy indicator, and runs then.
// Stale responses are discarded and unchanged results skip re-rendering.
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

// take stores the latest list response and reports whether the state changed.
func (p *page) take(listed *accessv1.ListResponse, err error) bool {
	same := p.loaded && (err == nil) == (p.err == nil)
	switch {
	case !same:
	case err != nil:
		same = lang.Reason(err) == lang.Reason(p.err)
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

// table returns cached row cells unless the list revision, theme, or relative timestamps changed.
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

// clock formats relative timestamps for rows, throttled to at most twice per second.
func (p *page) clock() string {
	c := &p.ticked
	if c.found == p.found && time.Since(c.at) < time.Second/2 {
		return c.said
	}
	var said strings.Builder
	for _, pairing := range p.listed.GetPending() {
		said.WriteString(strs.Relative(pairing.GetAsked().AsTime()))
		said.WriteByte(0)
		if until := time.Until(pairing.GetExpires().AsTime()); until > 0 {
			said.WriteString(strs.About(until))
		}
		said.WriteByte(0)
	}
	for _, person := range p.listed.GetApproved() {
		if at := person.GetAt(); at != nil {
			said.WriteString(strs.Relative(at.AsTime()))
		}
		said.WriteByte(0)
	}
	c.at, c.found, c.said = time.Now(), p.found, said.String()
	return c.said
}

// order builds the sorted list of rows: pending requests, allowed users, blocked users, and action rows.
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

// heading returns the group heading for a row.
func heading(r row) string {
	switch {
	case r.pairing != nil:
		return "Pending approval"
	case r.blocked:
		return "Blocked"
	case r.person != nil:
		return "Allowed"
	}
	return "More"
}

// title returns the display title for a chat app.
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
	return cmp.Or(strs.Capital(name), "All chat apps")
}

// cells returns the display columns for a row.
func (p *page) cells(r row) []string {
	t := p.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch {
	case r.pairing != nil:
		return []string{cmp.Or(r.pairing.GetName(), r.pairing.GetUser()), render.Dim(p.title(r.pairing.GetPlatform()), t),
			render.Warm("Requested "+strs.Relative(r.pairing.GetAsked().AsTime()), t)}
	case r.blocked:
		return []string{cmp.Or(r.person.GetName(), r.person.GetUser()), render.Dim(p.title(r.person.GetPlatform()), t), render.Dim("Blocked", t)}
	case r.person != nil:
		how := render.Good("Approved", t)
		if r.person.GetOrigin() != accessv1.Origin_ORIGIN_APPROVED {
			how = render.Cool("In settings", t)
		}
		return []string{cmp.Or(r.person.GetName(), r.person.GetUser()), render.Dim(p.title(r.person.GetPlatform()), t), how}
	case r.code:
		return []string{"Enter a code", opens, render.Dim("Approve a pairing code", t)}
	case r.add:
		return []string{"Add user", opens, render.Dim("Allow a user by ID on a chat app", t)}
	case r.clear:
		return []string{"Clear pending codes", opens, render.Dim("Expire all pending pairing codes", t)}
	}
	return []string{"Settings", opens, render.Dim("Access rules and unknown-user handling", t)}
}

// who formats a user label with their ID when the display name differs.
func who(name, user string) string {
	if name == "" || strings.EqualFold(name, user) {
		return user
	}
	return name + " (ID: " + user + ")"
}

// facts returns metadata fields for a user or pairing row.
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
			let = strs.Relative(at.AsTime())
		}
		return []render.Fact{{Label: "Approved", Value: let}, {Label: "Also known as", Value: strs.And(r.person.GetAliases())}}
	}
	return nil
}

// detail returns the description lines displayed below the list for the selected row.
func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.pairing != nil:
		return []string{who(r.pairing.GetName(), r.pairing.GetUser()) + " messaged on " + p.title(r.pairing.GetPlatform()) +
			" and received a pairing code.", render.Dim("Only approve users you recognize.", t)}
	case r.blocked:
		return []string{who(r.person.GetName(), r.person.GetUser()) + " is blocked on " + p.title(r.person.GetPlatform()) + "."}
	case r.person != nil:
		switch r.person.GetOrigin() {
		case accessv1.Origin_ORIGIN_LISTED:
			return []string{r.person.GetUser() + " is listed in " + p.title(r.person.GetPlatform()) + " settings.",
				render.Dim("Revoking removes the entry from those settings.", t)}
		case accessv1.Origin_ORIGIN_SHARED:
			return []string{r.person.GetUser() + " is allowed on all chat apps."}
		}
		return []string{who(r.person.GetName(), r.person.GetUser()) + " can message the agent on " + p.title(r.person.GetPlatform()) + "."}
	case r.code:
		return []string{"Unknown users receive a pairing code when they message a chat app. Enter their code to approve access."}
	case r.add:
		return []string{"Allow a user without a pairing code using their chat app user ID."}
	case r.clear:
		return []string{"Expire all pending pairing codes. Unknown users will receive a new code if they message again."}
	}
	return []string{"Configure who can message each chat app, unknown-user behavior, and pairing limits."}
}

// hints returns the footer action hints for the selected row.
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

// with wraps a row action handler to ignore invalid row indices.
func (p *page) with(do func(r row) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if i < 0 || i >= len(p.rows) {
			return nil
		}
		return do(p.rows[i])
	}
}

// settings opens the chat app settings screen.
func (p *page) settings() tea.Cmd {
	return tea.Batch(p.hub.Leave(), p.kit.Open(configapp.Settings, profile.Join(p.profile, gatewayconfig.Key)))
}

// use handles activating a row.
func (p *page) use(r row) tea.Cmd {
	switch {
	case r.pairing != nil:
		return p.kit.PickFrom(p.hub, cmp.Or(r.pairing.GetName(), r.pairing.GetUser()), p.detail(r)[:1], "Open", []tui.Choice{
			{ID: "approve", Title: "Approve", Detail: "Allow access on " + p.title(r.pairing.GetPlatform())},
			{ID: "deny", Title: "Deny", Detail: "Dismiss the request; they can request a new code later"},
			{ID: "block", Title: "Block", Detail: "Reject the request and block the user", Group: "Danger"},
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
			{ID: "revoke", Title: "Revoke", Detail: "Remove access on " + p.title(r.person.GetPlatform())},
			{ID: "block", Title: "Block", Detail: "Block the user regardless of other access rules", Group: "Danger"},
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

// act runs an access mutation, shows a completion or warning toast, and reloads the list.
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

// approve approves the pairing request in r.
func (p *page) approve(r row) tea.Cmd {
	if r.pairing == nil {
		return nil
	}
	return act(p, "Approving...", func() (*accessv1.PersonResponse, error) {
		return p.service.Approve(p.kit.Env.Ctx, &accessv1.ApproveRequest{Profile: p.profile, Platform: r.pairing.GetPlatform(),
			Id: r.pairing.GetId()})
	}, p.approved)
}

func (p *page) approved(response *accessv1.PersonResponse) (string, bool) {
	person := response.GetPerson()
	return fmt.Sprintf("%s can now message on %s.", cmp.Or(person.GetName(), person.GetUser()), p.title(person.GetPlatform())), false
}

// redeem approves a request using a pairing code.
func (p *page) redeem(code string) tea.Cmd {
	return act(p, "Approving...", func() (*accessv1.PersonResponse, error) {
		return p.service.Approve(p.kit.Env.Ctx, &accessv1.ApproveRequest{Profile: p.profile, Code: code})
	}, p.approved)
}

// code prompts for a pairing code and approves the matching request.
func (p *page) code() tea.Cmd {
	return p.hub.Push(cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  "Pairing code",
		Intro:  []string{"Enter the pairing code received by the user."},
		Fields: []cards.Field{{ID: "code", Label: "Code", Required: true}},
		Submit: "Approve",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			return p.redeem(strings.TrimSpace(values["code"]))
		},
	}))
}

// add opens a form to grant access to a user by ID on a chat app.
func (p *page) add() tea.Cmd {
	// If the initial load failed, report the error instead of claiming no apps exist.
	if p.listed == nil && p.err != nil {
		return p.hub.Fail(lang.Reason(p.err))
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
		return p.hub.Fail("Configure a chat app in Settings under Chat apps before adding a user.")
	}
	return p.hub.Push(cards.NewForm(p.kit.Env, cards.FormSpec{
		Title: "Add user",
		Fields: []cards.Field{
			{ID: "platform", Label: "App", Kind: cards.FieldChoice, Value: cmp.Or(first, apps[0].Value), Choices: apps,
				Help: "Chat app they use."},
			{ID: "user", Label: "ID", Required: true, Help: "User ID in that chat app."},
			{ID: "name", Label: "Name", Help: "Optional display name in this list."},
		},
		Submit: "Add",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			request := &accessv1.PersonRequest{Profile: p.profile, Platform: values["platform"], User: strings.TrimSpace(values["user"]),
				Name: strings.TrimSpace(values["name"])}
			return act(p, "Adding...", func() (*accessv1.PersonResponse, error) { return p.service.Add(p.kit.Env.Ctx, request) }, p.approved)
		},
	}))
}

// remove denies a pairing request, revokes an allowed user, or unblocks a blocked user after confirmation.
func (p *page) remove(r row) tea.Cmd {
	switch {
	case r.pairing != nil:
		name := cmp.Or(r.pairing.GetName(), r.pairing.GetUser())
		p.list.Confirm(cards.Question{Text: "Deny " + name + "? Their pairing code will stop working, though they can request a new one.", Verb: "Deny",
			Deletes: true}, func() tea.Cmd {
			return act(p, "Denying...", func() (*accessv1.DenyResponse, error) {
				return p.service.Deny(p.kit.Env.Ctx, &accessv1.DenyRequest{Profile: p.profile, Platform: r.pairing.GetPlatform(),
					Id: r.pairing.GetId()})
			}, func(*accessv1.DenyResponse) (string, bool) { return "Denied " + name + ".", false })
		})
	case r.blocked:
		name := cmp.Or(r.person.GetName(), r.person.GetUser())
		p.list.Confirm(cards.Question{Text: "Unblock " + name + "? They will be treated as an unknown user on " + p.title(r.person.GetPlatform()) + " again.",
			Verb: "Unblock"}, func() tea.Cmd {
			return act(p, "Unblocking...", func() (*accessv1.PersonResponse, error) {
				return p.service.Unblock(p.kit.Env.Ctx, &accessv1.PersonRequest{Profile: p.profile, Platform: r.person.GetPlatform(),
					User: r.person.GetUser()})
			}, func(*accessv1.PersonResponse) (string, bool) { return "Unblocked " + name + ".", false })
		})
	case r.person != nil && r.person.GetOrigin() == accessv1.Origin_ORIGIN_SHARED:
		return p.hub.Fail(r.person.GetUser() + " is allowed on all chat apps. Remove them from the shared allowlist in Settings.")
	case r.person != nil:
		name := cmp.Or(r.person.GetName(), r.person.GetUser())
		p.list.Confirm(cards.Question{Text: "Revoke " + name + "? They will no longer receive replies on " + p.title(r.person.GetPlatform()) + ".", Verb: "Revoke",
			Deletes: true}, func() tea.Cmd {
			return act(p, "Revoking...", func() (*accessv1.RevokeResponse, error) {
				return p.service.Revoke(p.kit.Env.Ctx, &accessv1.PersonRequest{Profile: p.profile, Platform: r.person.GetPlatform(),
					User: r.person.GetUser()})
			}, func(revoked *accessv1.RevokeResponse) (string, bool) {
				if still := revoked.GetStill(); still != "" {
					return name + " still has access. " + still, true
				}
				return "Revoked " + name + ".", false
			})
		})
	default:
		return nil
	}
	return p.hub.PopTo(p.list)
}

// block permanently blocks the user in r after confirmation.
func (p *page) block(r row) tea.Cmd {
	switch {
	case r.pairing != nil:
		name := cmp.Or(r.pairing.GetName(), r.pairing.GetUser())
		p.list.Confirm(cards.Question{Text: "Block " + name + "? They will be permanently blocked on " + p.title(r.pairing.GetPlatform()) + ".",
			Verb: "Block", Deletes: true}, func() tea.Cmd {
			return act(p, "Blocking...", func() (*accessv1.DenyResponse, error) {
				return p.service.Deny(p.kit.Env.Ctx, &accessv1.DenyRequest{Profile: p.profile, Platform: r.pairing.GetPlatform(),
					Id: r.pairing.GetId(), Block: true})
			}, func(*accessv1.DenyResponse) (string, bool) { return "Blocked " + name + ".", false })
		})
	case r.person != nil && !r.blocked && r.person.GetPlatform() != "":
		name := cmp.Or(r.person.GetName(), r.person.GetUser())
		p.list.Confirm(cards.Question{Text: "Block " + name + "? They will be blocked on " + p.title(r.person.GetPlatform()) +
			" regardless of other access rules.", Verb: "Block", Deletes: true}, func() tea.Cmd {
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

// clear expires all pending pairing codes after confirmation.
func (p *page) clear() tea.Cmd {
	p.list.Confirm(cards.Question{Text: "Expire all pending pairing codes? Unknown users will receive a new code if they message again.", Verb: "Clear",
		Deletes: true}, func() tea.Cmd {
		return act(p, "Clearing...", func() (*accessv1.ClearResponse, error) {
			return p.service.Clear(p.kit.Env.Ctx, &accessv1.ClearRequest{Profile: p.profile})
		}, func(cleared *accessv1.ClearResponse) (string, bool) {
			return "Cleared " + strs.Count(int(cleared.GetCleared()), "code") + ".", false
		})
	})
	return p.hub.PopTo(p.list)
}
