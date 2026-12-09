package app

import (
	"context"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	hooksv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Heading for the hook folder rows
const foldersGroup = "Hook folders"

// Screen argument prefix that opens a hook folder over the page, followed by the folder name
const folderOf = "folder:"

// folder returns the hook folder with the name as last read, or nil
func (p *page) folder(name string) *hooksv1.Folder {
	for _, f := range p.listing.GetFolders() {
		if f.GetName() == name {
			return f
		}
	}
	return nil
}

// folderState words and colours a hook folder state: good when allowed, warm when failing or not allowed, dim when off, bad otherwise
func folderState(f *hooksv1.Folder, t theme.Theme) string {
	switch f.GetState() {
	case "Allowed":
		if last := f.GetLast(); last != nil && last.GetFailures() > 0 {
			return render.Warm("Allowed, failing", t)
		}
		return render.Good(f.GetState(), t)
	case "Not allowed":
		return render.Warm(f.GetState(), t)
	case "Off":
		return render.Dim(f.GetState(), t)
	}
	return render.Bad(f.GetState(), t)
}

// Where a hook folder comes from, in words
func fromWords(f *hooksv1.Folder) string {
	if f.GetFrom() == "shared" {
		return "From the hooks folder every profile shares"
	}
	return "From this profile's hooks folder"
}

// lastLines words a hook's last run and its last failure, or says it has not run yet
func (p *page) lastLines(last *hooksv1.LastRun) []string {
	t := p.kit.Env.Theme
	if last == nil {
		return []string{render.Dim("It has not run yet.", t)}
	}
	took := strs.Span(last.GetTook().AsDuration().Round(time.Millisecond))
	var line string
	switch last.GetOutcome() {
	case "timed_out":
		line = render.Bad(strs.Line("It last ran "+strs.On(last.GetAt().AsTime()))+" and ran out of time.", t)
	case "failed":
		line = render.Bad(strs.Line("It last ran "+strs.On(last.GetAt().AsTime()))+" and failed.", t)
	default:
		line = strs.Line("It last ran "+strs.On(last.GetAt().AsTime())) + " and finished successfully after " + took + "."
	}
	lines := []string{line}
	if last.GetFailedAt() != nil && last.GetFailure() != "" {
		lines = append(lines, render.Warm(strs.Line("It last failed "+strs.On(last.GetFailedAt().AsTime()))+": "+strs.Full(last.GetFailure()), t))
	}
	return lines
}

// folderFacts returns the lines under the list about a hook folder: what it does, its last run, and why it does not run. Its command,
// events and source follow as facts.
func (p *page) folderFacts(f *hooksv1.Folder) []string {
	t := p.kit.Env.Theme
	var lines []string
	if f.GetProblem() != "" {
		return []string{render.Bad(strs.Full(f.GetProblem()), t), render.Dim(f.GetPath(), t)}
	}
	if f.GetDescription() != "" {
		lines = append(lines, strs.Full(f.GetDescription()))
	}
	switch {
	case f.GetOff():
		lines = append(lines, "It is turned off, so it doesn't run.")
	case f.GetChanged():
		lines = append(lines, render.Warm("Its HOOK.yaml or its command changed since you allowed it, so it doesn't run until you allow it again.", t))
	case f.GetUnasked():
		lines = append(lines, "It runs because Run without asking is on.")
	case !f.GetAllowed():
		lines = append(lines, "It doesn't run until you allow it.")
	}
	lines = append(lines, p.unfiredLines(f.GetUnfired())...)
	return append(lines, p.lastLines(f.GetLast())...)
}

// folderHints returns the buttons for a hook folder row
func (p *page) folderHints(f *hooksv1.Folder) []wm.Hint {
	hints := []wm.Hint{{Action: "hub.use", Label: "open"}}
	if f.GetProblem() == "" {
		allow := "allow"
		if f.GetAllowed() {
			allow = "stop allowing"
		}
		hints = append(hints, wm.Hint{Action: "hooks.allow", Label: allow}, wm.Hint{Action: "hooks.test", Label: "test"})
	}
	return append(hints, wm.Hint{Action: "hub.add", Label: "add"})
}

// Lets a hook folder run after the question, or stops an allowed one at once
func (p *page) toggleFolder(l *cards.List, f *hooksv1.Folder) tea.Cmd {
	if f == nil || f.GetProblem() != "" {
		return nil
	}
	request := &hooksv1.FolderRequest{Profile: p.profile, Name: f.GetName()}
	if f.GetAllowed() {
		return p.change(func(ctx context.Context) (*hooksv1.ChangeResponse, error) {
			return p.service.RevokeFolder(ctx, request)
		}, nil)
	}
	l.Confirm(cards.Question{Text: "Allow the hook folder " + f.GetName() + " to run " + f.GetCommand() + " on " + strs.And(f.GetEvents()) +
		"? It runs with your full rights each time, until its HOOK.yaml or its command changes.", Verb: "Allow"}, func() tea.Cmd {
		return p.change(func(ctx context.Context) (*hooksv1.ChangeResponse, error) { return p.service.AllowFolder(ctx, request) }, nil)
	})
	return nil
}

// Turns a hook folder on or off at once
func (p *page) switchFolder(f *hooksv1.Folder) tea.Cmd {
	if f == nil {
		return nil
	}
	request := &hooksv1.SwitchFolderRequest{Profile: p.profile, Name: f.GetName(), On: f.GetOff()}
	return p.change(func(ctx context.Context) (*hooksv1.ChangeResponse, error) {
		return p.service.SwitchFolder(ctx, request)
	}, nil)
}

// Runs a hook folder once on a sample event and shows what it printed on a page. A folder with several events first asks which event to use
func (p *page) testFolder(f *hooksv1.Folder) tea.Cmd {
	if f == nil || f.GetProblem() != "" {
		return nil
	}
	run := func(event string) tea.Cmd {
		p.hub.Busy("Running " + f.GetCommand() + "...")
		return tui.Call(p.hub, func() (*hooksv1.TestResponse, error) {
			return p.service.TestFolder(p.kit.Env.Ctx, &hooksv1.TestFolderRequest{Profile: p.profile, Name: f.GetName(), Event: event})
		}, func(response *hooksv1.TestResponse) tea.Cmd {
			p.hub.Quiet()
			blocks := [][]string{{render.Dim("Ran on a sample "+event+" event.", p.kit.Env.Theme)}}
			for _, tested := range response.GetRuns() {
				blocks = append(blocks, p.runLines(tested.GetRun()))
			}
			return p.showPage("Test", Screen+":test-folder", render.Blocks(blocks...))
		})
	}
	events := f.GetEvents()
	if len(events) == 1 {
		return run(events[0])
	}
	choices := make([]tui.Choice, len(events))
	for i, event := range events {
		choices[i] = tui.Choice{ID: event, Title: event}
	}
	return p.kit.PickFrom(p.hub, "Test", []string{"Pick an event for the sample."}, "test", choices, events[0], func(choice tui.Choice) tea.Cmd {
		return run(choice.ID)
	})
}

// Opens a hook folder page over the Hooks page
func (p *page) folderPage(name string) tea.Cmd {
	return p.hub.Push(p.folderView(name))
}

// Hook folder page row: an act on the folder, or a fact about it with its value
type fact struct {
	act          *act
	title, value string
	about        string
}

// folderView returns a hook folder's page: allowing it or not, with its state in the row and its full state in the row's detail pane,
// turning it on or off and a test, then where it is, its events, its command, the time it may take and its last run.
func (p *page) folderView(name string) *cards.List {
	t := p.kit.Env.Theme
	var facts []fact
	view := cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   name,
		Glyph:   t.Glyphs.Terminal,
		Key:     Screen + ":folder:" + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: configapp.Columns,
		Rows: func() [][]string {
			facts = p.folderLines(name)
			cells := make([][]string, len(facts))
			for i, each := range facts {
				switch {
				case each.act != nil && each.act.opens:
					cells[i] = []string{each.act.title, render.Dim(t.Glyphs.Forward, t), each.act.state}
				case each.act != nil:
					cells[i] = []string{each.act.title, "", each.act.state}
				default:
					cells[i] = []string{each.title, "", each.value}
				}
			}
			return cells
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(facts) {
				return nil
			}
			if a := facts[i].act; a != nil {
				return append(append([]string(nil), a.lines...), a.about)
			}
			return []string{facts[i].about}
		},
		Empty: func() string { return "Hook folder not found: " + name },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(facts) || facts[i].act == nil {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: facts[i].act.verb}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(facts) || facts[i].act == nil {
					return nil
				}
				return facts[i].act.run(l)
			},
		},
		OnFocus: func(*cards.List) tea.Cmd { return p.load() },
	})
	view.ToggleDetail()
	p.views.Add(view)
	return view
}

// folderLines returns the hook folder page rows as last read: the acts on it while it has no problem, then the facts about it
func (p *page) folderLines(name string) []fact {
	f := p.folder(name)
	if f == nil {
		return nil
	}
	var out []fact
	if f.GetProblem() == "" {
		allow := &act{title: "Allow", about: "Lets it run with your full rights each time one of its events happens, until it changes.", verb: "allow",
			run: func(l *cards.List) tea.Cmd { return p.toggleFolder(l, p.folder(name)) }}
		if f.GetAllowed() {
			allow = &act{title: "Revoke", about: "It stays where it is and no longer runs.", verb: "revoke",
				run: func(l *cards.List) tea.Cmd { return p.toggleFolder(l, p.folder(name)) }}
		}
		allow.state, allow.lines = folderState(f, p.kit.Env.Theme), p.folderFacts(f)
		turn := &act{title: "Disable", about: "Keeps it where it is, allowed or not, and keeps it from running.", verb: "disable",
			run: func(*cards.List) tea.Cmd { return p.switchFolder(p.folder(name)) }}
		if f.GetOff() {
			turn = &act{title: "Enable", about: "Lets it run again once it is allowed.", verb: "enable",
				run: func(*cards.List) tea.Cmd { return p.switchFolder(p.folder(name)) }}
		}
		out = append(out, fact{act: allow}, fact{act: turn}, fact{act: &act{title: "Test", verb: "test", opens: true,
			about: "Runs it once on a sample of one of its events and shows what it prints.",
			run:   func(*cards.List) tea.Cmd { return p.testFolder(p.folder(name)) }}})
	}
	out = append(out, fact{title: "Folder", value: f.GetPath(), about: fromWords(f) + ". Its HOOK.yaml declares the hook."})
	if f.GetProblem() != "" {
		return append(out, fact{title: "Problem", value: strs.Line(f.GetProblem()), about: strs.Full(f.GetProblem())})
	}
	out = append(out, fact{title: "Events", value: strings.Join(f.GetEvents(), ", "),
		about: "The events its command runs on, as listed in its HOOK.yaml."},
		fact{title: "Command", value: f.GetCommand(), about: "Runs in the hook's folder, reading the event as JSON on standard input."},
		fact{title: "Timeout", value: strs.Span(time.Duration(f.GetTimeout()) * time.Second), about: "How long its command may run."})
	if last := f.GetLast(); last != nil {
		out = append(out, fact{title: "Last run", value: strs.When(last.GetAt().AsTime()), about: strings.Join(p.lastLines(last), " ")})
	}
	for _, note := range f.GetNotes() {
		out = append(out, fact{title: "Note", value: strs.Line(note), about: note})
	}
	return out
}
