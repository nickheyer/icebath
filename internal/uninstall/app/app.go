package app

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	uninstallv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/uninstall/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/uninstall/v1/uninstallv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the uninstall
const Screen = "uninstall"

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := uninstallv1connect.NewUninstallServiceClient(conn)
	return []tui.Screen{{
		ID:    Screen,
		Group: tui.GroupMore,
		Order: 90,
		Title: "Uninstall",
		Short: "Remove icebath from this computer, or only its data",
		Slash: []string{"uninstall"},
		Usage: "[program|everything|data]",
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			mode, ok := uninstall.ModeOf(argument)
			if !ok {
				mode = uninstall.Keep
			}
			scope := &uninstallv1.Scope{Mode: string(mode), EveryProfile: mode != uninstall.Keep}
			return (&page{kit: kit, service: service, scope: scope}).open()
		},
	}}
}

// What a row of the page is
type kind int

const (
	// The way to uninstall, which enter changes
	way kind = iota
	// Every profile's data, or one profile's, which enter marks
	every
	named
	// Something the uninstall stops, removes or leaves
	thing
)

type row struct {
	kind  kind
	group string
	// Profile of a row of one profile
	name string
	item *uninstallv1.Item
}

// The page of the uninstall: the way, the profiles whose data goes, and what the uninstall stops, removes and leaves, read again as the
// way or the profiles change
type page struct {
	kit     *tui.Kit
	service uninstallv1connect.UninstallServiceClient
	scope   *uninstallv1.Scope
	hub     *cards.Hub
	list    *cards.List
	plan    *uninstallv1.PlanResponse
	rows    []row
	cells   [][]string
	loaded  bool
	err     error
	// Count of the reads asked, and the newest one shown, so a read that answers after a later one is dropped
	asked, heard int
	// The uninstall ran, after which the page reads nothing again
	ran bool
}

// This process and its start time, which a server on this computer spares as the window that asked
func self() (int64, int64) {
	pid := os.Getpid()
	start, _ := terminal.StartTime(pid)
	return int64(pid), start
}

func (p *page) open() tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Uninstall",
		Glyph:   t.Glyphs.Kill,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{}, {}, {}},
		Rows:    func() [][]string { return p.cells },
		Group: func(i int) string {
			if i < 0 || i >= len(p.rows) {
				return ""
			}
			return p.rows[i].group
		},
		Detail: p.detail,
		Intro:  p.intro,
		Empty: func() string {
			if !p.loaded {
				return ""
			}
			return tui.Waiting(p.loaded, p.err, "Nothing of icebath is on this computer.")
		},
		Free: map[string]bool{"hub.remove": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			var out []wm.Hint
			if i >= 0 && i < len(p.rows) {
				switch p.rows[i].kind {
				case way:
					out = append(out, wm.Hint{Action: "hub.use", Label: "choose"})
				case every, named:
					out = append(out, wm.Hint{Action: "hub.use", Label: "mark"})
				}
			}
			if p.plan != nil && !p.ran {
				out = append(out, wm.Hint{Action: "hub.remove", Label: "uninstall"})
			}
			return out
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(p.rows) || p.ran {
					return nil
				}
				switch r := p.rows[i]; r.kind {
				case way:
					return p.choose()
				case every:
					return p.mark("")
				case named:
					return p.mark(r.name)
				}
				return nil
			},
			"hub.remove": func(*cards.List, int) tea.Cmd { return p.confirm() },
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				if p.ran {
					return nil
				}
				p.hub.Busy("Looking at what icebath left on this computer…")
				return p.load()
			},
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.hub.Busy("Looking at what icebath left on this computer…")
	return tea.Batch(cmd, p.load())
}

// Lines above the rows: which computer the uninstall is of
func (p *page) intro() []string {
	if p.plan == nil {
		return nil
	}
	computer := cmp.Or(p.plan.GetComputer(), "the computer")
	if p.plan.GetHere() {
		return []string{"Removes from " + computer + ", the computer this window runs on. Nothing goes until you type its name."}
	}
	return []string{"Removes from " + computer + ", the computer of the server this window reaches, not from the computer this window runs " +
		"on. Nothing goes until you type its name."}
}

// Reads the plan of the scope again. A read that answers after one asked later is dropped; one refused keeps the rows read before and
// says why along the bottom
func (p *page) load() tea.Cmd {
	p.asked++
	at := p.asked
	scope := proto.Clone(p.scope).(*uninstallv1.Scope)
	pid, start := self()
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		plan, err := p.service.Plan(p.kit.Env.Ctx, &uninstallv1.PlanRequest{Scope: scope, Pid: pid, Start: start})
		return func() tea.Cmd {
			if at <= p.heard {
				return nil
			}
			p.heard = at
			p.hub.Quiet()
			p.loaded = true
			if err != nil {
				p.err = err
				p.list.Refresh()
				return p.hub.Fail(tui.Reason(err))
			}
			p.err, p.plan, p.scope = nil, plan, plan.GetScope()
			p.build()
			p.list.Refresh()
			return nil
		}
	})
}

// Rows of the plan: the way, the profiles when data goes, then what stops, what goes and what stays
func (p *page) build() {
	t := p.kit.Env.Theme
	mode, _ := uninstall.ModeOf(p.scope.GetMode())
	rows := []row{{kind: way, group: "Way"}}
	cells := [][]string{{mode.Title(), "", render.Dim(mode.About(), t)}}
	if mode != uninstall.Keep {
		group := "Profiles whose data goes"
		rows = append(rows, row{kind: every, group: group})
		cells = append(cells, []string{p.kit.Mark(true, p.scope.GetEveryProfile()) + " Every profile", "",
			render.Dim("The settings they share go too", t)})
		for _, name := range p.plan.GetProfiles() {
			on := p.scope.GetEveryProfile() || slices.Contains(p.scope.GetProfiles(), name)
			rows = append(rows, row{kind: named, group: group, name: name})
			cells = append(cells, []string{p.kit.Mark(true, on) + " " + name, "", ""})
		}
	}
	for _, part := range []struct {
		group string
		take  func(*uninstallv1.Item) bool
		state func(*uninstallv1.Item) string
	}{
		{"Stops", func(it *uninstallv1.Item) bool { return it.GetGoes() && it.GetRuns() }, func(*uninstallv1.Item) string {
			return render.Warm("Stops", t)
		}},
		{"Removes", func(it *uninstallv1.Item) bool { return it.GetGoes() && !it.GetRuns() }, func(*uninstallv1.Item) string {
			return render.Bad("Goes", t)
		}},
		{"Stays", func(it *uninstallv1.Item) bool { return !it.GetGoes() }, func(it *uninstallv1.Item) string {
			return render.Dim(strs.Line(it.GetKept()), t)
		}},
	} {
		for _, it := range p.plan.GetItems() {
			if !part.take(it) {
				continue
			}
			rows = append(rows, row{kind: thing, group: part.group, item: it})
			cells = append(cells, []string{it.GetTitle(), strs.Clip(it.GetWhere(), 80), part.state(it)})
		}
	}
	p.rows, p.cells = rows, cells
}

// Lines under the list about a row
func (p *page) detail(i int) []string {
	if i < 0 || i >= len(p.rows) {
		return nil
	}
	t := p.kit.Env.Theme
	switch r := p.rows[i]; r.kind {
	case way:
		mode, _ := uninstall.ModeOf(p.scope.GetMode())
		return []string{mode.About() + ".", render.Dim("Choose another way here. Uninstall asks you to type the computer's name first.", t)}
	case every:
		return []string{"The data of every profile and what they share, the settings folder with it, goes."}
	case named:
		return []string{"The folder of " + r.name + " and what icebath keeps of it elsewhere go; the other profiles stay."}
	}
	it := p.rows[i].item
	lines := []string{it.GetWhere()}
	var of []string
	if it.GetProgram() {
		of = append(of, "the program")
	}
	if it.GetData() {
		if it.GetProfile() != "" {
			of = append(of, "the data of "+it.GetProfile())
		} else {
			of = append(of, "the data of every profile")
		}
	}
	lines = append(lines, render.Dim("Of "+strs.Or(of)+".", t))
	if !it.GetGoes() {
		lines = append(lines, strs.Full(it.GetKept()))
	}
	return lines
}

// Picks the way to uninstall, the plan read again for it
func (p *page) choose() tea.Cmd {
	var choices []tui.Choice
	for _, mode := range uninstall.Modes {
		choices = append(choices, tui.Choice{ID: string(mode), Title: mode.Title(), Detail: mode.About()})
	}
	return p.kit.Pick(p.hub, "Way to uninstall", "Choose", choices, p.scope.GetMode(), func(choice tui.Choice) tea.Cmd {
		mode, _ := uninstall.ModeOf(choice.ID)
		p.scope = &uninstallv1.Scope{Mode: string(mode), EveryProfile: mode != uninstall.Keep}
		p.hub.Busy("Looking at what this uninstall would remove…")
		return p.load()
	})
}

// Marks every profile, or turns one profile's mark: marking a profile off while every one is marked leaves the others marked
func (p *page) mark(name string) tea.Cmd {
	scope := proto.Clone(p.scope).(*uninstallv1.Scope)
	switch {
	case name == "":
		scope.EveryProfile, scope.Profiles = !scope.EveryProfile, nil
	case scope.EveryProfile:
		scope.EveryProfile = false
		scope.Profiles = slices.DeleteFunc(slices.Clone(p.plan.GetProfiles()), func(n string) bool { return n == name })
	case slices.Contains(scope.Profiles, name):
		scope.Profiles = slices.DeleteFunc(slices.Clone(scope.Profiles), func(n string) bool { return n == name })
	default:
		scope.Profiles = append(slices.Clone(scope.Profiles), name)
	}
	if !scope.EveryProfile && len(scope.Profiles) == 0 {
		return p.hub.Fail("Mark at least one profile whose data goes, or choose Keep my data.")
	}
	p.scope = scope
	p.hub.Busy("Looking at what this uninstall would remove…")
	return p.load()
}

// What the uninstall of the plan removes, in words for the question
func (p *page) what() string {
	computer := cmp.Or(p.plan.GetComputer(), "this computer")
	switch mode, _ := uninstall.ModeOf(p.scope.GetMode()); mode {
	case uninstall.Everything:
		return "remove icebath and the data marked from " + computer
	case uninstall.Wipe:
		return "remove the data marked from " + computer
	}
	return "remove icebath from " + computer + ", keeping your data"
}

// Asks the person to type the name of the computer, then runs the uninstall
func (p *page) confirm() tea.Cmd {
	if p.plan == nil || p.ran {
		return nil
	}
	if !slices.ContainsFunc(p.plan.GetItems(), func(it *uninstallv1.Item) bool { return it.GetGoes() }) {
		return p.hub.Fail("Nothing of icebath is on this computer for this uninstall to remove.")
	}
	word := p.plan.GetConfirm()
	field := cards.Field{Label: "Computer", Placeholder: word, Help: "Type " + word + " to " + p.what() + ". Nothing can bring back what goes."}
	return p.kit.Ask(p.hub, "Uninstall", field, "Uninstall", func(typed string) tea.Cmd {
		if !strings.EqualFold(strings.TrimSpace(typed), word) {
			return p.hub.Fail("That is not " + word + ", so nothing changed.")
		}
		return p.run(typed)
	})
}

// Runs the uninstall on a job page that tells each step and what became of each thing, then the account, carried on to its end when the
// page is closed
func (p *page) run(typed string) tea.Cmd {
	p.ran = true
	scope := proto.Clone(p.scope).(*uninstallv1.Scope)
	pid, start := self()
	var account *uninstallv1.Account
	return p.kit.Job(p.hub, "Uninstall", func(out tui.Output) tui.Outcome {
		out.Status("Starting the uninstall")
		stream, err := p.service.Run(p.kit.Env.Ctx, &uninstallv1.RunRequest{Scope: scope, Confirm: typed, Pid: pid, Start: start})
		if err != nil {
			return tui.Outcome{Err: err}
		}
		defer stream.Close()
		outcome := tui.Stream(stream.Receive, func(event *uninstallv1.Event, outcome *tui.Outcome) {
			switch kind := event.GetKind().(type) {
			case *uninstallv1.Event_Step:
				out.Status(kind.Step)
				out.Line(kind.Step, tui.ToneStep)
			case *uninstallv1.Event_Done:
				said(out, kind.Done)
			case *uninstallv1.Event_Account:
				account = kind.Account
				ended(out, account, outcome, func() tea.Cmd { return p.kit.WM.Run(keys.QuitID) })
			}
		})
		if outcome.Err == nil && account == nil {
			outcome.Err = errors.New("The uninstall stopped without saying what it did.")
		}
		if outcome.Err != nil && account == nil {
			// An uninstall refused before it began leaves everything as it was, so the page can be used again
			p.kit.Apply(func() tea.Cmd {
				p.ran = false
				return nil
			})
		}
		return outcome
	}, func() tea.Cmd {
		p.list.Refresh()
		return nil
	})
}

// What became of one thing, as a line of the job page
func said(out tui.Output, done *uninstallv1.Done) {
	what := done.GetTitle() + ": " + done.GetWhere()
	why := strs.Full(done.GetWhy())
	switch uninstall.Outcome(done.GetOutcome()) {
	case uninstall.Stopped:
		out.Line("Stopped "+strs.Lower(what), tui.ToneGood)
	case uninstall.Removed:
		out.Line(strings.TrimSpace("Removed "+strs.Lower(what)+". "+why), tui.ToneGood)
	case uninstall.Later:
		out.Line(strings.TrimSpace("Removed once icebath closes: "+strs.Lower(what)+". "+why), tui.ToneNote)
	case uninstall.Kept:
		out.Line(strings.TrimSpace("Left "+strs.Lower(what)+". "+why), tui.ToneDim)
	default:
		out.Line(strings.TrimSpace("Could not remove "+strs.Lower(what)+". "+why), tui.ToneBad)
	}
}

// How the uninstall ended: what it did counted, where what waits for icebath to close is written, the words the features have, and the
// closing of icebath once the program or every profile's data went, through quit, the window's own Quit
func ended(out tui.Output, account *uninstallv1.Account, outcome *tui.Outcome, quit func() tea.Cmd) {
	counts := map[uninstall.Outcome]int{}
	for _, done := range account.GetDone() {
		counts[uninstall.Outcome(done.GetOutcome())]++
	}
	var parts []string
	for _, part := range []struct {
		outcome uninstall.Outcome
		words   string
	}{{uninstall.Stopped, "stopped"}, {uninstall.Removed, "removed"}, {uninstall.Later, "removed once icebath closes"},
		{uninstall.Failed, "could not be removed"}, {uninstall.Kept, "left as asked"}} {
		if n := counts[part.outcome]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s %s", strs.Count(n, "thing"), part.words))
		}
	}
	outcome.Note = strs.Full("The uninstall ended: " + strings.Join(parts, ", "))
	outcome.Problems = counts[uninstall.Failed] > 0
	if later := account.GetLater(); later != "" {
		outcome.Note += " What waits for icebath to close is written to " + later + " once it is done."
		outcome.Made, outcome.MadeWhat = later, "log"
	}
	for _, note := range account.GetNotes() {
		out.Line(note, tui.ToneNote)
	}
	scope := account.GetScope()
	if mode, _ := uninstall.ModeOf(scope.GetMode()); mode == uninstall.Wipe && !scope.GetEveryProfile() {
		return
	}
	if account.GetEnds() {
		outcome.Note += " The server this window reached has ended."
	}
	outcome.Info = !outcome.Problems
	outcome.Next = &tui.Next{Label: "close icebath", Run: quit}
}
