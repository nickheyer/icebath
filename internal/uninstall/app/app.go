package app

import (
	"cmp"
	"context"
	"errors"
	"os"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	uninstallconfig "github.com/nickheyer/icebath/v2/internal/uninstall/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	uninstallv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/uninstall/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/uninstall/v1/uninstallv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the uninstall screen's id.
const Screen = "uninstall"

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := uninstallv1connect.NewUninstallServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	return []tui.Screen{{
		ID:    Screen,
		Group: tui.GroupApp,
		Order: 90,
		Title: title,
		Short: "Uninstall icebath or delete profile data",
		Slash: []string{"uninstall"},
		Usage: "[program|everything|data] [@profile ...]",
		Area:  uninstallconfig.Key,
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			return (&page{kit: kit, service: service, settings: settings, given: parse(argument)}).open()
		},
	}}
}

const (
	// title is the uninstall's title through every step
	title = "Uninstall"
	// finding is the hub's busy text while a plan is read
	finding = "Finding icebath's files and data..."
	// every is the Every profile choice's ID, which is never a valid profile name
	every = "*"
)

// given has the answers in the /uninstall argument: the mode, the profiles written as @name, and the words that answer nothing.
type given struct {
	mode     uninstall.Mode
	profiles []string
	wrong    []string
}

// parse reads the /uninstall argument: a mode word, which uninstall.ModeOf reads, and profiles written as @name.
func parse(argument string) given {
	var g given
	for _, word := range strings.Fields(argument) {
		if mode, ok := uninstall.ModeOf(word); ok {
			g.mode = mode
			continue
		}
		if name, ok := strings.CutPrefix(word, "@"); ok && name != "" {
			if canon, err := uninstall.NormalizeProfile(name); err == nil && !slices.Contains(g.profiles, canon) {
				g.profiles = append(g.profiles, canon)
			}
			continue
		}
		g.wrong = append(g.wrong, word)
	}
	return g
}

// removesData reports whether the mode deletes profile data, so the profiles to delete are asked.
func removesData(mode uninstall.Mode) bool {
	return mode == uninstall.Everything || mode == uninstall.Wipe
}

// verb returns the word on the button that starts the uninstall in the mode.
func verb(mode uninstall.Mode) string {
	if mode == uninstall.Wipe {
		return "Delete data"
	}
	return "Uninstall"
}

// page is the uninstall in steps on its own hub: what to remove, the profiles to delete when data goes, the review, the computer's name,
// then the run.
type page struct {
	kit      *tui.Kit
	service  uninstallv1connect.UninstallServiceClient
	settings configv1connect.ConfigServiceClient
	given    given
	hub      *cards.Hub
	flow     *tui.Flow
	options  *configapp.Rows
	// while returns the plan reads' context, which ends when the hub leaves the screen
	while func() context.Context
	// opening is the hub's first view while the first plan is read, and err is that read's failure
	opening *cards.List
	err     error
	// place is the computer's name in the steps' lines, and profiles has its profiles with the default first, both from the first plan
	place    string
	profiles []string
	// mode and marks are the answers so far: marks has the marked profiles' names, or every
	mode  uninstall.Mode
	marks []string
	// plan is the last plan read, and scope is that plan's requested scope
	plan  *uninstallv1.PlanResponse
	scope *uninstallv1.Scope
	// asked counts the reads asked, so a read that a later read overtook does nothing
	asked int
}

// reading is a plan as read, and whether the plan's computer differs from this window's computer.
type reading struct {
	plan      *uninstallv1.PlanResponse
	elsewhere bool
}

// self returns this process and its start time, which a server on this computer spares as the window that asked. It reads the process
// table, so it runs off the UI loop.
func self() (int64, int64) {
	pid := os.Getpid()
	start, _ := terminal.StartTime(pid)
	return int64(pid), start
}

// hostname returns this computer's name, and empty text when the name is unknown.
func hostname() string {
	name, err := os.Hostname()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(name)
}

// place returns the words that name the plan's computer in the steps' lines: its name, after "the server" when it is not this window's
// computer.
func place(read reading) string {
	name := read.plan.GetComputer()
	switch {
	case name == "" && read.elsewhere:
		return "the server's computer"
	case name == "":
		return "this computer"
	case read.elsewhere:
		return "the server " + name
	}
	return name
}

// open shows the uninstall actions and settings directly when no mode argument was given, or steps straight into the requested mode.
func (p *page) open() tea.Cmd {
	p.mode, p.marks = p.given.mode, []string{every}
	if p.given.mode == "" && len(p.given.wrong) == 0 && len(p.given.profiles) == 0 {
		return p.openMenu()
	}
	p.opening = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   title,
		Key:     Screen,
		Context: cards.HubContext,
		Columns: []render.Column{{Flex: 1}},
		Rows:    func() [][]string { return nil },
		// The first view is blank while the plan is read, because the spinner is in the hub's foot, and shows the kit's failed text after a
		// failed read
		Empty: func() string {
			if p.err == nil {
				return ""
			}
			return tui.Waiting(true, p.err, "")
		},
		Free: map[string]bool{"hub.refresh": true},
		Hints: func(*cards.List, int) []wm.Hint {
			if p.err == nil {
				return nil
			}
			return []wm.Hint{{Action: "hub.refresh"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				if p.err == nil {
					return nil
				}
				p.err = nil
				p.opening.Refresh()
				return p.first()
			},
		},
	})
	hub, cmd := p.kit.Show(Screen, p.opening)
	p.hub, p.flow, p.while = hub, p.kit.FlowIn(hub, title), p.kit.While(hub)
	return tea.Batch(cmd, p.first())
}

type menuRow struct {
	mode    uninstall.Mode
	setting *configv1.Setting
}

// openMenu mounts the interactive Uninstall actions alongside the uninstall settings in /settings and /uninstall.
func (p *page) openMenu() tea.Cmd {
	t := p.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	var rows []menuRow
	var list *cards.List
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.Warn,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: configapp.Columns,
		Rows: func() [][]string {
			rows = nil
			cells := make([][]string, 0, len(uninstall.Modes)+1)
			for _, mode := range uninstall.Modes {
				rows = append(rows, menuRow{mode: mode})
				cells = append(cells, []string{mode.Title(), opens, mode.About()})
			}
			everyday, rare := p.options.Section(uninstallconfig.Key)
			for _, setting := range append(everyday, rare...) {
				rows = append(rows, menuRow{setting: setting})
				cells = append(cells, p.options.Cells(setting))
			}
			return cells
		},
		Group: func(i int) string {
			if rows[i].setting != nil {
				return "Options"
			}
			return "Uninstall"
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(rows) {
				return nil
			}
			if rows[i].setting != nil {
				return p.options.Detail(rows[i].setting)
			}
			return nil
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(rows) || rows[i].setting == nil {
				return nil
			}
			return p.options.Facts(rows[i].setting)
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(rows) {
				return nil
			}
			if rows[i].setting != nil {
				return p.options.Hints(rows[i].setting)
			}
			return []wm.Hint{{Action: "hub.use", Label: verb(rows[i].mode)}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(rows) {
					return nil
				}
				if rows[i].setting != nil {
					return p.options.Change(rows[i].setting)
				}
				p.mode = rows[i].mode
				scope := &uninstallv1.Scope{Mode: string(p.mode), EveryProfile: removesData(p.mode)}
				return p.read(scope, func(read reading) tea.Cmd {
					p.place, p.profiles = place(read), read.plan.GetProfiles()
					return p.chose()
				})
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i >= 0 && i < len(rows) && rows[i].setting != nil {
					return p.options.Reset(l, rows[i].setting)
				}
				return nil
			},
		},
	})
	list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, list)
	p.hub, p.flow, p.while = hub, p.kit.FlowIn(hub, title), p.kit.While(hub)
	p.options = configapp.NewRows(p.kit, p.hub, p.settings, "")
	p.options.Watch(list)
	return tea.Batch(cmd, p.options.Load(nil))
}

// first reads the first plan: for the argument's mode with every profile's data, or for only the program without a mode. A scope with
// every profile is never refused for its profiles, so an argument's unknown profile is refused by the steps instead.
func (p *page) first() tea.Cmd {
	mode := cmp.Or(p.given.mode, uninstall.Keep)
	return p.read(&uninstallv1.Scope{Mode: string(mode), EveryProfile: removesData(mode)}, p.opened)
}

// read reads the plan for the scope off the UI loop, with the spinner in the hub's foot, then passes it to then on the UI loop while the
// step that asked for it is still the visible step. A failed read raises its reason as one toast, and the first plan's failed read also
// leaves the first view's failed text. A read that a later read overtook, or that the hub's closing cut short, does nothing.
func (p *page) read(scope *uninstallv1.Scope, then func(read reading) tea.Cmd) tea.Cmd {
	p.asked++
	at, from, ctx := p.asked, p.flow.Step(), p.while()
	scope = proto.Clone(scope).(*uninstallv1.Scope)
	p.hub.Busy(finding)
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		pid, start := self()
		plan, err := p.service.Plan(ctx, &uninstallv1.PlanRequest{Scope: scope, Pid: pid, Start: start})
		elsewhere := err == nil && !plan.GetHere() && (plan.GetComputer() == "" || plan.GetComputer() != hostname())
		return func() tea.Cmd {
			if at != p.asked || ctx.Err() != nil {
				return nil
			}
			p.hub.Quiet()
			if p.flow.Step() != from {
				return nil
			}
			if err != nil {
				if from == nil && p.opening != nil {
					p.err = err
					p.opening.Refresh()
				}
				return p.hub.Fail(lang.Reason(err))
			}
			p.plan, p.scope = plan, scope
			return then(reading{plan: plan, elsewhere: elsewhere})
		}
	})
}

// opened takes the first plan: it shows the first step, then the steps that the argument answers, and raises one toast for the
// argument's words that answer nothing and its profiles that do not exist.
func (p *page) opened(read reading) tea.Cmd {
	p.place, p.profiles = place(read), read.plan.GetProfiles()
	var refused, unknown, known []string
	if len(p.given.wrong) > 0 {
		refused = append(refused, p.given.wrong[0]+" is not a valid option. Use program, everything, data or @profile.")
	}
	for _, name := range p.given.profiles {
		if slices.Contains(p.profiles, name) {
			known = append(known, name)
		} else {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		refused = append(refused, "There is no profile named "+strs.Or(unknown)+".")
	}
	if len(known) > 0 {
		p.marks = known
	}
	// The toast comes first, because raising it ends the work in flight, and the steps below may start a read
	var cmds []tea.Cmd
	if len(refused) > 0 {
		cmds = append(cmds, p.hub.Fail(strings.Join(refused, " ")))
	}
	cmds = append(cmds, p.chooseMode())
	switch {
	case p.given.mode == "":
	case removesData(p.given.mode) && len(known) > 0:
		cmds = append(cmds, p.chooseProfiles(), p.marked(p.marks))
	default:
		cmds = append(cmds, p.chose())
	}
	return tea.Batch(cmds...)
}

// chooseMode asks what to remove, the first step.
func (p *page) chooseMode() tea.Cmd {
	choices := make([]tui.Choice, len(uninstall.Modes))
	for i, mode := range uninstall.Modes {
		choices[i] = tui.Choice{ID: string(mode), Title: mode.Title(), Detail: strs.Full(mode.About())}
	}
	return p.flow.Pick("Choose what to remove from "+p.place+".", choices, string(p.given.mode), func(choice tui.Choice) tea.Cmd {
		p.mode, _ = uninstall.ModeOf(choice.ID)
		return p.chose()
	})
}

// chose continues after the mode: the profiles to delete for a mode that deletes data, otherwise the review.
func (p *page) chose() tea.Cmd {
	if removesData(p.mode) {
		return p.chooseProfiles()
	}
	return p.review(&uninstallv1.Scope{Mode: string(p.mode)})
}

// chooseProfiles asks which profiles' data to delete: every profile, which also deletes what they share, or each profile by name.
func (p *page) chooseProfiles() tea.Cmd {
	choices := []tui.Choice{{ID: every, Title: "Every profile", Detail: "Deletes all profiles and the settings they share.", Every: true}}
	for _, name := range p.profiles {
		detail := "Deletes " + name + "'s folder and all its data."
		if name == uninstall.DefaultProfile {
			detail = "Deletes " + name + "'s data and leaves it empty."
		}
		choices = append(choices, tui.Choice{ID: name, Title: name, Detail: detail})
	}
	return p.flow.Mark("Mark the profiles to delete.", choices, p.marks, "", p.marked)
}

// marked takes the marked profiles: it refuses to continue without one, and otherwise reviews the plan for the mode and those profiles.
func (p *page) marked(marked []string) tea.Cmd {
	if len(marked) == 0 {
		return p.hub.Fail("The uninstall did not continue because no profile is marked. Mark at least one profile.")
	}
	p.marks = marked
	scope := &uninstallv1.Scope{Mode: string(p.mode)}
	if slices.Contains(marked, every) {
		scope.EveryProfile = true
	} else {
		scope.Profiles = slices.Clone(marked)
	}
	return p.review(scope)
}

// review shows the plan for the scope as the review step, and reads the plan again first when the plan last read was for another scope.
func (p *page) review(scope *uninstallv1.Scope) tea.Cmd {
	if p.plan != nil && proto.Equal(scope, p.scope) {
		return p.flow.Show(p.reviewed(scope, p.plan))
	}
	return p.read(scope, func(read reading) tea.Cmd { return p.flow.Show(p.reviewed(scope, read.plan)) })
}

// reviewed returns the review step's list: the plan's items in three groups, each with its title and its state, and its location and the
// reason it stays in the detail pane. Its first button continues to the computer's name, and its refresh button reads the plan again,
// which the server keeps as the reviewed plan that the run must match.
func (p *page) reviewed(scope *uninstallv1.Scope, plan *uninstallv1.PlanResponse) *cards.List {
	r := &review{scope: proto.Clone(scope).(*uninstallv1.Scope), plan: plan}
	mode, _ := uninstall.ModeOf(scope.GetMode())
	buttons := []wm.Hint{{Action: "hub.use", Label: verb(mode)}, {Action: "hub.refresh"}}
	intro := []string{"Review the changes to " + p.place + "."}
	r.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   title,
		Key:     Screen + ":review",
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{Flex: 1}, {}},
		Rows:    func() [][]string { return r.rows(p.kit.Env.Theme) },
		Group:   func(i int) string { return r.groups[i] },
		Detail:  func(i int) []string { return r.detail(i) },
		Intro:   func() []string { return intro },
		Empty:   func() string { return "No icebath files or data yet." },
		Free:    map[string]bool{"hub.use": true, "hub.refresh": true},
		Hints:   func(*cards.List, int) []wm.Hint { return buttons },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(*cards.List, int) tea.Cmd { return p.confirm(r) },
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				return p.read(r.scope, func(read reading) tea.Cmd {
					r.plan, r.look = read.plan, nil
					r.list.Refresh()
					return nil
				})
			},
		},
	})
	r.list.ToggleDetail()
	return r.list
}

// review is the review step: the plan for its scope, and the rows made from it.
type review struct {
	scope *uninstallv1.Scope
	plan  *uninstallv1.PlanResponse
	list  *cards.List
	// items, groups and cells have each row's item, heading and cells, made for the style in look and made again for another style or plan
	items  []*uninstallv1.Item
	groups []string
	cells  [][]string
	look   *theme.ID
}

// rows returns the review's cells: what stops, then what is removed, then what is kept, each row the item's title and its state.
func (r *review) rows(t theme.Theme) [][]string {
	if id := t.ID(); r.look == nil || *r.look != id {
		r.look = &id
		r.items, r.groups, r.cells = nil, nil, nil
		for _, part := range []struct {
			state string
			paint func(string, theme.Theme) string
			takes func(*uninstallv1.Item) bool
		}{
			{"Stopped", render.Warm, func(it *uninstallv1.Item) bool { return it.GetGoes() && it.GetRuns() }},
			{"Removed", render.Bad, func(it *uninstallv1.Item) bool { return it.GetGoes() && !it.GetRuns() }},
			{"Kept", render.Dim, func(it *uninstallv1.Item) bool { return !it.GetGoes() }},
		} {
			for _, it := range r.plan.GetItems() {
				if part.takes(it) {
					r.items, r.groups = append(r.items, it), append(r.groups, part.state)
					r.cells = append(r.cells, []string{it.GetTitle(), part.paint(part.state, t)})
				}
			}
		}
	}
	return r.cells
}

// detail returns a row's lines in the detail pane: the item's full location, then the reason a kept item stays.
func (r *review) detail(i int) []string {
	it := r.items[i]
	var lines []string
	if where := it.GetWhere(); where != "" {
		lines = append(lines, where)
	}
	if kept := strings.TrimSpace(it.GetKept()); !it.GetGoes() && kept != "" {
		lines = append(lines, strs.Full(kept))
	}
	return lines
}

// confirm asks for the computer's name before the run, and the field refuses any other name. It first refuses a plan that removes
// nothing. A name typed for one scope does not come back for another scope.
func (p *page) confirm(r *review) tea.Cmd {
	if !slices.ContainsFunc(r.plan.GetItems(), (*uninstallv1.Item).GetGoes) {
		return p.hub.Fail("The uninstall did not start because nothing would be removed. Choose more to remove.")
	}
	mode, _ := uninstall.ModeOf(r.scope.GetMode())
	word := r.plan.GetConfirm()
	field := cards.Field{ID: "name " + scopeKey(r.scope), Label: "Computer name", Required: true, Help: "Type " + word + " to uninstall icebath.",
		Check: func(typed string) string {
			if !strings.EqualFold(strings.TrimSpace(typed), word) {
				return "That is not " + word + "."
			}
			return ""
		}}
	if r.plan.GetComputer() == "" {
		field.Label = "Confirmation word"
	}
	switch mode {
	case uninstall.Everything:
		field.Help = "Type " + word + " to uninstall and delete data permanently."
	case uninstall.Wipe:
		field.Help = "Type " + word + " to delete this data permanently."
	}
	return p.flow.Ask("", []cards.Field{field}, verb(mode), func(values map[string]string) tea.Cmd {
		return p.run(r.scope, strings.TrimSpace(values[field.ID]))
	})
}

// scopeKey returns text that differs for each scope: the mode, then every or the profiles.
func scopeKey(scope *uninstallv1.Scope) string {
	if scope.GetEveryProfile() {
		return scope.GetMode() + " " + every
	}
	return scope.GetMode() + " " + strings.Join(scope.GetProfiles(), " ")
}

// run runs the uninstall on the job page: each step that the server reports, each item's outcome and the server's notes, then the end. The
// uninstall runs to its end on the server when the page closes.
func (p *page) run(scope *uninstallv1.Scope, typed string) tea.Cmd {
	scope = proto.Clone(scope).(*uninstallv1.Scope)
	quit := func() tea.Cmd { return p.kit.WM.Run(keys.QuitID) }
	return p.flow.Job(title, func(out tui.Output) tui.Outcome {
		pid, start := self()
		stream, err := p.service.Run(p.kit.Env.Ctx, &uninstallv1.RunRequest{Scope: scope, Confirm: typed, Pid: pid, Start: start})
		if err != nil {
			return tui.Outcome{Err: err}
		}
		defer stream.Close()
		var account *uninstallv1.Account
		outcome := tui.Stream(stream.Receive, func(event *uninstallv1.Event, outcome *tui.Outcome) {
			switch kind := event.GetKind().(type) {
			case *uninstallv1.Event_Step:
				out.Line(kind.Step, tui.ToneStep)
			case *uninstallv1.Event_Done:
				said(out, kind.Done)
			case *uninstallv1.Event_Account:
				account = kind.Account
				ended(out, account, outcome, quit)
			}
		})
		if outcome.Err == nil && account == nil {
			outcome.Err = errors.New("The server stopped answering before the uninstall finished.")
		}
		return outcome
	}, nil)
}

// said writes one item's outcome on the job page as one sentence, with the item's title and its location, and the server's reason on the
// line under it when the server gave a reason.
func said(out tui.Output, done *uninstallv1.Done) {
	what := "“" + done.GetTitle() + "”"
	if where := strings.TrimSpace(done.GetWhere()); where != "" {
		what += " (" + where + ")"
	}
	switch uninstall.Outcome(done.GetOutcome()) {
	case uninstall.Stopped:
		out.Line("Stopped "+what+".", tui.ToneGood)
	case uninstall.Removed:
		out.Line("Removed "+what+".", tui.ToneGood)
	case uninstall.Later:
		out.Line("A helper removes "+what+" after icebath closes.", tui.ToneNote)
	case uninstall.Kept:
		out.Line("Did not remove "+what+".", tui.ToneDim)
	default:
		out.Line("Could not remove "+what+".", tui.ToneBad)
	}
	if why := strings.TrimSpace(done.GetWhy()); why != "" {
		out.Line(strs.Full(why), tui.ToneDim)
	}
}

// ended writes the server's notes on the job page and fills in the job's end: the toast's sentences, the log for items removed after
// icebath closes, and Quit, which quits icebath through quit, once the program or every profile's data was removed. The button says Quit
// rather than Close, because the dialog's own way out says Close.
func ended(out tui.Output, account *uninstallv1.Account, outcome *tui.Outcome, quit func() tea.Cmd) {
	for _, note := range account.GetNotes() {
		out.Line(note, tui.ToneNote)
	}
	counts := map[uninstall.Outcome]int{}
	for _, done := range account.GetDone() {
		counts[uninstall.Outcome(done.GetOutcome())]++
	}
	scope := account.GetScope()
	var note []string
	if failed := counts[uninstall.Failed]; failed > 0 {
		outcome.Problems = true
		note = append(note, strs.Count(failed, "item")+" could not be removed.")
	} else {
		note = append(note, finished(scope))
	}
	if log := account.GetLater(); log != "" {
		if n := counts[uninstall.Later]; n > 0 {
			note = append(note, "A helper removes "+strs.Count(n, "item")+" after icebath closes and logs to "+log+".")
		} else {
			note = append(note, "A helper finishes after icebath closes and logs to "+log+".")
		}
		outcome.Made, outcome.MadeWhat = log, "log"
	}
	if account.GetEnds() {
		note = append(note, "The server is shutting down.")
	}
	outcome.Note = strings.Join(note, " ")
	if mode, _ := uninstall.ModeOf(scope.GetMode()); mode == uninstall.Wipe && !scope.GetEveryProfile() {
		return
	}
	outcome.Info = !outcome.Problems
	outcome.Next = &tui.Next{Label: "quit", Run: quit}
}

// finished returns the sentence that ends an uninstall that removed everything it planned to remove.
func finished(scope *uninstallv1.Scope) string {
	data := "every profile's data"
	if !scope.GetEveryProfile() {
		data = "the data for " + strs.And(scope.GetProfiles())
	}
	switch mode, _ := uninstall.ModeOf(scope.GetMode()); mode {
	case uninstall.Everything:
		return "icebath and " + data + " were removed."
	case uninstall.Wipe:
		return strs.Capital(data) + " was deleted."
	}
	return "icebath was uninstalled."
}
