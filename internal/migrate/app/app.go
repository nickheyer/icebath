// Package app draws the Migrate screen, which brings in setups from other agents. It lists the programs found on this computer, what the
// profile imported from each program and whether that source changed since. A program plan lists the items to take or leave and the
// resolution for each conflict. The screen runs the import on a job page, imports changes again, undoes an import, takes a pasted export
// and moves a program folder away
package app

import (
	"fmt"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	migrateconfig "github.com/nickheyer/icebath/v2/internal/migrate/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	migratev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/migrate/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/migrate/v1/migratev1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the app ID that opens the Migrate page with the found programs
const Screen = "migrate"

// migrateContext is the keymap context for the program rows and the plan rows
const migrateContext = "migrate"

var migrateKeys = []keys.Action{
	{ID: "migrate.again", Context: migrateContext, Label: "again", Doc: "Bring in again what changed at the source since it was brought in",
		Default: []string{"r"}},
	{ID: "migrate.undo", Context: migrateContext, Label: "undo", Doc: "Undo the program's newest import", Default: []string{"u"}},
	{ID: "migrate.clean", Context: migrateContext, Label: "set aside", Doc: "Rename the program's folder so it is not imported again",
		Default: []string{"c"}},
	{ID: "migrate.prompt", Context: migrateContext, Label: "copy prompt", Doc: "Copy the message that asks the program for its export"},
	{ID: "migrate.take", Context: migrateContext, Label: "take", Doc: "Include or exclude the selected item", Default: []string{"space"}},
	{ID: "migrate.settle", Context: migrateContext, Label: "settle", Doc: "Choose how to resolve this conflict", Default: []string{"s"}},
	{ID: "migrate.part", Context: migrateContext, Label: "part", Doc: "Include or exclude this section",
		Default: []string{"o"}},
	{ID: "migrate.keys", Context: migrateContext, Label: "keys", Doc: "Bring the keys, tokens and passwords too, or leave them",
		Default: []string{"k"}},
	{ID: "migrate.into", Context: migrateContext, Label: "into", Doc: "Bring it into a profile made for it, or into this one"},
	{ID: "migrate.value", Context: migrateContext, Label: "value", Doc: "Enter a configuration value",
		Default: []string{"v"}},
	{ID: "migrate.run", Context: migrateContext, Label: "import", Doc: "Import the selected items", Default: []string{"i"}},
}

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := migratev1connect.NewMigrateServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupApp,
		Order:   47,
		Title:   "Migrate",
		Short:   "Import settings from another agent",
		Slash:   []string{"migrate"},
		Usage:   "[program] [@profile]",
		Area:    migrateconfig.Key,
		Actions: migrateKeys,
		Where:   map[string]string{migrateContext: "bringing in other agents"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, words := profile.Split(argument)
			p := &programs{kit: kit, service: service, profile: name}
			return p.open(strings.ToLower(strings.TrimSpace(words)))
		},
	}}
}

// programs is the page that lists the programs with a setup on this computer. Each place is a row that shows what the profile imported
// from that place
type programs struct {
	kit     *tui.Kit
	service migratev1connect.MigrateServiceClient
	// profile is the shown profile. Empty shows the window profile
	profile string
	hub     *cards.Hub
	list    *cards.List
	sources []*migratev1.Source
	// standings has the state for each import against its source, keyed by import ID, after the look finishes
	standings map[string]*migratev1.Standing
	rows      []place
	loaded    bool
	err       error
	// opening is the program from the screen's opening words. Its plan opens after the programs load
	opening string
}

// place is one program row: a place where a program keeps its setup, or a program that was not found
type place struct {
	source *migratev1.Source
	place  *migratev1.Place
}

func (p *programs) open(opening string) tea.Cmd {
	t := p.kit.Env.Theme
	p.opening = opening
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Migrate",
		Glyph:   t.Glyphs.Flow,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{migrateContext},
		Primary: "hub.use",
		Columns: []render.Column{{}, {Flex: 1, Rank: -1}, {}},
		Rows:    p.cells,
		Group: func(i int) string {
			if i < 0 || i >= len(p.rows) {
				return ""
			}
			if p.rows[i].place == nil {
				return "Not found on this computer"
			}
			return "Found"
		},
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
			return p.facts(p.rows[i])
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "No programs to import yet.") },
		Free:  map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			return p.hints(p.rows[i])
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use":        p.on(func(r place) tea.Cmd { return p.plan(r, "") }),
			"migrate.again":  p.on(p.again),
			"migrate.undo":   p.on(p.undo),
			"migrate.clean":  p.on(p.clean),
			"migrate.prompt": p.on(p.prompt),
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.hub.Busy("Looking for other agents...")
				return p.load()
			},
		},
		Typed: func(l *cards.List, text string, pasted bool) tea.Cmd {
			i := l.Index()
			if !pasted || i < 0 || i >= len(p.rows) || !p.rows[i].source.GetPasted() {
				return nil
			}
			return p.plan(p.rows[i], text)
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.hub.Busy("Looking for other agents...")
	return tea.Batch(cmd, p.load())
}

// An action on the row under the cursor
func (p *programs) on(act func(r place) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if i < 0 || i >= len(p.rows) {
			return nil
		}
		return act(p.rows[i])
	}
}

// load reads the programs, then each import's status against its source, which reads every source again and comes after.
func (p *programs) load() tea.Cmd {
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		listed, err := p.service.Sources(p.kit.Env.Ctx, &migratev1.SourcesRequest{Profile: p.profile})
		return func() tea.Cmd {
			p.loaded, p.err = true, err
			p.hub.Quiet()
			if err != nil {
				p.list.Refresh()
				return p.hub.Fail(lang.Reason(err))
			}
			p.sources = listed.GetSources()
			p.remake()
			if name := p.opening; name != "" {
				p.opening = ""
				for _, r := range p.rows {
					if r.source.GetName() == name {
						return tea.Batch(p.plan(r, ""), p.look())
					}
				}
				return tea.Batch(p.hub.Fail("There is no program "+name+" to import."), p.look())
			}
			return p.look()
		}
	})
}

// Reads every source again to see what changed since it was brought in
func (p *programs) look() tea.Cmd {
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		looked, err := p.service.Imports(p.kit.Env.Ctx, &migratev1.ImportsRequest{Profile: p.profile, Look: true})
		return func() tea.Cmd {
			if err != nil {
				return nil
			}
			p.standings = map[string]*migratev1.Standing{}
			for _, standing := range looked.GetImports() {
				p.standings[standing.GetLast().GetId()] = standing
			}
			p.list.Refresh()
			return nil
		}
	})
}

// Makes the rows again: every place of every program found, then the programs found nowhere
func (p *programs) remake() {
	var found, missing []place
	for _, source := range p.sources {
		if len(source.GetPlaces()) == 0 {
			missing = append(missing, place{source: source})
		}
		for _, at := range source.GetPlaces() {
			found = append(found, place{source: source, place: at})
		}
	}
	p.rows = append(found, missing...)
	p.list.Refresh()
}

// cells lays out the rows: the program, its place, and what the profile imported from that place
func (p *programs) cells() [][]string {
	t := p.kit.Env.Theme
	cells := make([][]string, len(p.rows))
	for i, r := range p.rows {
		if r.place == nil {
			what := "Not found"
			if r.source.GetPasted() {
				what = "Paste its export here"
			}
			cells[i] = []string{render.Dim(r.source.GetTitle(), t), render.Dim(r.source.GetAbout(), t), render.Dim(what, t)}
			continue
		}
		cells[i] = []string{r.source.GetTitle(), shownPath(r.place), p.state(r)}
	}
	return cells
}

// shownPath returns a place's full path.
func shownPath(at *migratev1.Place) string {
	if at.GetPath() == "" {
		return at.GetLabel()
	}
	return filepath.Clean(at.GetPath())
}

// state returns what the profile imported from a place, in its color.
func (p *programs) state(r place) string {
	t := p.kit.Env.Theme
	last := r.place.GetLast()
	switch {
	case last == nil:
		return render.Cool("Not imported", t)
	case last.GetState() == "running":
		return render.Bad("Cut short", t)
	}
	said := "Brought in " + strs.Relative(last.GetAt().AsTime())
	if standing := p.standings[last.GetId()]; standing != nil && standing.GetChanged()+standing.GetFresh()+standing.GetEdited() > 0 {
		return render.Warm(said+", changed since", t)
	}
	return render.Good(said, t)
}

// detail returns the lines under the rows about the selected program: what it is, how to export a program that keeps its setup in its own
// account, and whether its last import was cut short.
func (p *programs) detail(r place) []string {
	t := p.kit.Env.Theme
	lines := []string{strs.Full(r.source.GetAbout())}
	switch last := r.place.GetLast(); {
	case r.place == nil && r.source.GetPasted():
		lines = append(lines, "It keeps its setup in its own account, so it writes an export itself. Copy the prompt, send it, then paste "+
			"its reply here or save it in Downloads.")
	case last != nil && last.GetState() == "running":
		lines = append(lines, render.Bad("The import was cut short. Run it again to finish it, or undo it.", t))
	}
	return lines
}

// facts returns a found program's labeled values: its place, its last import with the counts of things that came, stayed and failed, the
// changes since, and the snapshot taken before it.
func (p *programs) facts(r place) []render.Fact {
	t := p.kit.Env.Theme
	if r.place == nil {
		return nil
	}
	facts := []render.Fact{{Label: r.place.GetLabel(), Value: shownPath(r.place)}}
	last := r.place.GetLast()
	if last == nil {
		return facts
	}
	since := ""
	if standing := p.standings[last.GetId()]; standing != nil {
		switch {
		case standing.GetGone() != "":
			since = render.Dim(standing.GetGone(), t)
		case standing.GetChanged()+standing.GetFresh()+standing.GetEdited() > 0:
			since = render.Warm(fmt.Sprintf("%d changed there, %d new there, %d changed here too", standing.GetChanged(), standing.GetFresh(),
				standing.GetEdited()), t)
		default:
			since = "No changes"
		}
	}
	return append(facts, render.Fact{Label: "Imported", Value: last.GetAt().AsTime().Local().Format("2006-01-02 15:04")},
		render.Fact{Label: "Came", Value: strs.Count(int(last.GetLanded()), "thing")},
		render.Fact{Label: "Stayed", Value: strs.Number(float64(last.GetLeft()))},
		render.Fact{Label: "Failed", Value: strs.Number(float64(last.GetFailed()))},
		render.Fact{Label: "Since then", Value: since}, render.Fact{Label: "Snapshot", Value: last.GetSnapshot()})
}

// hints returns the buttons for a row: the actions that apply to that row
func (p *programs) hints(r place) []wm.Hint {
	var hints []wm.Hint
	if r.place != nil {
		hints = append(hints, wm.Hint{Action: "hub.use", Label: "plan"})
		if r.place.GetLast() != nil {
			hints = append(hints, wm.Hint{Action: "migrate.again", Label: "again"}, wm.Hint{Action: "migrate.undo", Label: "undo"})
		}
		if r.source.GetCleans() {
			hints = append(hints, wm.Hint{Action: "migrate.clean", Label: "set aside"})
		}
	}
	if r.source.GetPrompt() != "" {
		hints = append(hints, wm.Hint{Action: "migrate.prompt", Label: "copy prompt"})
	}
	return append(hints, wm.Hint{Action: "hub.refresh", Label: "refresh"})
}

// plan opens the plan for a place, or for a pasted reply
func (p *programs) plan(r place, text string) tea.Cmd {
	if r.place == nil && text == "" {
		if r.source.GetPasted() {
			return p.hub.Say("Paste the "+r.source.GetTitle()+" export while this row is selected, or save it in Downloads.", cards.NoteInfo)
		}
		return p.hub.Say(r.source.GetTitle()+" was not found on this computer.", cards.NoteInfo)
	}
	ask := &migratev1.Ask{Source: r.source.GetName(), Text: text, Choices: map[string]*migratev1.Choice{}}
	if r.place != nil && text == "" {
		ask.Place = r.place.GetPath()
	}
	// A place brought in before with its keys is planned with them again
	if last := r.place.GetLast(); last != nil && text == "" {
		ask.Keys = last.GetKeys()
	}
	pl := &plan{kit: p.kit, service: p.service, profile: p.profile, hub: p.hub, source: r.source, ask: ask, ended: p.load}
	return pl.open()
}

// Brings in again what changed at the place since it was brought in, on a job page
func (p *programs) again(r place) tea.Cmd {
	if r.place == nil || r.place.GetLast() == nil {
		return p.hub.Say("This profile brought nothing in from it yet. Open its plan to bring it in.", cards.NoteInfo)
	}
	// bring imports again as requested, and ignores the running program when anyway is true. When the running program blocks the import,
	// the job offers to continue anyway
	var bring func(anyway bool) tea.Cmd
	bring = func(anyway bool) tea.Cmd {
		request := &migratev1.AgainRequest{Profile: p.profile, Source: r.source.GetName(), Place: r.place.GetPath(), Anyway: anyway}
		var past func() tea.Cmd
		if !anyway {
			past = func() tea.Cmd { return bring(true) }
		}
		return run(p.kit, p.hub, "Bring in "+r.source.GetTitle()+" again", func() (receiver, error) {
			return p.service.Again(p.kit.Env.Ctx, request)
		}, p.load, past)
	}
	return bring(false)
}

// undo takes back the newest import from the place after the user confirms
func (p *programs) undo(r place) tea.Cmd {
	if r.place == nil || r.place.GetLast() == nil {
		return p.hub.Say("This profile brought nothing in from it to take back.", cards.NoteInfo)
	}
	request := &migratev1.UndoRequest{Profile: p.profile, Source: r.source.GetName(), Place: r.place.GetPath()}
	p.list.Confirm(cards.Question{Text: "Take back what " + r.source.GetTitle() + " brought in?", Verb: "Undo", Deletes: true},
		func() tea.Cmd {
			return run(p.kit, p.hub, "Take back "+r.source.GetTitle(), func() (receiver, error) {
				return p.service.Undo(p.kit.Env.Ctx, request)
			}, p.load, nil)
		})
	return nil
}

// clean moves the program's folder away after the user saw its destination and contents.
func (p *programs) clean(r place) tea.Cmd {
	if r.place == nil || !r.source.GetCleans() {
		return p.hub.Say("icebath does not touch the "+r.source.GetTitle()+" folder.", cards.NoteInfo)
	}
	request := &migratev1.CleanRequest{Profile: p.profile, Source: r.source.GetName(), Place: r.place.GetPath(), Dry: true}
	p.hub.Busy("Looking at the folder...")
	return tui.Call(p.hub, func() (*migratev1.CleanResponse, error) {
		return p.service.Clean(p.kit.Env.Ctx, request)
	}, func(dry *migratev1.CleanResponse) tea.Cmd {
		question := "Rename " + filepath.Clean(r.place.GetPath()) + " to " + filepath.Clean(dry.GetTo()) + "?"
		if held := dry.GetHeld(); len(held) > 0 {
			question = "It holds " + strs.And(held) + ". " + question
		}
		p.list.Confirm(cards.Question{Text: question, Verb: "Rename"}, func() tea.Cmd {
			request.Dry = false
			return p.rename(r, request)
		})
		return nil
	})
}

// rename renames the program's folder the way the cleanup asks. When a running program blocked the rename, it asks whether to rename the
// folder anyway.
func (p *programs) rename(r place, request *migratev1.CleanRequest) tea.Cmd {
	p.hub.Busy("Renaming the folder...")
	return tui.Async(func() func() tea.Cmd {
		done, err := p.service.Clean(p.kit.Env.Ctx, request)
		return func() tea.Cmd {
			switch {
			case err != nil && connect.CodeOf(err) == connect.CodeAborted && !request.GetAnyway():
				p.hub.Quiet()
				p.list.Confirm(cards.Question{Text: lang.Reason(err) + " Rename it anyway?", Verb: "Rename"}, func() tea.Cmd {
					request.Anyway = true
					return p.rename(r, request)
				})
				return nil
			case err != nil:
				return p.hub.Fail(lang.Reason(err))
			}
			return tea.Batch(p.hub.Done("Renamed it to "+filepath.Clean(done.GetTo())+". Rename it back to use "+r.source.GetTitle()+" again."),
				p.load())
		}
	})
}

// Copies the message that asks the program for its export
func (p *programs) prompt(r place) tea.Cmd {
	if r.source.GetPrompt() == "" {
		return p.hub.Say(r.source.GetTitle()+" does not need an export. icebath reads its files directly.", cards.NoteInfo)
	}
	return tea.Batch(clip.Copy(r.source.GetPrompt()), p.hub.Done("Copied the message. Send it to each "+r.source.GetTitle()+
		", then paste its reply here."))
}
