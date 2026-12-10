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

// foldersGroup is the section heading for hook folder rows.
const foldersGroup = "Hook folders"

// folderOf is the screen argument prefix for a hook folder.
const folderOf = "folder:"

// folder returns the loaded hook folder matching name, or nil.
func (p *page) folder(name string) *hooksv1.Folder {
	for _, f := range p.listing.GetFolders() {
		if f.GetName() == name {
			return f
		}
	}
	return nil
}

// folderState colors a hook folder status label.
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

// fromWords describes whether a hook folder is shared or profile-specific.
func fromWords(f *hooksv1.Folder) string {
	if f.GetFrom() == "shared" {
		return "From the shared hooks folder"
	}
	return "From this profile's hooks folder"
}

// lastLines formats a hook's last run timestamp, duration, and any failure.
func (p *page) lastLines(last *hooksv1.LastRun) []string {
	t := p.kit.Env.Theme
	if last == nil {
		return []string{render.Dim("Not run yet.", t)}
	}
	took := strs.Span(last.GetTook().AsDuration().Round(time.Millisecond))
	var line string
	switch last.GetOutcome() {
	case "timed_out":
		line = render.Bad(strs.Line("Last ran "+strs.On(last.GetAt().AsTime()))+" and timed out.", t)
	case "failed":
		line = render.Bad(strs.Line("Last ran "+strs.On(last.GetAt().AsTime()))+" and failed.", t)
	default:
		line = strs.Line("Last ran "+strs.On(last.GetAt().AsTime())) + " and succeeded in " + took + "."
	}
	lines := []string{line}
	if last.GetFailedAt() != nil && last.GetFailure() != "" {
		lines = append(lines, render.Warm(strs.Line("Last failed "+strs.On(last.GetFailedAt().AsTime()))+": "+strs.Full(last.GetFailure()), t))
	}
	return lines
}

// folderFacts formats detail lines for a hook folder.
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
		lines = append(lines, "Disabled and will not run.")
	case f.GetChanged():
		lines = append(lines, render.Warm("HOOK.yaml or its command changed since approval; re-approve to run.", t))
	case f.GetUnasked():
		lines = append(lines, "Runs automatically because Automatic approval is enabled.")
	case !f.GetAllowed():
		lines = append(lines, "Will not run until approved.")
	}
	lines = append(lines, p.unfiredLines(f.GetUnfired())...)
	return append(lines, p.lastLines(f.GetLast())...)
}

// folderHints returns key hints for a hook folder row.
func (p *page) folderHints(f *hooksv1.Folder) []wm.Hint {
	hints := []wm.Hint{{Action: "hub.use", Label: "open"}}
	if f.GetProblem() == "" {
		allow := "allow"
		if f.GetAllowed() {
			allow = "revoke"
		}
		hints = append(hints, wm.Hint{Action: "hooks.allow", Label: allow}, wm.Hint{Action: "hooks.test", Label: "test"})
	}
	return append(hints, wm.Hint{Action: "hub.add", Label: "add"})
}

// toggleFolder approves or revokes a hook folder.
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
	l.Confirm(cards.Question{Text: "Allow hook folder " + f.GetName() + " to run " + f.GetCommand() + " on " + strs.And(f.GetEvents()) +
		"? It runs with your user permissions until HOOK.yaml or its command changes.", Verb: "Allow"}, func() tea.Cmd {
		return p.change(func(ctx context.Context) (*hooksv1.ChangeResponse, error) { return p.service.AllowFolder(ctx, request) }, nil)
	})
	return nil
}

// switchFolder enables or disables a hook folder.
func (p *page) switchFolder(f *hooksv1.Folder) tea.Cmd {
	if f == nil {
		return nil
	}
	request := &hooksv1.SwitchFolderRequest{Profile: p.profile, Name: f.GetName(), On: f.GetOff()}
	return p.change(func(ctx context.Context) (*hooksv1.ChangeResponse, error) {
		return p.service.SwitchFolder(ctx, request)
	}, nil)
}

// testFolder runs a hook folder on a sample event and shows its output.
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
			blocks := [][]string{{render.Dim("Sample "+event+" event.", p.kit.Env.Theme)}}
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

// folderPage pushes a hook folder detail view.
func (p *page) folderPage(name string) tea.Cmd {
	return p.hub.Push(p.folderView(name))
}

// fact represents a row on a hook folder detail page.
type fact struct {
	act          *act
	title, value string
	about        string
}

// folderView builds the detail page for a hook folder.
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

// folderLines builds action and metadata rows for a hook folder page.
func (p *page) folderLines(name string) []fact {
	f := p.folder(name)
	if f == nil {
		return nil
	}
	var out []fact
	if f.GetProblem() == "" {
		allow := &act{title: "Allow", about: "Allow this folder to run with your user permissions until modified.", verb: "allow",
			run: func(l *cards.List) tea.Cmd { return p.toggleFolder(l, p.folder(name)) }}
		if f.GetAllowed() {
			allow = &act{title: "Revoke", about: "Revoke approval without removing the folder.", verb: "revoke",
				run: func(l *cards.List) tea.Cmd { return p.toggleFolder(l, p.folder(name)) }}
		}
		allow.state, allow.lines = folderState(f, p.kit.Env.Theme), p.folderFacts(f)
		turn := &act{title: "Disable", about: "Disable this folder without removing it.", verb: "disable",
			run: func(*cards.List) tea.Cmd { return p.switchFolder(p.folder(name)) }}
		if f.GetOff() {
			turn = &act{title: "Enable", about: "Re-enable this folder once approved.", verb: "enable",
				run: func(*cards.List) tea.Cmd { return p.switchFolder(p.folder(name)) }}
		}
		out = append(out, fact{act: allow}, fact{act: turn}, fact{act: &act{title: "Test", verb: "test", opens: true,
			about: "Run once on a sample event and view output.",
			run:   func(*cards.List) tea.Cmd { return p.testFolder(p.folder(name)) }}})
	}
	out = append(out, fact{title: "Folder", value: f.GetPath(), about: fromWords(f) + ". Defined by its HOOK.yaml."})
	if f.GetProblem() != "" {
		return append(out, fact{title: "Problem", value: strs.Line(f.GetProblem()), about: strs.Full(f.GetProblem())})
	}
	out = append(out, fact{title: "Events", value: strings.Join(f.GetEvents(), ", "),
		about: "Events configured in HOOK.yaml."},
		fact{title: "Command", value: f.GetCommand(), about: "Runs in the hook folder with the event JSON on standard input."},
		fact{title: "Timeout", value: strs.Span(time.Duration(f.GetTimeout()) * time.Second), about: "Maximum command runtime."})
	if last := f.GetLast(); last != nil {
		out = append(out, fact{title: "Last run", value: strs.When(last.GetAt().AsTime()), about: strings.Join(p.lastLines(last), " ")})
	}
	for _, note := range f.GetNotes() {
		out = append(out, fact{title: "Note", value: strs.Line(note), about: note})
	}
	return out
}
