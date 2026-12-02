// Screen of bringing in other agents' setups: the programs found on this computer with what the profile brought in of each and whether
// it changed since, the plan of one with what to take and what to leave and how each conflict is settled, the import on a job page, and
// bringing it in again, taking it back, pasting an export and putting a program's folder aside
package app

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	migrateconfig "github.com/nickheyer/icebath/v2/internal/migrate/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	migratev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/migrate/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/migrate/v1/migratev1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Id the app opens the page of the programs found by
const Screen = "migrate"

// Keymap context of the rows of the programs and of a plan
const migrateContext = "migrate"

var migrateKeys = []keys.Action{
	{ID: "migrate.again", Context: migrateContext, Label: "again", Doc: "Bring in again what changed at the source since it was brought in",
		Default: []string{"r"}},
	{ID: "migrate.undo", Context: migrateContext, Label: "undo", Doc: "Take the newest import of the program back", Default: []string{"u"}},
	{ID: "migrate.clean", Context: migrateContext, Label: "put aside", Doc: "Rename the program's folder so nothing takes it up again",
		Default: []string{"c"}},
	{ID: "migrate.prompt", Context: migrateContext, Label: "copy prompt", Doc: "Copy the message that asks the program for its export",
		Default: []string{"y"}},
	{ID: "migrate.take", Context: migrateContext, Label: "take", Doc: "Take or leave the thing in hand", Default: []string{"space"}},
	{ID: "migrate.settle", Context: migrateContext, Label: "settle", Doc: "Change how the conflict in hand is settled", Default: []string{"s"}},
	{ID: "migrate.part", Context: migrateContext, Label: "part", Doc: "Take or leave the whole part the thing in hand belongs to",
		Default: []string{"o"}},
	{ID: "migrate.keys", Context: migrateContext, Label: "keys", Doc: "Bring the keys, tokens and passwords too, or leave them",
		Default: []string{"k"}},
	{ID: "migrate.into", Context: migrateContext, Label: "into", Doc: "Bring it into a profile made for it, or into this one",
		Default: []string{"n"}},
	{ID: "migrate.value", Context: migrateContext, Label: "value", Doc: "Give a value the program takes, such as a folder",
		Default: []string{"v"}},
	{ID: "migrate.run", Context: migrateContext, Label: "bring in", Doc: "Bring in what the plan takes", Default: []string{"i"}},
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
		Short:   "Bring in the setup of another agent program, such as Claude Code or OpenClaw",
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

// Page that lists the programs whose setup is on this computer, each place a row with what the profile brought in of it
type programs struct {
	kit     *tui.Kit
	service migratev1connect.MigrateServiceClient
	// Which profile it shows, the window's when empty
	profile string
	hub     *cards.Hub
	list    *cards.List
	sources []*migratev1.Source
	// How each import stands against its source, by the id of the import, once looked
	standings map[string]*migratev1.Standing
	rows      []place
	loaded    bool
	err       error
	// Program whose plan opens once the programs are read, from the words the screen was opened with
	opening string
}

// A row of the programs: a place of a program, or a program found nowhere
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
		Columns: []render.Column{{Max: 16}, {Flex: 1}, {Max: 40}},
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
		Intro: func() []string {
			return []string{"Bring in what another agent program kept: its settings, keys, memory, skills, MCP servers and more. " +
				"Each thing goes through the part of icebath that keeps it, and you see the plan first."}
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "icebath brings in no program in this build.") },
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
				p.hub.Busy("Looking for other agents…")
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
	p.hub.Busy("Looking for other agents…")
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

// Reads the programs, then how each import stands against its source, which reads every source again and comes after
func (p *programs) load() tea.Cmd {
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		listed, err := p.service.Sources(p.kit.Env.Ctx, &migratev1.SourcesRequest{Profile: p.profile})
		return func() tea.Cmd {
			p.loaded, p.err = true, err
			p.hub.Quiet()
			if err != nil {
				p.list.Refresh()
				return p.hub.Fail(tui.Reason(err))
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
				return tea.Batch(p.hub.Fail("icebath brings in no program named "+name+"."), p.look())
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

// Makes the rows anew: every place of every program found, then the programs found nowhere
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

// Lays out the rows: the program, where it is, and what the profile brought in of it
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

// Where a place is, as a person reads it
func shownPath(at *migratev1.Place) string {
	if at.GetPath() == "" {
		return at.GetLabel()
	}
	return fsx.Tilde(at.GetPath())
}

// What the profile brought in of a place, in its color
func (p *programs) state(r place) string {
	t := p.kit.Env.Theme
	last := r.place.GetLast()
	switch {
	case last == nil:
		return render.Cool("Not brought in", t)
	case last.GetState() == "running":
		return render.Bad("Cut short", t)
	}
	said := "Brought in " + render.Relative(last.GetAt().AsTime())
	if standing := p.standings[last.GetId()]; standing != nil && standing.GetChanged()+standing.GetFresh()+standing.GetEdited() > 0 {
		return render.Warm(said+", changed since", t)
	}
	return render.Good(said, t)
}

// Lines under the rows about the row in hand
func (p *programs) detail(r place) []string {
	t := p.kit.Env.Theme
	lines := []string{r.source.GetTitle() + ": " + r.source.GetAbout() + "."}
	if r.place == nil {
		if r.source.GetPasted() {
			lines = append(lines, "It keeps its setup in its own account, so it writes an export itself. Copy the message that asks it for one "+
				"with "+p.kit.Env.Keys.Display("migrate.prompt")+", send it, then paste its reply here or save it in Downloads.")
		}
		return lines
	}
	lines = append(lines, render.Dim(r.place.GetLabel()+": "+shownPath(r.place), t))
	if last := r.place.GetLast(); last != nil {
		lines = append(lines, fmt.Sprintf("Brought in %s: %s, %s left, %s.", last.GetAt().AsTime().Local().Format("2006-01-02 15:04"),
			strs.Count(int(last.GetLanded()), "thing"), strs.Number(float64(last.GetLeft())), strs.Number(float64(last.GetFailed()))+" failed"))
		if last.GetState() == "running" {
			lines = append(lines, render.Bad("The import was cut short. "+p.kit.Env.Keys.Display("migrate.again")+" finishes it, "+
				p.kit.Env.Keys.Display("migrate.undo")+" takes back what came.", t))
		}
		if standing := p.standings[last.GetId()]; standing != nil {
			switch {
			case standing.GetGone() != "":
				lines = append(lines, render.Dim(standing.GetGone(), t))
			case standing.GetChanged()+standing.GetFresh()+standing.GetEdited() > 0:
				lines = append(lines, render.Warm(fmt.Sprintf("Since then: %d changed there, %d new there, %d changed here too.",
					standing.GetChanged(), standing.GetFresh(), standing.GetEdited()), t))
			default:
				lines = append(lines, render.Dim("Nothing changed there since.", t))
			}
		}
		if snapshot := last.GetSnapshot(); snapshot != "" {
			lines = append(lines, render.Dim("Snapshot taken before it: "+snapshot+".", t))
		}
	}
	return lines
}

// Buttons of a row: what can be done with it
func (p *programs) hints(r place) []wm.Hint {
	var hints []wm.Hint
	if r.place != nil {
		hints = append(hints, wm.Hint{Action: "hub.use", Label: "plan"})
		if r.place.GetLast() != nil {
			hints = append(hints, wm.Hint{Action: "migrate.again", Label: "again"}, wm.Hint{Action: "migrate.undo", Label: "undo"})
		}
		if r.source.GetCleans() {
			hints = append(hints, wm.Hint{Action: "migrate.clean", Label: "put aside"})
		}
	}
	if r.source.GetPrompt() != "" {
		hints = append(hints, wm.Hint{Action: "migrate.prompt", Label: "copy prompt"})
	}
	return append(hints, wm.Hint{Action: "hub.refresh", Label: "look again"})
}

// Opens the plan of a place, or of a reply pasted
func (p *programs) plan(r place, text string) tea.Cmd {
	if r.place == nil && text == "" {
		if r.source.GetPasted() {
			return p.hub.Say("Paste the export of "+r.source.GetTitle()+" while this row is selected, or save it in Downloads.", cards.NoteInfo)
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
	// Brought in again as asked, past the program running when anyway says so; one the program refused offers to go on anyway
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

// Takes the newest import of the place back, once the person said so
func (p *programs) undo(r place) tea.Cmd {
	if r.place == nil || r.place.GetLast() == nil {
		return p.hub.Say("This profile brought nothing in from it to take back.", cards.NoteInfo)
	}
	request := &migratev1.UndoRequest{Profile: p.profile, Source: r.source.GetName(), Place: r.place.GetPath()}
	p.list.Confirm(cards.Question{Text: "Take back what " + r.source.GetTitle() + " brought in?", Verb: "Take back", Deletes: true},
		func() tea.Cmd {
			return run(p.kit, p.hub, "Take back "+r.source.GetTitle(), func() (receiver, error) {
				return p.service.Undo(p.kit.Env.Ctx, request)
			}, p.load, nil)
		})
	return nil
}

// Puts the program's folder aside once the person saw where it goes and what it holds
func (p *programs) clean(r place) tea.Cmd {
	if r.place == nil || !r.source.GetCleans() {
		return p.hub.Say("icebath leaves the folder of "+r.source.GetTitle()+" as it is.", cards.NoteInfo)
	}
	request := &migratev1.CleanRequest{Profile: p.profile, Source: r.source.GetName(), Place: r.place.GetPath(), Dry: true}
	p.hub.Busy("Looking at the folder…")
	return tui.Call(p.hub, func() (*migratev1.CleanResponse, error) {
		return p.service.Clean(p.kit.Env.Ctx, request)
	}, func(dry *migratev1.CleanResponse) tea.Cmd {
		question := "Rename " + fsx.Tilde(r.place.GetPath()) + " to " + fsx.Tilde(dry.GetTo()) + "?"
		if held := dry.GetHeld(); len(held) > 0 {
			question = "It holds " + strs.AndMore(held, 3) + ". " + question
		}
		p.list.Confirm(cards.Question{Text: question, Verb: "Rename"}, func() tea.Cmd {
			request.Dry = false
			return p.rename(r, request)
		})
		return nil
	})
}

// Renames the program's folder as the cleanup asks; one the program running refused asks whether to rename it anyway
func (p *programs) rename(r place, request *migratev1.CleanRequest) tea.Cmd {
	p.hub.Busy("Renaming the folder…")
	return tui.Async(func() func() tea.Cmd {
		done, err := p.service.Clean(p.kit.Env.Ctx, request)
		return func() tea.Cmd {
			switch {
			case err != nil && connect.CodeOf(err) == connect.CodeAborted && !request.GetAnyway():
				p.hub.Quiet()
				p.list.Confirm(cards.Question{Text: tui.Reason(err) + " Rename it anyway?", Verb: "Rename"}, func() tea.Cmd {
					request.Anyway = true
					return p.rename(r, request)
				})
				return nil
			case err != nil:
				return p.hub.Fail(tui.Reason(err))
			}
			return tea.Batch(p.hub.Done("Renamed it to "+fsx.Tilde(done.GetTo())+". Rename it back to use "+r.source.GetTitle()+" again."),
				p.load())
		}
	})
}

// Copies the message that asks the program for its export
func (p *programs) prompt(r place) tea.Cmd {
	if r.source.GetPrompt() == "" {
		return p.hub.Say(r.source.GetTitle()+" needs no export: icebath reads its files as they are.", cards.NoteInfo)
	}
	return tea.Batch(clip.Copy(r.source.GetPrompt()), p.hub.Done("Copied the message. Send it to each "+r.source.GetTitle()+
		", then paste its reply here."))
}
